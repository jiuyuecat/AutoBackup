package config

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// TestMigrateV2UpdatesLegacyDefaults 模拟旧版本数据库：只有 host 与 port
// 同时仍是旧默认值 127.0.0.1:8765 时才迁移为 0.0.0.0:8234；任一项被用户
// 显式改过都保持原值。
func TestMigrateV2UpdatesLegacyDefaults(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		port     string
		wantHost string
		wantPort string
	}{
		{name: "成对旧默认值", host: "127.0.0.1", port: "8765", wantHost: "0.0.0.0", wantPort: "8234"},
		{name: "仅 host 为旧默认值", host: "127.0.0.1", port: "9000", wantHost: "127.0.0.1", wantPort: "9000"},
		{name: "仅 port 为旧默认值", host: "192.0.2.10", port: "8765", wantHost: "192.0.2.10", wantPort: "8765"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "backupd.db")

			store, err := Open(path)
			if err != nil {
				t.Fatalf("Open 失败: %v", err)
			}
			if err := store.SetSettings(ctx, map[string]string{
				"web.host": tt.host,
				"web.port": tt.port,
			}); err != nil {
				t.Fatalf("写入旧设置失败: %v", err)
			}
			if _, err := store.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version IN (2, 6)`); err != nil {
				t.Fatalf("删除 v2/v6 迁移记录失败: %v", err)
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
			if settings["web.host"] != tt.wantHost || settings["web.port"] != tt.wantPort {
				t.Fatalf("迁移结果 = host %q port %q，期望 %q:%q",
					settings["web.host"], settings["web.port"], tt.wantHost, tt.wantPort)
			}
		})
	}
}

// TestMigrateV6UpdatesPort 模拟上一版默认监听 0.0.0.0:8200 的数据库：
// v6 应迁移为 8234；host 或 port 被用户显式改过时保持原值。
func TestMigrateV6UpdatesPort(t *testing.T) {
	tests := []struct {
		name string
		host string
		port string
		want string
	}{
		{name: "旧默认监听", host: "0.0.0.0", port: "8200", want: "8234"},
		{name: "自定义端口", host: "0.0.0.0", port: "9000", want: "9000"},
		{name: "自定义 host", host: "127.0.0.1", port: "8200", want: "8200"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "backupd.db")

			store, err := Open(path)
			if err != nil {
				t.Fatalf("Open 失败: %v", err)
			}
			if err := store.SetSettings(ctx, map[string]string{
				"web.host": tt.host,
				"web.port": tt.port,
			}); err != nil {
				t.Fatalf("写入设置失败: %v", err)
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
