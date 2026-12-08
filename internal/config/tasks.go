package config

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const taskColumns = `id, name, type, enabled, source_path, target_path, depth, schedule,
	schedule_days, compression_level, auto_delete, keep_count, keep_versions, keep_time,
	blocksize, dblock_size, created_at, updated_at`

// ListTasks 返回全部任务（含过滤器），按 id 升序。
func (s *Store) ListTasks(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("查询任务列表失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	tasks := make([]Task, 0)
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("读取任务列表失败: %w", err)
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取任务列表失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("关闭任务列表查询失败: %w", err)
	}

	if len(tasks) == 0 {
		return tasks, nil
	}

	byID := make(map[string]int, len(tasks))
	for i := range tasks {
		byID[tasks[i].ID] = i
	}
	filters, err := s.listFilters(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, f := range filters {
		if i, ok := byID[f.TaskID]; ok {
			tasks[i].Filters = append(tasks[i].Filters, f)
		}
	}
	return tasks, nil
}

// GetTask 返回单个任务及其过滤器；任务不存在时返回 ErrNotFound。
func (s *Store) GetTask(ctx context.Context, id string) (Task, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id)
	task, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, fmt.Errorf("任务 %q: %w", id, ErrNotFound)
	}
	if err != nil {
		return Task{}, fmt.Errorf("查询任务 %q 失败: %w", id, err)
	}
	filters, err := s.listFilters(ctx, id)
	if err != nil {
		return Task{}, err
	}
	task.Filters = filters
	return task, nil
}

// CreateTask 在一个事务里写入任务、过滤器与初始任务状态行。
// 字段合法性由调用方通过 ValidateTask 检查。
func (s *Store) CreateTask(ctx context.Context, t *Task) error {
	if t == nil {
		return errors.New("任务不能为空")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始创建任务 %q 的事务失败: %w", t.ID, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `INSERT INTO tasks (
		id, name, type, enabled, source_path, target_path, depth, schedule,
		schedule_days, compression_level, auto_delete, keep_count, keep_versions,
		keep_time, blocksize, dblock_size, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Name, t.Type, boolToInt(t.Enabled), t.SourcePath, t.TargetPath,
		t.Depth, t.Schedule, t.ScheduleDays, t.CompressionLevel, boolToInt(t.AutoDelete),
		t.KeepCount, t.KeepVersions, t.KeepTime, t.Blocksize, t.DblockSize,
		t.CreatedAt, t.UpdatedAt,
	); err != nil {
		return fmt.Errorf("创建任务 %q 失败: %w", t.ID, err)
	}
	if err := insertFilters(ctx, tx, t); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO task_state (task_id) VALUES (?)`, t.ID,
	); err != nil {
		return fmt.Errorf("初始化任务 %q 状态失败: %w", t.ID, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交创建任务 %q 失败: %w", t.ID, err)
	}
	return nil
}

// UpdateTask 更新任务字段并整体替换过滤器；created_at 保持数据库原值。
// 字段合法性由调用方通过 ValidateTask 检查。
func (s *Store) UpdateTask(ctx context.Context, t *Task) error {
	if t == nil {
		return errors.New("任务不能为空")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始更新任务 %q 的事务失败: %w", t.ID, err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE tasks SET
		name = ?, type = ?, enabled = ?, source_path = ?, target_path = ?,
		depth = ?, schedule = ?, schedule_days = ?, compression_level = ?,
		auto_delete = ?, keep_count = ?, keep_versions = ?, keep_time = ?,
		blocksize = ?, dblock_size = ?, updated_at = ?
		WHERE id = ?`,
		t.Name, t.Type, boolToInt(t.Enabled), t.SourcePath, t.TargetPath,
		t.Depth, t.Schedule, t.ScheduleDays, t.CompressionLevel,
		boolToInt(t.AutoDelete), t.KeepCount, t.KeepVersions, t.KeepTime,
		t.Blocksize, t.DblockSize, t.UpdatedAt, t.ID,
	)
	if err != nil {
		return fmt.Errorf("更新任务 %q 失败: %w", t.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取任务 %q 更新结果失败: %w", t.ID, err)
	}
	if affected == 0 {
		return fmt.Errorf("任务 %q: %w", t.ID, ErrNotFound)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM task_filters WHERE task_id = ?`, t.ID); err != nil {
		return fmt.Errorf("删除任务 %q 的旧过滤器失败: %w", t.ID, err)
	}
	if err := insertFilters(ctx, tx, t); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交更新任务 %q 失败: %w", t.ID, err)
	}
	return nil
}

// DeleteTask 删除任务；task_filters 与 task_state 依赖外键级联删除。
func (s *Store) DeleteTask(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("删除任务 %q 失败: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取任务 %q 删除结果失败: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("任务 %q: %w", id, ErrNotFound)
	}
	return nil
}

// listFilters 按 ord、id 升序读取过滤器；taskID 为空时读取全部任务的过滤器。
func (s *Store) listFilters(ctx context.Context, taskID string) ([]Filter, error) {
	query := `SELECT id, task_id, kind, pattern, ord FROM task_filters`
	args := make([]any, 0, 1)
	if taskID != "" {
		query += ` WHERE task_id = ?`
		args = append(args, taskID)
	}
	query += ` ORDER BY ord, id`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询任务过滤器失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	filters := make([]Filter, 0)
	for rows.Next() {
		var f Filter
		if err := rows.Scan(&f.ID, &f.TaskID, &f.Kind, &f.Pattern, &f.Ord); err != nil {
			return nil, fmt.Errorf("读取任务过滤器失败: %w", err)
		}
		filters = append(filters, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取任务过滤器失败: %w", err)
	}
	return filters, nil
}

// insertFilters 写入任务过滤器，并把生成的 ID 与任务 ID 回填到 t.Filters。
func insertFilters(ctx context.Context, tx *sql.Tx, t *Task) error {
	for i := range t.Filters {
		f := &t.Filters[i]
		res, err := tx.ExecContext(ctx,
			`INSERT INTO task_filters (task_id, kind, pattern, ord) VALUES (?, ?, ?, ?)`,
			t.ID, f.Kind, f.Pattern, f.Ord,
		)
		if err != nil {
			return fmt.Errorf("写入任务 %q 的第 %d 个过滤器失败: %w", t.ID, i+1, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("读取任务 %q 第 %d 个过滤器 ID 失败: %w", t.ID, i+1, err)
		}
		f.ID = id
		f.TaskID = t.ID
	}
	return nil
}

func scanTask(scanner interface{ Scan(dest ...any) error }) (Task, error) {
	var (
		t                   Task
		enabled, autoDelete int
	)
	err := scanner.Scan(
		&t.ID, &t.Name, &t.Type, &enabled, &t.SourcePath, &t.TargetPath,
		&t.Depth, &t.Schedule, &t.ScheduleDays, &t.CompressionLevel, &autoDelete,
		&t.KeepCount, &t.KeepVersions, &t.KeepTime, &t.Blocksize, &t.DblockSize,
		&t.CreatedAt, &t.UpdatedAt,
	)
	if err != nil {
		return Task{}, err
	}
	t.Enabled = enabled != 0
	t.AutoDelete = autoDelete != 0
	return t, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
