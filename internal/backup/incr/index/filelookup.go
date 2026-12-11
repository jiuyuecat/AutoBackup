package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const fileLookupColumns = `id, path, type, size, mtime_ns, meta_hash, meta_json, blockset_id, link_target`

// sqlInsertFileLookup 是 commitFileSet 热路径上复用的插入语句。
const sqlInsertFileLookup = `INSERT INTO filelookup
	(path, type, size, mtime_ns, meta_hash, meta_json, blockset_id, link_target)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

// sqlFindFileLookup 是 commitFileSet 热路径上复用的查询语句。
const sqlFindFileLookup = `SELECT ` + fileLookupColumns + ` FROM filelookup
	WHERE path = ? AND type = ? AND ifnull(blockset_id, 0) = ? AND meta_hash = ?`

// InsertFileLookup 写入文件指纹并回填 ID。BlocksetID=0 会写成 NULL
// （目录、符号链接、空文件）。
func (q *Queries) InsertFileLookup(ctx context.Context, f *FileLookup) error {
	if f == nil {
		return errors.New("文件记录不能为空")
	}
	res, err := q.q.ExecContext(ctx, sqlInsertFileLookup,
		f.Path, f.Type, f.Size, f.MtimeNS, f.MetaHash, f.MetaJSON, nullableID(f.BlocksetID), f.LinkTarget,
	)
	if err != nil {
		return fmt.Errorf("写入文件记录 %q 失败: %w", f.Path, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("读取文件记录 %q 的 ID 失败: %w", f.Path, err)
	}
	f.ID = id
	return nil
}

// findFileLookupHook / findBlockSetHook 由测试注入，用于统计单条查询次数
// （确认 commitFileSet 批量预加载后运行期间不再逐文件查询）。生产路径为 nil。
var (
	findFileLookupHook func()
	findBlockSetHook   func()
)

// SetFindFileLookupHookForTest 注入 FindFileLookup 调用钩子，仅供测试使用。
func SetFindFileLookupHookForTest(hook func()) { findFileLookupHook = hook }

// SetFindBlockSetHookForTest 注入 FindBlockSet 调用钩子，仅供测试使用。
func SetFindBlockSetHookForTest(hook func()) { findBlockSetHook = hook }

// FindFileLookup 按 (path, type, blockset_id, meta_hash) 查找文件记录；
// blocksetID=0 匹配 NULL。不存在时返回 ErrNotFound。
func (q *Queries) FindFileLookup(ctx context.Context, path, typ string, blocksetID int64, metaHash string) (*FileLookup, error) {
	if findFileLookupHook != nil {
		findFileLookupHook()
	}
	row := q.q.QueryRowContext(ctx, sqlFindFileLookup, path, typ, blocksetID, metaHash)
	f, err := scanFileLookup(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("文件记录 %q（%s）: %w", path, typ, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("查询文件记录 %q 失败: %w", path, err)
	}
	return f, nil
}

// batchQueryLimit 是批量查询单批的最大 key 组数，与批量插入的
// batchInsertLimit 保持一致。调用方分批，避免 SQL 过长与参数超限。
const batchQueryLimit = batchInsertLimit

// ListFileLookupsByKeys 一次 IN 查询批量取回匹配 (path, type,
// ifnull(blockset_id,0), meta_hash) 的文件记录，返回以四元组为键的 map。
// 这与 ux_filelookup 唯一索引的语义完全一致：BlocksetID=0 匹配 NULL。
//
// 每批最多 batchQueryLimit 组，重复 key 会被去重；keys 为空时返回空 map。
// 未命中的 key 不会出现在结果中，调用方按 FindFileLookup 的 ErrNotFound
// 语义处理。结果指针只在本批查询生命周期内有效。
func (q *Queries) ListFileLookupsByKeys(ctx context.Context, keys []FileLookupKey) (map[FileLookupKey]*FileLookup, error) {
	out := make(map[FileLookupKey]*FileLookup, len(keys))
	unique := uniqueFileLookupKeys(keys)
	for start := 0; start < len(unique); start += batchQueryLimit {
		end := start + batchQueryLimit
		if end > len(unique) {
			end = len(unique)
		}
		if err := q.loadFileLookupsByKeys(ctx, unique[start:end], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (q *Queries) loadFileLookupsByKeys(ctx context.Context, keys []FileLookupKey, out map[FileLookupKey]*FileLookup) error {
	var b strings.Builder
	b.WriteString(`SELECT ` + fileLookupColumns + ` FROM filelookup WHERE (` +
		`path, type, ifnull(blockset_id, 0), meta_hash) IN (`)
	args := make([]any, 0, len(keys)*4)
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?, ?, ?, ?)`)
		args = append(args, k.Path, k.Type, k.BlocksetID, k.MetaHash)
	}
	b.WriteByte(')')

	rows, err := q.q.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return fmt.Errorf("批量查询文件记录失败: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		f, err := scanFileLookup(rows)
		if err != nil {
			return fmt.Errorf("读取批量文件记录失败: %w", err)
		}
		out[f.Key()] = f
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("读取批量文件记录失败: %w", err)
	}
	return nil
}

