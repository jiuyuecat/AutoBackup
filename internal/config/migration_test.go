package config

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// TestMigrateV2UpdatesLegacyDefaults 模拟旧版本数据库：删除 v2/v6 迁移记录并把
// 监听设置写回旧默认值，重新打开后应经过 v2 与 v6 迁移为 0.0.0.0:8234。
func TestMigrateV2UpdatesLegacyDefaults(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "backupd.db")

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version IN (2, 6)`); err != nil {
		t.Fatalf("删除 v2/v6 迁移记录失败: %v", err)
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
	if settings["web.host"] != "0.0.0.0" || settings["web.port"] != "8234" {
		t.Fatalf("旧默认值迁移结果 = host %q port %q，期望 0.0.0.0:8234",
			settings["web.host"], settings["web.port"])
	}
}

// TestMigrateV6UpdatesPort 模拟上一版默认端口仍为 8200 的数据库：
// v6 应迁移为 8234；用户显式设置的其他端口保持不变。
func TestMigrateV6UpdatesPort(t *testing.T) {
	tests := []struct {
		name string
		port string
		want string
	}{
		{name: "旧默认端口", port: "8200", want: "8234"},
		{name: "自定义端口", port: "9000", want: "9000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "backupd.db")

			store, err := Open(path)
			if err != nil {
				t.Fatalf("Open 失败: %v", err)
			}
			if err := store.SetSetting(ctx, "web.port", tt.port); err != nil {
				t.Fatalf("写入 web.port 失败: %v", err)
			}
			if _, err := store.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 6`); err != nil {
				t.Fatalf("删除 v6 迁移记录失败: %v", err)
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
			if settings["web.port"] != tt.want {
				t.Fatalf("迁移后 web.port = %q，期望 %q", settings["web.port"], tt.want)
			}
		})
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

// TestMigrateV5RebuildsTaskFilters 模拟旧版本数据库：task_filters 的 CHECK
// 只允许 include/exclude，schema_migrations 没有 v5。重新打开后应重建表、
// 原样保留旧行（含 ID 与 ord），并允许写入 exclude_dir。
func TestMigrateV5RebuildsTaskFilters(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "backupd.db")

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	task := newTestTask(t, "legacy-filters")
	if err := store.CreateTask(ctx, &task); err != nil {
		t.Fatalf("CreateTask 失败: %v", err)
	}
	wantFilters := slices.Clone(task.Filters)
	if len(wantFilters) == 0 {
		t.Fatal("测试前置失败：任务没有过滤器")
	}

	// 还原 v5 之前的表结构与数据：CHECK 只允许 include/exclude。
	if _, err := store.db.ExecContext(ctx, `DROP TABLE task_filters`); err != nil {
		t.Fatalf("删除 task_filters 失败: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TABLE task_filters (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
		kind    TEXT NOT NULL CHECK (kind IN ('include','exclude')),
		pattern TEXT NOT NULL,
		ord     INTEGER NOT NULL
	)`); err != nil {
		t.Fatalf("重建旧版 task_filters 失败: %v", err)
	}
	for _, f := range wantFilters {
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO task_filters (id, task_id, kind, pattern, ord) VALUES (?, ?, ?, ?, ?)`,
			f.ID, f.TaskID, f.Kind, f.Pattern, f.Ord,
		); err != nil {
			t.Fatalf("写入旧版过滤器 %d 失败: %v", f.ID, err)
		}
	}
	if _, err := store.db.ExecContext(ctx,
		`DELETE FROM schema_migrations WHERE version = 5`); err != nil {
		t.Fatalf("删除 v5 迁移记录失败: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("重新 Open 失败: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	got, err := reopened.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask 失败: %v", err)
	}
	if !slices.Equal(got.Filters, wantFilters) {
		t.Fatalf("迁移后过滤器 = %+v, 期望 %+v", got.Filters, wantFilters)
	}

	// 重建后的 CHECK 必须接受新 kind。
	got.Filters = append(got.Filters, Filter{Kind: FilterKindExcludeDir, Pattern: "^map$", Ord: 30})
	if err := reopened.UpdateTask(ctx, &got); err != nil {
		t.Fatalf("写入 exclude_dir 过滤器失败: %v", err)
	}
	updated, err := reopened.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("更新后 GetTask 失败: %v", err)
	}
	if len(updated.Filters) != len(wantFilters)+1 {
		t.Fatalf("更新后过滤器数 = %d, 期望 %d", len(updated.Filters), len(wantFilters)+1)
	}
	last := updated.Filters[len(updated.Filters)-1]
	if last.Kind != FilterKindExcludeDir || last.Pattern != "^map$" {
		t.Fatalf("新增过滤器 = %+v, 期望 exclude_dir ^map$", last)
	}

	var count int
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("查询迁移记录失败: %v", err)
	}
	if count != 6 {
		t.Fatalf("迁移记录数 = %d, 期望 6", count)
	}
}
