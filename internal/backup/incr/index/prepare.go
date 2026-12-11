package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Prepare 在事务的连接上预编译一条 SQL，返回的 *sql.Stmt 只在该事务内有效，
// 事务结束（Commit/Rollback）后自动失效。调用方应在事务结束前调用 Close。
//
// 它让调用方可以在长循环开始前一次性 Prepare，循环内复用语句，省掉每条
// SQL 的解析开销。DB 层不暴露此方法：预编译语句与单连接绑定，跨事务复用
// 没有意义。
func (t *Tx) Prepare(ctx context.Context, query string) (*sql.Stmt, error) {
	if t == nil || t.tx == nil {
		return nil, errors.New("索引数据库事务不可用")
	}
	stmt, err := t.tx.PrepareContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("预编译索引数据库语句失败: %w", err)
	}
	return stmt, nil
}

// CommitStmts 是 commitFileSet 热路径上复用的预编译语句集合。
//
// filesetentry/blocksetentry/blocklisthash 三张纯插入表走批量多 VALUES 写入
// （见 InsertFileSetEntries 等），不在此处逐行预编译；这里只保留循环内仍
// 需逐行执行的查询与插入。调用方在事务开始后调用 PrepareCommitStmts，并在
// 事务结束前 Close。
type CommitStmts struct {
	findFileLookup   *sql.Stmt
	insertFileLookup *sql.Stmt
	findBlockSet     *sql.Stmt
	insertBlockSet   *sql.Stmt
}

// PrepareCommitStmts 一次性预编译 commitFileSet 热路径上的逐行语句。
func PrepareCommitStmts(ctx context.Context, tx *Tx) (*CommitStmts, error) {
	s := &CommitStmts{}
	stmts := []struct {
		dst  **sql.Stmt
		sql  string
		name string
	}{
		{&s.findFileLookup, sqlFindFileLookup, "查询文件记录"},
		{&s.insertFileLookup, sqlInsertFileLookup, "写入文件记录"},
		{&s.findBlockSet, sqlFindBlockSet, "查询块序列"},
		{&s.insertBlockSet, sqlInsertBlockSet, "写入块序列"},
	}
	for _, item := range stmts {
		stmt, err := tx.Prepare(ctx, item.sql)
		if err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("预编译%s语句失败: %w", item.name, err)
		}
		*item.dst = stmt
	}
	return s, nil
}

// Close 关闭全部预编译语句。事务提交/回滚时 database/sql 也会自动关闭，
// 这里显式关闭以便在长事务中尽早释放资源。
func (s *CommitStmts) Close() error {
	if s == nil {
		return nil
	}
	var firstErr error
	for _, stmt := range []*sql.Stmt{
		s.findFileLookup, s.insertFileLookup, s.findBlockSet, s.insertBlockSet,
	} {
		if stmt == nil {
			continue
		}
		if err := stmt.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("关闭预编译语句失败: %w", err)
		}
	}
	return firstErr
}

// FindFileLookup 用预编译语句按 (path, type, blockset_id, meta_hash) 查找。
// 语义与 Queries.FindFileLookup 一致（不存在返回 ErrNotFound）。
func (s *CommitStmts) FindFileLookup(ctx context.Context, path, typ string, blocksetID int64, metaHash string) (*FileLookup, error) {
	if findFileLookupHook != nil {
		findFileLookupHook()
	}
	row := s.findFileLookup.QueryRowContext(ctx, path, typ, blocksetID, metaHash)
	f, err := scanFileLookup(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("文件记录 %q（%s）: %w", path, typ, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("查询文件记录 %q 失败: %w", path, err)
	}
	return f, nil
}

// InsertFileLookup 用预编译语句写入文件记录并回填 ID。
func (s *CommitStmts) InsertFileLookup(ctx context.Context, f *FileLookup) error {
	if f == nil {
		return errors.New("文件记录不能为空")
	}
	res, err := s.insertFileLookup.ExecContext(ctx,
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

// FindBlockSet 用预编译语句按 (full_hash, length) 查找块序列。
func (s *CommitStmts) FindBlockSet(ctx context.Context, fullHash string, length int64) (*BlockSet, error) {
	if findBlockSetHook != nil {
		findBlockSetHook()
	}
	row := s.findBlockSet.QueryRowContext(ctx, fullHash, length)
	bs, err := scanBlockSet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("块序列 %q（长度 %d）: %w", fullHash, length, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("查询块序列 %q 失败: %w", fullHash, err)
	}
	return bs, nil
}

// InsertBlockSet 用预编译语句写入块序列并回填 ID。
func (s *CommitStmts) InsertBlockSet(ctx context.Context, bs *BlockSet) error {
	if bs == nil {
		return errors.New("块序列记录不能为空")
	}
	res, err := s.insertBlockSet.ExecContext(ctx, bs.Length, bs.FullHash)
	if err != nil {
		return fmt.Errorf("写入块序列 %q 失败: %w", bs.FullHash, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("读取块序列 %q 的 ID 失败: %w", bs.FullHash, err)
	}
	bs.ID = id
	return nil
}