// uniqueFileLookupKeys 去重并过滤掉非正的 blocksetID 之外的非法项（本类型
// 没有非法值），保持首次出现的顺序，便于按批切片。
func uniqueFileLookupKeys(keys []FileLookupKey) []FileLookupKey {
	seen := make(map[FileLookupKey]struct{}, len(keys))
	unique := make([]FileLookupKey, 0, len(keys))
	for _, k := range keys {
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		unique = append(unique, k)
	}
	return unique
}

// ListFileLookupsByFileSet 返回版本内全部文件记录，按 path、id 升序。
func (q *Queries) ListFileLookupsByFileSet(ctx context.Context, filesetID int64) ([]FileLookup, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT f.id, f.path, f.type, f.size, f.mtime_ns,
			f.meta_hash, f.meta_json, f.blockset_id, f.link_target
		FROM filelookup f
		JOIN filesetentry e ON e.file_id = f.id
		WHERE e.fileset_id = ?
		ORDER BY f.path, f.id`, filesetID)
	if err != nil {
		return nil, fmt.Errorf("查询版本 %d 的文件列表失败: %w", filesetID, err)
	}
	defer func() { _ = rows.Close() }()

	files := make([]FileLookup, 0)
	for rows.Next() {
		f, err := scanFileLookup(rows)
		if err != nil {
			return nil, fmt.Errorf("读取版本 %d 的文件列表失败: %w", filesetID, err)
		}
		files = append(files, *f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取版本 %d 的文件列表失败: %w", filesetID, err)
	}
	return files, nil
}

// DeleteOrphanFileLookups 删除不再被任何 filesetentry 引用的文件记录，
// 返回删除条数。仅删除 filelookup，不处理 blockset/block（见第 10.2 节）。
func (q *Queries) DeleteOrphanFileLookups(ctx context.Context) (int64, error) {
	res, err := q.q.ExecContext(ctx, `DELETE FROM filelookup
		WHERE NOT EXISTS (SELECT 1 FROM filesetentry e WHERE e.file_id = filelookup.id)`)
	if err != nil {
		return 0, fmt.Errorf("删除孤儿文件记录失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取孤儿文件记录删除结果失败: %w", err)
	}
	return affected, nil
}

func scanFileLookup(scanner interface{ Scan(dest ...any) error }) (*FileLookup, error) {
	var (
		f          FileLookup
		blockset   sql.NullInt64
		linkTarget sql.NullString
	)
	if err := scanner.Scan(
		&f.ID, &f.Path, &f.Type, &f.Size, &f.MtimeNS, &f.MetaHash, &f.MetaJSON,
		&blockset, &linkTarget,
	); err != nil {
		return nil, err
	}
	f.BlocksetID = blockset.Int64
	f.LinkTarget = linkTarget.String
	return &f, nil
}
