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

// TestMigrateV3RemovesRetiredSettings 模拟旧库仍保存已下线设置的情况，
// 重新打开后应删除 msg 与 ui.labels。
func TestMigrateV3RemovesRetiredSettings(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "backupd.db")

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	if err := store.SetSetting(ctx, "msg", "旧消息模板"); err != nil {
		t.Fatalf("写入旧 msg 失败: %v", err)
	}
	if err := store.SetSetting(ctx, "ui.labels", `{"brand_title":"旧标题"}`); err != nil {
		t.Fatalf("写入旧 ui.labels 失败: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 3`); err != nil {
		t.Fatalf("删除 v3 迁移记录失败: %v", err)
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
	for _, key := range []string{"msg", "ui.labels"} {
		if _, present := settings[key]; present {
			t.Fatalf("下线设置 %q 仍然存在", key)
		}
	}
}

// TestMigrateV4RemovesRetiredSettings 模拟旧库仍保存运行模式与并行上限的情况，
// 重新打开后应删除 mode 与 parallel.max。
func TestMigrateV4RemovesRetiredSettings(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "backupd.db")

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	if err := store.SetSetting(ctx, "mode", "parallel"); err != nil {
		t.Fatalf("写入旧 mode 失败: %v", err)
	}
	if err := store.SetSetting(ctx, "parallel.max", "8"); err != nil {
		t.Fatalf("写入旧 parallel.max 失败: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 4`); err != nil {
		t.Fatalf("删除 v4 迁移记录失败: %v", err)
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
	for _, key := range []string{"mode", "parallel.max"} {
		if _, present := settings[key]; present {
			t.Fatalf("下线设置 %q 仍然存在", key)
		}
	}
}
