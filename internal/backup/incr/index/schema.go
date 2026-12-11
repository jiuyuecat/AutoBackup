package index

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
}

// schemaV1 是 DEVELOPMENT.md 第 6 节定义的索引库结构。
// 外键与级联语义必须与文档一致；deletedblock 故意不设外键，因为它要
// 保留指向已删除卷的块。
var schemaV1 = []string{
	`CREATE TABLE config (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE remotevolume (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		name       TEXT NOT NULL UNIQUE,
		type       TEXT NOT NULL CHECK (type IN ('blocks','index','files')),
		size       INTEGER NOT NULL DEFAULT 0,
		hash       TEXT NOT NULL DEFAULT '',
		state      TEXT NOT NULL,
		created_at TEXT NOT NULL
	)`,
	`CREATE TABLE fileset (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		volume_id  INTEGER NOT NULL REFERENCES remotevolume(id),
		timestamp  TEXT NOT NULL,
		file_count INTEGER NOT NULL,
		total_size INTEGER NOT NULL,
		is_full    INTEGER NOT NULL DEFAULT 1,
		source_os  TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE filelookup (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		path        TEXT NOT NULL,
		type        TEXT NOT NULL CHECK (type IN ('file','dir','symlink')),
		size        INTEGER NOT NULL,
		mtime_ns    INTEGER NOT NULL,
		meta_hash   TEXT NOT NULL,
		meta_json   TEXT NOT NULL,
		blockset_id INTEGER,
		link_target TEXT
	)`,
	`CREATE UNIQUE INDEX ux_filelookup
		ON filelookup(path, type, ifnull(blockset_id, 0), meta_hash)`,
	`CREATE TABLE filesetentry (
		fileset_id INTEGER NOT NULL REFERENCES fileset(id) ON DELETE CASCADE,
		file_id    INTEGER NOT NULL REFERENCES filelookup(id),
		PRIMARY KEY (fileset_id, file_id)
	)`,
	`CREATE TABLE blockset (
		id        INTEGER PRIMARY KEY AUTOINCREMENT,
		length    INTEGER NOT NULL,
		full_hash TEXT NOT NULL,
		UNIQUE (full_hash, length)
	)`,
	`CREATE TABLE block (
		id        INTEGER PRIMARY KEY AUTOINCREMENT,
		hash      TEXT NOT NULL,
		size      INTEGER NOT NULL,
		volume_id INTEGER NOT NULL REFERENCES remotevolume(id),
		UNIQUE (hash, size)
	)`,
	`CREATE TABLE blocksetentry (
		blockset_id INTEGER NOT NULL REFERENCES blockset(id) ON DELETE CASCADE,
		idx         INTEGER NOT NULL,
		block_id    INTEGER NOT NULL REFERENCES block(id),
		PRIMARY KEY (blockset_id, idx)
	)`,
	`CREATE TABLE blocklisthash (
		blockset_id INTEGER NOT NULL REFERENCES blockset(id) ON DELETE CASCADE,
		idx         INTEGER NOT NULL,
		hash        TEXT NOT NULL,
		PRIMARY KEY (blockset_id, idx)
	)`,
	`CREATE TABLE deletedblock (
		id        INTEGER PRIMARY KEY AUTOINCREMENT,
		hash      TEXT NOT NULL,
		size      INTEGER NOT NULL,
		volume_id INTEGER NOT NULL,
		UNIQUE (hash, size, volume_id)
	)`,
	`CREATE TABLE indexblocklink (
		index_volume_id INTEGER NOT NULL REFERENCES remotevolume(id),
		block_volume_id INTEGER NOT NULL REFERENCES remotevolume(id),
		PRIMARY KEY (index_volume_id, block_volume_id)
	)`,
}

func migrateV1(ctx context.Context, tx *sql.Tx) error {
	for i, stmt := range schemaV1 {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("执行第 %d 条索引库 schema 语句失败: %w", i+1, err)
		}
	}
	return nil
}

// schemaIndexesV2 是查询热路径依赖的二级索引。对账/保留/校验会按
// block_id、hash、file_id、volume_id 做 NOT EXISTS、JOIN 或按卷过滤；
// 没有这些索引时相关查询会退化为全表扫描的嵌套循环。
var schemaIndexesV2 = []string{
	`CREATE INDEX IF NOT EXISTS ix_block_volume ON block(volume_id)`,
	`CREATE INDEX IF NOT EXISTS ix_blocksetentry_block ON blocksetentry(block_id)`,
	`CREATE INDEX IF NOT EXISTS ix_blocklisthash_hash ON blocklisthash(hash)`,
	`CREATE INDEX IF NOT EXISTS ix_filesetentry_file ON filesetentry(file_id)`,
	`CREATE INDEX IF NOT EXISTS ix_filelookup_blockset ON filelookup(blockset_id)`,
	`CREATE INDEX IF NOT EXISTS ix_deletedblock_volume ON deletedblock(volume_id)`,
}

func migrateV2(ctx context.Context, tx *sql.Tx) error {
	for i, stmt := range schemaIndexesV2 {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("执行第 %d 条索引库索引语句失败: %w", i+1, err)
		}
	}
	return nil
}

func validateMigrations() error {
	last := 0
	for i, m := range migrations {
		if m.version <= last {
			return fmt.Errorf("索引库迁移定义无效：索引 %d 的版本 %d 未严格递增", i, m.version)
		}
		if m.apply == nil {
			return fmt.Errorf("索引库迁移定义无效：版本 %d 缺少迁移函数", m.version)
		}
		last = m.version
	}
	return nil
}

func (d *DB) migrate(ctx context.Context) error {
	if err := validateMigrations(); err != nil {
		return err
	}

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始索引库迁移事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("创建索引库 schema_migrations 表失败: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("读取索引库已应用迁移版本失败: %w", err)
	}
	applied := make(map[int]bool, len(migrations))
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			_ = rows.Close()
			return fmt.Errorf("读取索引库已应用迁移版本失败: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("读取索引库已应用迁移版本失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("关闭索引库迁移版本查询失败: %w", err)
	}

	appliedAt := time.Now().UTC().Format(time.RFC3339)
	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if err := m.apply(ctx, tx); err != nil {
			return fmt.Errorf("执行索引库迁移 v%d 失败: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			m.version, appliedAt,
		); err != nil {
			return fmt.Errorf("记录索引库迁移 v%d 失败: %w", m.version, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交索引库迁移失败: %w", err)
	}
	return nil
}
