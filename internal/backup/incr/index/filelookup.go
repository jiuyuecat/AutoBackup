package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const fileLookupColumns = `id, path, type, size, mtime_ns, meta_hash, meta_json, blockset_id, link_target`

// InsertFileLookup 写入文件指纹并回填 ID。BlocksetID=0 会写成 NULL
// （目录、符号链接、空文件）。
func (q *Queries) InsertFileLookup(ctx context.Context, f *FileLookup) error {
	if f == nil {
		return errors.New("文件记录不能为空")
	}
	res, err := q.q.ExecContext(ctx, `INSERT INTO filelookup
		(path, type, size, mtime_ns, meta_hash, meta_json, blockset_id, link_target)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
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

// FindFileLookup 按 (path, type, blockset_id, meta_hash) 查找文件记录；
// blocksetID=0 匹配 NULL。不存在时返回 ErrNotFound。
func (q *Queries) FindFileLookup(ctx context.Context, path, typ string, blocksetID int64, metaHash string) (*FileLookup, error) {
	row := q.q.QueryRowContext(ctx, `SELECT `+fileLookupColumns+` FROM filelookup
		WHERE path = ? AND type = ? AND ifnull(blockset_id, 0) = ? AND meta_hash = ?`,
		path, typ, blocksetID, metaHash)
	f, err := scanFileLookup(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("文件记录 %q（%s）: %w", path, typ, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("查询文件记录 %q 失败: %w", path, err)
	}
	return f, nil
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
