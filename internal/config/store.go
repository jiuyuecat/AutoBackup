// Package config 提供应用数据库 backupd.db 的访问层：版本化迁移、设置、
// 任务及其过滤器、任务状态与运行历史。
package config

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

const (
	// busy_timeout 与 foreign_keys 是连接级 PRAGMA，需在每条连接上设置。
	busyTimeoutPragma = "PRAGMA busy_timeout = 5000"
	foreignKeysPragma = "PRAGMA foreign_keys = ON"
)

// Store 是应用数据库句柄。
type Store struct {
	db   *sql.DB
	path string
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

// Open 打开（必要时创建）应用数据库，创建父目录，启用 WAL、busy_timeout
// 与 foreign_keys，执行待应用的迁移并补齐缺失的默认设置。
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("数据库路径不能为空")
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建数据库目录 %q 失败: %w", dir, err)
	}

	drv := &sqlite.Driver{}
	drv.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		for _, stmt := range []string{busyTimeoutPragma, foreignKeysPragma} {
			if _, err := conn.ExecContext(context.Background(), stmt, nil); err != nil {
				return fmt.Errorf("执行连接初始化语句 %q 失败: %w", stmt, err)
			}
		}
		return nil
	})

	db := sql.OpenDB(driverConnector{drv: drv, name: path})
	// 单连接保证写事务串行，并让连接级 PRAGMA 始终对全部查询生效。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db, path: path}
	if err := s.initialize(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭数据库。
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("关闭应用数据库失败: %w", err)
	}
	return nil
}

func (s *Store) initialize(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("打开应用数据库 %q 失败: %w", s.path, err)
	}

	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return fmt.Errorf("启用 WAL 日志模式失败: %w", err)
	}
	for _, stmt := range []string{busyTimeoutPragma, foreignKeysPragma} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("执行初始化语句 %q 失败: %w", stmt, err)
		}
	}

	if err := s.migrate(ctx); err != nil {
		return err
	}
	if err := s.ensureDefaultSettings(ctx); err != nil {
		return err
	}
	return nil
}
