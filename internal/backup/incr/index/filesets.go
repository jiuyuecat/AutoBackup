package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ---------------------------------- fileset ---------------------------------

const filesetColumns = `id, volume_id, timestamp, file_count, total_size, is_full, source_os`

// InsertFileSet 写入版本记录并回填 ID。
func (q *Queries) InsertFileSet(ctx context.Context, fs *FileSet) error {
	if fs == nil {
		return errors.New("版本记录不能为空")
	}
	res, err := q.q.ExecContext(ctx, `INSERT INTO fileset
		(volume_id, timestamp, file_count, total_size, is_full, source_os)
		VALUES (?, ?, ?, ?, ?, ?)`,
		fs.VolumeID, fs.Timestamp, fs.FileCount, fs.TotalSize, boolToInt(fs.IsFull), fs.SourceOS,
	)
	if err != nil {
		return fmt.Errorf("写入版本 %q 失败: %w", fs.Timestamp, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("读取版本 %q 的 ID 失败: %w", fs.Timestamp, err)
	}
	fs.ID = id
	return nil
}

// GetFileSet 按 ID 读取版本；不存在时返回 ErrNotFound。
func (q *Queries) GetFileSet(ctx context.Context, id int64) (*FileSet, error) {
	row := q.q.QueryRowContext(ctx, `SELECT `+filesetColumns+` FROM fileset WHERE id = ?`, id)
	fs, err := scanFileSet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("版本 %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("读取版本 %d 失败: %w", id, err)
	}
	return fs, nil
}

// LatestFileSet 返回最新版本（timestamp DESC, id DESC）；没有任何版本时
// 返回 ErrNotFound。
func (q *Queries) LatestFileSet(ctx context.Context) (*FileSet, error) {
	row := q.q.QueryRowContext(ctx, `SELECT `+filesetColumns+`
		FROM fileset ORDER BY timestamp DESC, id DESC LIMIT 1`)
	fs, err := scanFileSet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("最新版本: %w", ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("读取最新版本失败: %w", err)
	}
	return fs, nil
}

// ListFileSets 返回全部版本，按 timestamp DESC, id DESC 排序。
func (q *Queries) ListFileSets(ctx context.Context) ([]FileSet, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT `+filesetColumns+`
		FROM fileset ORDER BY timestamp DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("查询版本列表失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	filesets := make([]FileSet, 0)
	for rows.Next() {
		fs, err := scanFileSet(rows)
		if err != nil {
			return nil, fmt.Errorf("读取版本列表失败: %w", err)
		}
		filesets = append(filesets, *fs)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取版本列表失败: %w", err)
	}
	return filesets, nil
}

// UpdateFileSetVolume 把版本关联的清单卷改为新的 dlist 卷。
func (q *Queries) UpdateFileSetVolume(ctx context.Context, filesetID, volumeID int64) error {
	res, err := q.q.ExecContext(ctx, `UPDATE fileset SET volume_id = ? WHERE id = ?`, volumeID, filesetID)
	if err != nil {
		return fmt.Errorf("更新版本 %d 的清单卷失败: %w", filesetID, err)
	}
	return checkAffected(res, fmt.Sprintf("版本 %d", filesetID))
}

// DeleteFileSet 删除版本；filesetentry 依赖外键级联删除。版本不存在时
// 返回 ErrNotFound。
func (q *Queries) DeleteFileSet(ctx context.Context, id int64) error {
	res, err := q.q.ExecContext(ctx, `DELETE FROM fileset WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("删除版本 %d 失败: %w", id, err)
	}
	if err := checkAffected(res, fmt.Sprintf("版本 %d", id)); err != nil {
		return err
	}
	return nil
}

func scanFileSet(scanner interface{ Scan(dest ...any) error }) (*FileSet, error) {
	var (
		fs     FileSet
		isFull int
	)
	if err := scanner.Scan(
		&fs.ID, &fs.VolumeID, &fs.Timestamp, &fs.FileCount, &fs.TotalSize, &isFull, &fs.SourceOS,
	); err != nil {
		return nil, err
	}
	fs.IsFull = isFull != 0
	return &fs, nil
}

// -------------------------------- filesetentry -------------------------------

// InsertFileSetEntry 把文件加入版本。
func (q *Queries) InsertFileSetEntry(ctx context.Context, filesetID, fileID int64) error {
	_, err := q.q.ExecContext(ctx, `INSERT INTO filesetentry (fileset_id, file_id) VALUES (?, ?)`,
		filesetID, fileID)
	if err != nil {
		return fmt.Errorf("把文件 %d 加入版本 %d 失败: %w", fileID, filesetID, err)
	}
	return nil
}

// ListFileSetEntries 返回版本内的全部条目，按 file_id 升序。
func (q *Queries) ListFileSetEntries(ctx context.Context, filesetID int64) ([]FileSetEntry, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT fileset_id, file_id FROM filesetentry
		WHERE fileset_id = ? ORDER BY file_id`, filesetID)
	if err != nil {
		return nil, fmt.Errorf("查询版本 %d 的条目失败: %w", filesetID, err)
	}
	defer func() { _ = rows.Close() }()

	entries := make([]FileSetEntry, 0)
	for rows.Next() {
		var e FileSetEntry
		if err := rows.Scan(&e.FileSetID, &e.FileID); err != nil {
			return nil, fmt.Errorf("读取版本 %d 的条目失败: %w", filesetID, err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取版本 %d 的条目失败: %w", filesetID, err)
	}
	return entries, nil
}

// DeleteFileSetEntries 删除版本内的全部条目（不删除版本本身）。
func (q *Queries) DeleteFileSetEntries(ctx context.Context, filesetID int64) error {
	if _, err := q.q.ExecContext(ctx, `DELETE FROM filesetentry WHERE fileset_id = ?`, filesetID); err != nil {
		return fmt.Errorf("删除版本 %d 的条目失败: %w", filesetID, err)
	}
	return nil
}
