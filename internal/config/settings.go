package config

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// defaultSettings 是 Open 时补齐的默认设置，取值见 DEVELOPMENT.md 第 5 节。
var defaultSettings = []struct {
	key   string
	value string
}{
	{key: "web.host", value: "127.0.0.1"},
	{key: "web.port", value: "8765"},
	{key: "web.open_browser", value: "true"},
	{key: "log.level", value: "info"},
	{key: "mode", value: "serial"},
	{key: "parallel.max", value: "4"},
	{key: "msg", value: ""},
	{key: "ui.labels", value: "{}"},
}

// ensureDefaultSettings 用 INSERT OR IGNORE 补齐缺失的默认设置，不覆盖已有值。
func (s *Store) ensureDefaultSettings(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始写入默认设置事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, d := range defaultSettings {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)`,
			d.key, d.value,
		); err != nil {
			return fmt.Errorf("写入默认设置 %q 失败: %w", d.key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交默认设置失败: %w", err)
	}
	return nil
}

// GetSettings 返回全部设置。
func (s *Store) GetSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, fmt.Errorf("查询设置失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	settings := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("读取设置失败: %w", err)
		}
		settings[key] = value
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取设置失败: %w", err)
	}
	return settings, nil
}

// SetSetting 写入或覆盖单个设置。
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	); err != nil {
		return fmt.Errorf("写入设置 %q 失败: %w", key, err)
	}
	return nil
}

// TaskState 相关查询使用 sql.Null* 映射可空列，空字符串按 NULL 写入。

// GetTaskState 返回任务状态；状态行不存在时返回 ErrNotFound。
func (s *Store) GetTaskState(ctx context.Context, taskID string) (TaskState, error) {
	var (
		ts                                      TaskState
		nextRun, lastRun, lastStatus, lastError sql.NullString
		lastElapsed                             sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx, `SELECT task_id, next_run, last_run, last_status,
		last_elapsed_ms, last_error FROM task_state WHERE task_id = ?`, taskID).Scan(
		&ts.TaskID, &nextRun, &lastRun, &lastStatus, &lastElapsed, &lastError,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskState{}, fmt.Errorf("任务 %q 状态: %w", taskID, ErrNotFound)
	}
	if err != nil {
		return TaskState{}, fmt.Errorf("查询任务 %q 状态失败: %w", taskID, err)
	}
	ts.NextRun = nextRun.String
	ts.LastRun = lastRun.String
	ts.LastStatus = lastStatus.String
	ts.LastElapsedMS = lastElapsed.Int64
	ts.LastError = lastError.String
	return ts, nil
}

// SetTaskState 写入或更新任务状态。
func (s *Store) SetTaskState(ctx context.Context, ts TaskState) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO task_state (
		task_id, next_run, last_run, last_status, last_elapsed_ms, last_error
	) VALUES (?, ?, ?, ?, ?, ?)
	ON CONFLICT(task_id) DO UPDATE SET
		next_run = excluded.next_run,
		last_run = excluded.last_run,
		last_status = excluded.last_status,
		last_elapsed_ms = excluded.last_elapsed_ms,
		last_error = excluded.last_error`,
		ts.TaskID, nullableString(ts.NextRun), nullableString(ts.LastRun),
		nullableString(ts.LastStatus), ts.LastElapsedMS, nullableString(ts.LastError),
	); err != nil {
		return fmt.Errorf("写入任务 %q 状态失败: %w", ts.TaskID, err)
	}
	return nil
}

func nullableString(v string) any {
	if v == "" {
		return nil
	}
	return v
}
