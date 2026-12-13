package config

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "data", "backupd.db"))
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close 失败: %v", err)
		}
	})
	return s
}

func TestOpenCreatesSchemaAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "data", "backupd.db")

	s1, err := Open(path)
	if err != nil {
		t.Fatalf("首次 Open 失败: %v", err)
	}

	for _, table := range []string{
		"schema_migrations", "settings", "tasks", "task_filters", "task_state", "run_history",
	} {
		var n int
		if err := s1.db.QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table,
		).Scan(&n); err != nil {
			t.Fatalf("查询表 %q 失败: %v", table, err)
		}
		if n != 1 {
			t.Fatalf("表 %q 不存在", table)
		}
	}

	var count int
	if err := s1.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("查询迁移记录失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("迁移记录数 = %d, 期望 1", count)
	}
	var appliedAt string
	if err := s1.db.QueryRow(
		`SELECT applied_at FROM schema_migrations WHERE version = 1`,
	).Scan(&appliedAt); err != nil {
		t.Fatalf("查询迁移时间失败: %v", err)
	}
	if appliedAt == "" {
		t.Fatal("迁移 applied_at 为空")
	}

	var journalMode string
	if err := s1.db.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("查询 journal_mode 失败: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal_mode = %q, 期望 wal", journalMode)
	}
	var foreignKeys, busyTimeout int
	if err := s1.db.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatalf("查询 foreign_keys 失败: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, 期望 1", foreignKeys)
	}
	if err := s1.db.QueryRow(`PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatalf("查询 busy_timeout 失败: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d, 期望 5000", busyTimeout)
	}

	if err := s1.Close(); err != nil {
		t.Fatalf("首次 Close 失败: %v", err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("再次 Open 失败: %v", err)
	}
	defer func() {
		if err := s2.Close(); err != nil {
			t.Errorf("第二次 Close 失败: %v", err)
		}
	}()
	if err := s2.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("再次查询迁移记录失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("再次 Open 后迁移记录数 = %d, 期望 1", count)
	}
}

func TestSettingsDefaultsAndOverrides(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	wantDefaults := map[string]string{
		"web.host":          "::",
		"web.port":          "8234",
		"log.level":         "info",
		"incr.seal_async":   "true",
		"update.prerelease": "false",
	}
	got, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings 失败: %v", err)
	}
	if !reflect.DeepEqual(got, wantDefaults) {
		t.Fatalf("默认设置 = %#v, 期望 %#v", got, wantDefaults)
	}

	if err := s.SetSetting(ctx, "web.port", "9000"); err != nil {
		t.Fatalf("SetSetting(web.port) 失败: %v", err)
	}
	if err := s.SetSetting(ctx, "web.port", "9001"); err != nil {
		t.Fatalf("再次 SetSetting(web.port) 失败: %v", err)
	}
	if err := s.SetSetting(ctx, "custom.key", "custom-value"); err != nil {
		t.Fatalf("SetSetting(custom.key) 失败: %v", err)
	}
	got, err = s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("覆盖后 GetSettings 失败: %v", err)
	}
	if got["web.port"] != "9001" {
		t.Fatalf("web.port = %q, 期望 9001", got["web.port"])
	}
	if got["custom.key"] != "custom-value" {
		t.Fatalf("custom.key = %q, 期望 custom-value", got["custom.key"])
	}

	// web.open_browser 不再被特殊过滤：写入后按普通键原样返回。
	if err := s.SetSetting(ctx, "web.open_browser", "true"); err != nil {
		t.Fatalf("写入遗留键失败: %v", err)
	}
	got, err = s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings 失败: %v", err)
	}
	if got["web.open_browser"] != "true" {
		t.Fatalf("web.open_browser = %q，期望 true（不再特殊过滤）: %#v", got["web.open_browser"], got)
	}
}

func TestSettingsPersistAndRestoreMissingDefaults(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "backupd.db")

	s1, err := Open(path)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	if err := s1.SetSetting(ctx, "web.port", "9999"); err != nil {
		t.Fatalf("SetSetting 失败: %v", err)
	}
	if _, err := s1.db.ExecContext(ctx, `DELETE FROM settings WHERE key = 'log.level'`); err != nil {
		t.Fatalf("删除默认设置失败: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("再次 Open 失败: %v", err)
	}
	defer func() {
		if err := s2.Close(); err != nil {
			t.Errorf("Close 失败: %v", err)
		}
	}()
	got, err := s2.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings 失败: %v", err)
	}
	if got["web.port"] != "9999" {
		t.Fatalf("web.port = %q, 期望 9999（已有值不能被默认值覆盖）", got["web.port"])
	}
	if got["log.level"] != "info" {
		t.Fatalf("log.level = %q, 期望缺失默认值被补齐为 info", got["log.level"])
	}
}

// TestValidateTaskFilterKinds 覆盖三类过滤器 kind：include/exclude/exclude_dir
// 通过校验，其他值仍被拒绝。
func TestValidateTaskFilterKinds(t *testing.T) {
	base := newTestTask(t, "filter-kinds")

	for _, kind := range []string{FilterKindInclude, FilterKindExclude, FilterKindExcludeDir} {
		task := base
		task.Filters = []Filter{{Kind: kind, Pattern: "^map$", Ord: 1}}
		if err := ValidateTask(task); err != nil {
			t.Fatalf("过滤器类型 %q 应通过校验: %v", kind, err)
		}
	}

	for _, kind := range []string{"", "skip", "included"} {
		task := base
		task.Filters = []Filter{{Kind: kind, Pattern: "^map$", Ord: 1}}
		if err := ValidateTask(task); err == nil {
			t.Fatalf("过滤器类型 %q 应被拒绝", kind)
		}
	}
}
