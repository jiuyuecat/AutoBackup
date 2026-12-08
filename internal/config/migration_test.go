package config

import (
	"context"
	"path/filepath"
	"testing"
)

// TestMigrateV2UpdatesLegacyDefaults 模拟旧版本数据库：删除 v2 迁移记录并把
// 监听设置写回旧默认值，重新打开后应迁移为 0.0.0.0:8200。
func TestMigrateV2UpdatesLegacyDefaults(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "backupd.db")

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 2`); err != nil {
		t.Fatalf("删除 v2 迁移记录失败: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE settings SET value = '127.0.0.1' WHERE key = 'web.host'`); err != nil {
		t.Fatalf("写入旧 web.host 失败: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE settings SET value = '8765' WHERE key = 'web.port'`); err != nil {
		t.Fatalf("写入旧 web.port 失败: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("重新 Open 失败: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	settings, err := reopened.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings 失败: %v", err)
	}
	if settings["web.host"] != "0.0.0.0" || settings["web.port"] != "8200" {
		t.Fatalf("旧默认值迁移结果 = host %q port %q，期望 0.0.0.0:8200",
			settings["web.host"], settings["web.port"])
	}
}
