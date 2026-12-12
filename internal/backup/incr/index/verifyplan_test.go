package index

import (
	"context"
	"errors"
	"testing"
)

func TestVerifyPlanRoundTrip(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir() + "/index.db")
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.GetVerifyPlan(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("空库读取计划应返回 ErrNotFound: %v", err)
	}
	plan := VerifyPlan{Signature: "sig-1", CreatedAt: "2026-12-12T00:00:00Z", Payload: `{"version":1}`}
	if err := db.SaveVerifyPlan(ctx, plan); err != nil {
		t.Fatalf("保存计划失败: %v", err)
	}
	got, err := db.GetVerifyPlan(ctx)
	if err != nil {
		t.Fatalf("读取计划失败: %v", err)
	}
	if got != plan {
		t.Fatalf("计划不匹配: %+v want %+v", got, plan)
	}
	// 覆盖写入只保留一行。
	plan2 := VerifyPlan{Signature: "sig-2", CreatedAt: "2026-12-12T01:00:00Z", Payload: `{"version":2}`}
	if err := db.SaveVerifyPlan(ctx, plan2); err != nil {
		t.Fatalf("覆盖计划失败: %v", err)
	}
	got, err = db.GetVerifyPlan(ctx)
	if err != nil || got != plan2 {
		t.Fatalf("覆盖后计划不匹配: %+v err=%v", got, err)
	}
	if err := db.DeleteVerifyPlan(ctx); err != nil {
		t.Fatalf("删除计划失败: %v", err)
	}
	if _, err := db.GetVerifyPlan(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后应返回 ErrNotFound: %v", err)
	}
}

// TestVerifyPlanTableOnOldV1DB 验证老 v1 库（无 repair_verify_plan 表）打开时
// 会幂等建表，而不是触发 schema 版本升级。
func TestVerifyPlanTableOnOldV1DB(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/old.db"
	db, err := Open(path)
	if err != nil {
		t.Fatalf("创建索引库失败: %v", err)
	}
	if _, err := db.db.ExecContext(ctx, `DROP TABLE repair_verify_plan`); err != nil {
		t.Fatalf("删除计划表失败: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	db, err = Open(path)
	if err != nil {
		t.Fatalf("重新打开老库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	var version int
	if err := db.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("读取迁移版本失败: %v", err)
	}
	if version != 1 {
		t.Fatalf("schema 版本不应升级: %d", version)
	}
	plan := VerifyPlan{Signature: "s", CreatedAt: "t", Payload: "p"}
	if err := db.SaveVerifyPlan(ctx, plan); err != nil {
		t.Fatalf("老库建表后写入计划失败: %v", err)
	}
}
