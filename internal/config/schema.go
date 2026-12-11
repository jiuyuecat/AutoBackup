package config

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// migration 是一次 schema 变更。版本号必须为正且严格递增；已发布的迁移
// 不得修改，只能追加新版本。
type migration struct {
	version int
	apply   func(ctx context.Context, tx *sql.Tx) error
}

var migrations = []migration{
	{version: 1, apply: migrateV1},
	{version: 2, apply: migrateV2},
	{version: 3, apply: migrateV3},
	{version: 4, apply: migrateV4},
	{version: 5, apply: migrateV5},
	{version: 6, apply: migrateV6},
}

// schemaV1 是 DEVELOPMENT.md 第 5 节定义的应用库结构。
var schemaV1 = []string{
	`CREATE TABLE settings (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE tasks (
		id                TEXT PRIMARY KEY,
		name              TEXT NOT NULL,
		type              TEXT NOT NULL CHECK (type IN ('full','incremental')),
		enabled           INTEGER NOT NULL DEFAULT 1,
		source_path       TEXT NOT NULL,
		target_path       TEXT NOT NULL,
		depth             INTEGER NOT NULL DEFAULT 0,
		schedule          TEXT NOT NULL,
		schedule_days     TEXT NOT NULL DEFAULT 'all',
		compression_level INTEGER NOT NULL DEFAULT 6,
		auto_delete       INTEGER NOT NULL DEFAULT 0,
		keep_count        INTEGER NOT NULL DEFAULT 0,
		keep_versions     INTEGER NOT NULL DEFAULT 0,
		keep_time         TEXT NOT NULL DEFAULT '',
		blocksize         INTEGER NOT NULL DEFAULT 1048576,
		dblock_size       INTEGER NOT NULL DEFAULT 52428800,
		created_at        TEXT NOT NULL,
		updated_at        TEXT NOT NULL
	)`,
	`CREATE TABLE task_filters (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
		kind    TEXT NOT NULL CHECK (kind IN ('include','exclude')),
		pattern TEXT NOT NULL,
		ord     INTEGER NOT NULL
	)`,
	`CREATE TABLE task_state (
		task_id         TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
		next_run        TEXT,
		last_run        TEXT,
		last_status     TEXT,
		last_elapsed_ms INTEGER,
		last_error      TEXT
	)`,
	`CREATE TABLE run_history (
		id           TEXT PRIMARY KEY,
		task_id      TEXT NOT NULL,
		kind         TEXT NOT NULL,
		started_at   TEXT NOT NULL,
		finished_at  TEXT,
		status       TEXT NOT NULL,
		files_total  INTEGER NOT NULL DEFAULT 0,
		files_done   INTEGER NOT NULL DEFAULT 0,
		bytes_total  INTEGER NOT NULL DEFAULT 0,
		bytes_done   INTEGER NOT NULL DEFAULT 0,
		output       TEXT,
		error        TEXT
	)`,
}

func migrateV1(ctx context.Context, tx *sql.Tx) error {
	for i, stmt := range schemaV1 {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("执行第 %d 条 schema 语句失败: %w", i+1, err)
		}
	}
	return nil
}

// migrateV2 把旧版本的默认监听地址/端口成对迁移为新的默认值：
// 127.0.0.1:8765 → 0.0.0.0:8200。只有 host 与 port 同时仍是旧默认值时才
// 迁移，避免把用户显式设置的 127.0.0.1 + 自定义端口静默改成 0.0.0.0。
func migrateV2(ctx context.Context, tx *sql.Tx) error {
	var legacy int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings
		WHERE (key = 'web.host' AND value = '127.0.0.1')
		   OR (key = 'web.port' AND value = '8765')`).Scan(&legacy); err != nil {
		return fmt.Errorf("检查 v2 迁移旧默认值失败: %w", err)
	}
	if legacy != 2 {
		return nil
	}
	statements := []string{
		`UPDATE settings SET value = '0.0.0.0' WHERE key = 'web.host' AND value = '127.0.0.1'`,
		`UPDATE settings SET value = '8200' WHERE key = 'web.port' AND value = '8765'`,
	}
	for i, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("执行第 %d 条 v2 迁移语句失败: %w", i+1, err)
		}
	}
	return nil
}

// migrateV3 删除已下线的消息模板与界面文本设置。
func migrateV3(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM settings WHERE key IN ('msg', 'ui.labels')`,
	); err != nil {
		return fmt.Errorf("执行 v3 迁移失败: %w", err)
	}
	return nil
}

// migrateV4 删除已下线的运行模式与并行上限设置；备份任务固定为无上限并发。
func migrateV4(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM settings WHERE key IN ('mode', 'parallel.max')`,
	); err != nil {
		return fmt.Errorf("执行 v4 迁移失败: %w", err)
	}
	return nil
}

// migrateV5 扩展 task_filters.kind 的 CHECK 约束，允许 exclude_dir。
// SQLite 不能直接修改 CHECK 约束，按官方推荐方式重建表：建新表、复制原数据
// （显式复制 id，保持旧行 ID 与 ord）、删旧表、改名。
func migrateV5(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE task_filters_new (
			id      INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
			kind    TEXT NOT NULL CHECK (kind IN ('include','exclude','exclude_dir')),
			pattern TEXT NOT NULL,
			ord     INTEGER NOT NULL
		)`,
		`INSERT INTO task_filters_new (id, task_id, kind, pattern, ord)
			SELECT id, task_id, kind, pattern, ord FROM task_filters`,
		`DROP TABLE task_filters`,
		`ALTER TABLE task_filters_new RENAME TO task_filters`,
	}
	for i, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("执行第 %d 条 v5 迁移语句失败: %w", i+1, err)
		}
	}
	return nil
}

// migrateV6 把上一版默认监听 0.0.0.0:8200 的端口迁移为 8234，避免升级后
// 仍占用 8200。只有 host 也仍为旧默认值时才迁移，避免覆盖用户自定义端口。
func migrateV6(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE settings SET value = '8234' WHERE key = 'web.port' AND value = '8200'
			AND EXISTS (SELECT 1 FROM settings WHERE key = 'web.host' AND value = '0.0.0.0')`,
	); err != nil {
		return fmt.Errorf("执行 v6 迁移失败: %w", err)
	}
	return nil
}

func validateMigrations() error {
	last := 0
	for i, m := range migrations {
		if m.version <= last {
			return fmt.Errorf("数据库迁移定义无效：索引 %d 的版本 %d 未严格递增", i, m.version)
		}
		if m.apply == nil {
			return fmt.Errorf("数据库迁移定义无效：版本 %d 缺少迁移函数", m.version)
		}
		last = m.version
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	if err := validateMigrations(); err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始数据库迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("创建 schema_migrations 表失败: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("读取已应用迁移版本失败: %w", err)
	}
	applied := make(map[int]bool, len(migrations))
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			_ = rows.Close()
			return fmt.Errorf("读取已应用迁移版本失败: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("读取已应用迁移版本失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("关闭迁移版本查询失败: %w", err)
	}

	appliedAt := time.Now().UTC().Format(time.RFC3339)
	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if err := m.apply(ctx, tx); err != nil {
			return fmt.Errorf("执行数据库迁移 v%d 失败: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			m.version, appliedAt,
		); err != nil {
			return fmt.Errorf("记录数据库迁移 v%d 失败: %w", m.version, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交数据库迁移失败: %w", err)
	}
	return nil
}
