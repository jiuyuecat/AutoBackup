// Package index 提供每个增量任务独立的索引数据库（data/index/{taskid}.db）
// 的打开、版本化迁移与 DAO。
//
// 库结构见 docs/DEVELOPMENT.md 第 6 节；本包只负责索引数据的持久化，
// 不参与备份编排、不读写备份卷文件。所有 SQL 均参数化；需要多语句原子
// 写入时使用 DB.Begin 获取 Tx，并在 Tx 上调用同一组方法。
//
// 由于连接池被限制为单连接（写事务串行），持有一个 Tx 期间不要在 DB 上
// 发起查询，否则会等待到事务结束。
package index

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
)

// ErrNotFound 表示查询的记录不存在。
var ErrNotFound = errors.New("记录不存在")

// 连接级 PRAGMA：每次新建连接都需要设置，因此放在连接钩子里。
const (
	busyTimeoutPragma = "PRAGMA busy_timeout = 5000"
	foreignKeysPragma = "PRAGMA foreign_keys = ON"
)

// querier 是 *sql.DB 与 *sql.Tx 共有的最小接口，让同一套查询方法可以
// 同时挂到 DB 与 Tx 上。
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Queries 是一组绑定到数据库或事务上的 DAO 方法。调用方不直接构造它：
// DB 内嵌一个绑定到连接池的实例，Tx 内嵌一个绑定到事务的实例。
//
// 在 *DB 上调用时每条语句是独立事务；需要跨语句原子性时改用 *Tx。
type Queries struct {
	q querier
}

// DB 是增量索引数据库句柄。
type DB struct {
	*Queries

	db   *sql.DB
	path string
}

// Tx 是一个索引数据库写事务。Commit/Rollback 之后不应继续使用。
type Tx struct {
	*Queries

	tx *sql.Tx
}

// driverConnector 把私有 sqlite.Driver 适配为 database/sql 连接器，避免
// 影响进程级的 "sqlite" 驱动注册。
type driverConnector struct {
	drv  *sqlite.Driver
	name string
}

func (c driverConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.drv.Open(c.name)
}

func (c driverConnector) Driver() driver.Driver { return c.drv }

// Open 打开（必要时创建）索引数据库：创建父目录、启用 WAL/busy_timeout/
// foreign_keys，并执行尚未应用的迁移。重复打开同一个库是幂等的。
//
// Open 不写入任何 config 键，因此不会覆盖已有配置；blocksize、hash 等
// 一致性校验由调用方负责。
func Open(path string) (*DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("索引数据库路径不能为空")
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建索引数据库目录 %q 失败: %w", dir, err)
	}

	drv := &sqlite.Driver{}
	drv.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		for _, stmt := range []string{busyTimeoutPragma, foreignKeysPragma} {
			if _, err := conn.ExecContext(context.Background(), stmt, nil); err != nil {
				return fmt.Errorf("执行索引库连接初始化语句 %q 失败: %w", stmt, err)
			}
		}
		return nil
	})

	db := sql.OpenDB(driverConnector{drv: drv, name: path})
	// 单连接保证写事务串行，并让连接级 PRAGMA 始终对全部查询生效。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	d := &DB{Queries: &Queries{q: db}, db: db, path: path}
	if err := d.initialize(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return d, nil
}

// Close 关闭数据库。可重复调用。
func (d *DB) Close() error {
	if d == nil || d.db == nil {
		return nil
	}
	if err := d.db.Close(); err != nil {
		return fmt.Errorf("关闭索引数据库 %q 失败: %w", d.path, err)
	}
	return nil
}

// Begin 开始一个事务，返回的 Tx 提供与 DB 相同的 DAO 方法。
func (d *DB) Begin(ctx context.Context) (*Tx, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开始索引数据库事务失败: %w", err)
	}
	return &Tx{Queries: &Queries{q: tx}, tx: tx}, nil
}

// Commit 提交事务。
func (t *Tx) Commit() error {
	if t == nil || t.tx == nil {
		return errors.New("索引数据库事务不可用")
	}
	if err := t.tx.Commit(); err != nil {
		return fmt.Errorf("提交索引数据库事务失败: %w", err)
	}
	return nil
}

// Rollback 回滚事务。事务已结束（已提交或已回滚）时返回错误。
func (t *Tx) Rollback() error {
	if t == nil || t.tx == nil {
		return errors.New("索引数据库事务不可用")
	}
	if err := t.tx.Rollback(); err != nil {
		return fmt.Errorf("回滚索引数据库事务失败: %w", err)
	}
	return nil
}

func (d *DB) initialize(ctx context.Context) error {
	if err := d.db.PingContext(ctx); err != nil {
		return fmt.Errorf("打开索引数据库 %q 失败: %w", d.path, err)
	}

	// journal_mode 是库级设置，且不能在事务内修改，因此在迁移前单独执行。
	var mode string
	if err := d.db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return fmt.Errorf("启用索引数据库 WAL 日志模式失败: %w", err)
	}
	for _, stmt := range []string{busyTimeoutPragma, foreignKeysPragma} {
		if _, err := d.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("执行索引数据库初始化语句 %q 失败: %w", stmt, err)
		}
	}

	if err := d.migrate(ctx); err != nil {
		return err
	}
	// 单 v1 schema 不做版本升级；新增的 repair_verify_plan 表用幂等建表让
	// 老 v1 库平滑获得能力，而不改变 schema_migrations 版本。
	if err := d.ensureRepairTables(ctx); err != nil {
		return err
	}
	return nil
}

// ensureRepairTables 幂等创建校验修复计划表。可重复调用。
func (d *DB) ensureRepairTables(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS repair_verify_plan (
		id         INTEGER PRIMARY KEY CHECK (id = 1),
		signature  TEXT NOT NULL,
		created_at TEXT NOT NULL,
		payload    TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("创建校验修复计划表失败: %w", err)
	}
	return nil
}
