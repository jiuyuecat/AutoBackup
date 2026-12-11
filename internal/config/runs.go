package config

import (
	"context"
	"errors"
	"fmt"
)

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
