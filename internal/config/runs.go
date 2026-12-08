package config

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const runColumns = `id, task_id, kind, started_at, finished_at, status,
	files_total, files_done, bytes_total, bytes_done, output, error`

// InsertRun 插入一条运行历史。
func (s *Store) InsertRun(ctx context.Context, r *RunHistory) error {
	if r == nil {
		return errors.New("运行历史不能为空")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO run_history (
		id, task_id, kind, started_at, finished_at, status,
		files_total, files_done, bytes_total, bytes_done, output, error
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.TaskID, r.Kind, r.StartedAt, nullableString(r.FinishedAt), r.Status,
		r.FilesTotal, r.FilesDone, r.BytesTotal, r.BytesDone,
		nullableString(r.Output), nullableString(r.Error),
	); err != nil {
		return fmt.Errorf("写入运行历史 %q 失败: %w", r.ID, err)
	}
	return nil
}

// UpdateRun 按 id 更新运行历史；记录不存在时返回 ErrNotFound。
func (s *Store) UpdateRun(ctx context.Context, r *RunHistory) error {
	if r == nil {
		return errors.New("运行历史不能为空")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE run_history SET
		task_id = ?, kind = ?, started_at = ?, finished_at = ?, status = ?,
		files_total = ?, files_done = ?, bytes_total = ?, bytes_done = ?,
		output = ?, error = ?
		WHERE id = ?`,
		r.TaskID, r.Kind, r.StartedAt, nullableString(r.FinishedAt), r.Status,
		r.FilesTotal, r.FilesDone, r.BytesTotal, r.BytesDone,
		nullableString(r.Output), nullableString(r.Error), r.ID,
	)
	if err != nil {
		return fmt.Errorf("更新运行历史 %q 失败: %w", r.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取运行历史 %q 更新结果失败: %w", r.ID, err)
	}
	if affected == 0 {
		return fmt.Errorf("运行历史 %q: %w", r.ID, ErrNotFound)
	}
	return nil
}

// ListRuns 返回运行历史，按 started_at 倒序；taskID 为空表示全部任务，
// limit<=0 时使用默认值 100。
func (s *Store) ListRuns(ctx context.Context, taskID string, limit int) ([]RunHistory, error) {
	if limit <= 0 {
		limit = 100
	}
	query := `SELECT ` + runColumns + ` FROM run_history`
	args := make([]any, 0, 2)
	if taskID != "" {
		query += ` WHERE task_id = ?`
		args = append(args, taskID)
	}
	query += ` ORDER BY started_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询运行历史失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	runs := make([]RunHistory, 0)
	for rows.Next() {
		var (
			r                           RunHistory
			finishedAt, output, errText sql.NullString
		)
		if err := rows.Scan(
			&r.ID, &r.TaskID, &r.Kind, &r.StartedAt, &finishedAt, &r.Status,
			&r.FilesTotal, &r.FilesDone, &r.BytesTotal, &r.BytesDone,
			&output, &errText,
		); err != nil {
			return nil, fmt.Errorf("读取运行历史失败: %w", err)
		}
		r.FinishedAt = finishedAt.String
		r.Output = output.String
		r.Error = errText.String
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取运行历史失败: %w", err)
	}
	return runs, nil
}
