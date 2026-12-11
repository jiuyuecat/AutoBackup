package config

import (
	"context"
	"path/filepath"
	"testing"
)

// TestSchemaV1ContainsFinalSchema 新库只执行一次 v1：tasks 已带 sort_order，
// task_filters 的 CHECK 已允许 exclude_dir，schema_migrations 只有一条记录。
func TestSchemaV1ContainsFinalSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "backupd.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var count, version int
	if err := store.db.QueryRow(`SELECT COUNT(*), MAX(version) FROM schema_migrations`).
		Scan(&count, &version); err != nil {
		t.Fatalf("查询迁移记录失败: %v", err)
	}
	if count != 1 || version != 1 {
		t.Fatalf("迁移记录 = %d/%d，期望 1/1", count, version)
	}

	rows, err := store.db.QueryContext(ctx, `PRAGMA table_info(tasks)`)
	if err != nil {
		t.Fatalf("查询 tasks 表结构失败: %v", err)
	}
	hasSortOrder := false
	for rows.Next() {
		var (
			cid                 int
			name, columnType    string
			notNull, primaryKey int
			defaultValue        any
		)
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			_ = rows.Close()
			t.Fatalf("读取 tasks 表结构失败: %v", err)
		}
		if name == "sort_order" {
			hasSortOrder = true
			if columnType != "INTEGER" || notNull == 0 {
				t.Errorf("sort_order 列 = %s/notnull=%d，期望 INTEGER NOT NULL", columnType, notNull)
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("读取 tasks 表结构失败: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("关闭 tasks 表结构查询失败: %v", err)
	}
	if !hasSortOrder {
		t.Fatal("tasks 表缺少 sort_order 列")
	}

	// v1 的 CHECK 必须直接接受 exclude_dir，无需任何后续表重建。
	task := newTestTask(t, "final-schema")
	if err := store.CreateTask(ctx, &task); err != nil {
		t.Fatalf("CreateTask 失败: %v", err)
	}
	got, err := store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask 失败: %v", err)
	}
	got.Filters = append(got.Filters, Filter{Kind: FilterKindExcludeDir, Pattern: "^map$", Ord: 30})
	if err := store.UpdateTask(ctx, &got); err != nil {
		t.Fatalf("写入 exclude_dir 过滤器失败: %v", err)
	}
	updated, err := store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("更新后 GetTask 失败: %v", err)
	}
	if len(updated.Filters) != len(task.Filters)+1 {
		t.Fatalf("过滤器数 = %d，期望 %d", len(updated.Filters), len(task.Filters)+1)
	}
	last := updated.Filters[len(updated.Filters)-1]
	if last.Kind != FilterKindExcludeDir || last.Pattern != "^map$" {
		t.Fatalf("新增过滤器 = %+v，期望 exclude_dir ^map$", last)
	}
}
