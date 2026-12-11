package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ---------------------------------- fileset ---------------------------------

const filesetColumns = `id, volume_id, timestamp, file_count, total_size, is_full, source_os`

// batchInsertLimit 是单条批量 INSERT 携带的最大 VALUES 组数。远低于 SQLite
// 的 SQLITE_MAX_COMPOUND_SELECT / 变量上限，也避免生成过长的 SQL 文本。
const batchInsertLimit = 500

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

// sqlInsertFileSetEntry 是 commitFileSet 热路径上复用的插入语句。
const sqlInsertFileSetEntry = `INSERT INTO filesetentry (fileset_id, file_id) VALUES (?, ?)`

// InsertFileSetEntry 把文件加入版本。
func (q *Queries) InsertFileSetEntry(ctx context.Context, filesetID, fileID int64) error {
	_, err := q.q.ExecContext(ctx, sqlInsertFileSetEntry, filesetID, fileID)
	if err != nil {
		return fmt.Errorf("把文件 %d 加入版本 %d 失败: %w", fileID, filesetID, err)
	}
	return nil
}

// InsertFileSetEntries 把一批文件加入版本，每批最多 batchInsertLimit 组。
// fileIDs 应是不重复的文件 ID 列表；重复值会触发主键冲突（与逐条
// InsertFileSetEntry 的语义一致）。空列表直接返回 nil。需跨批原子性时
// 调用方应先 Begin 事务。
func (q *Queries) InsertFileSetEntries(ctx context.Context, filesetID int64, fileIDs []int64) error {
	for start := 0; start < len(fileIDs); start += batchInsertLimit {
		end := start + batchInsertLimit
		if end > len(fileIDs) {
			end = len(fileIDs)
		}
		batch := fileIDs[start:end]
		values := make([]string, len(batch))
		args := make([]any, 0, len(batch)*2)
		for i, fileID := range batch {
			values[i] = `(?, ?)`
			args = append(args, filesetID, fileID)
		}
		query := `INSERT INTO filesetentry (fileset_id, file_id) VALUES ` + strings.Join(values, ",")
		if _, err := q.q.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("批量把 %d 个文件加入版本 %d 失败: %w", len(batch), filesetID, err)
		}
	}
	return nil
}

// DeleteFileSetEntries 删除版本内的全部条目（不删除版本本身）。
func (q *Queries) DeleteFileSetEntries(ctx context.Context, filesetID int64) error {
	if _, err := q.q.ExecContext(ctx, `DELETE FROM filesetentry WHERE fileset_id = ?`, filesetID); err != nil {
		return fmt.Errorf("删除版本 %d 的条目失败: %w", filesetID, err)
	}
	return nil
}
