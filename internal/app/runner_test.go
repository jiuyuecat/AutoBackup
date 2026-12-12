package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/full"
	"autobackup/internal/config"
	"autobackup/internal/state"
)

// TestCountDListVolumesStrictTaskPrefix 验证只统计严格匹配当前任务前缀与
// 时间戳的 dlist，不会把 a_b 或 a_notes 的卷计入 a。
func TestCountDListVolumesStrictTaskPrefix(t *testing.T) {
	dir := t.TempDir()
	names := []string{
		"a_20260101_010101.dlist.zip",
		"a_20260101_010101_2.dlist.zip",
		"a_b_20260101_010101.dlist.zip",
		"a_notes.dlist.zip",
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("写入测试文件失败: %v", err)
		}
	}
	if got := countDListVolumes(dir, "a"); got != 2 {
		t.Fatalf("countDListVolumes(a) = %d, want 2", got)
	}
	if got := countDListVolumes(dir, "a_b"); got != 1 {
		t.Fatalf("countDListVolumes(a_b) = %d, want 1", got)
	}
	if got := countDListVolumes(dir, "a_20260101"); got != 0 {
		t.Fatalf("countDListVolumes(a_20260101) = %d, want 0", got)
	}
}

// TestPublishOutcomeToBus 验证备份结束摘要、警告和计数写入 Bus。
func TestPublishOutcomeToBus(t *testing.T) {
	bus := state.New(10)
	runner := &backupRunner{bus: bus}
	task := config.Task{ID: "task-a"}
	runner.publishOutcome(task, "done", "/backup/task-a.zip",
		[]string{"skip x", "skip x", " "}, nil)

	snap := bus.Snapshot()
	if snap.Message != "[task-a] 完成 — /backup/task-a.zip" {
		t.Fatalf("message = %q", snap.Message)
	}
	// warning_count 只统计真警告：流式警告 [task-a] skip x 一条；正常完成摘要
	// 作为 info 通知入列，不增加警告数。
	if snap.WarningCount != 1 || snap.ErrorCount != 0 {
		t.Fatalf("counts = %d/%d, want 0/1", snap.ErrorCount, snap.WarningCount)
	}
	if len(snap.Warnings) != 1 || snap.Warnings[0] != "[task-a] skip x" {
		t.Fatalf("warnings = %v", snap.Warnings)
	}
	if len(snap.Notices) != 2 || snap.Notices[1].Level != "info" {
		t.Fatalf("摘要应作为 info 通知入列: %+v", snap.Notices)
	}
	// 流式警告与结束摘要都按文本去重：相同输入重复调用不会再来一条。
	runner.publishOutcome(task, "done", "/backup/task-a.zip", []string{"skip x"}, nil)
	if snap = bus.Snapshot(); len(snap.Notices) != 2 || len(snap.Warnings) != 1 {
		t.Fatalf("相同警告与摘要重复调用不应追加: notices=%+v warnings=%v", snap.Notices, snap.Warnings)
	}

	runner.publishOutcome(task, "error", "", nil, os.ErrPermission)
	snap = bus.Snapshot()
	if snap.ErrorCount != 1 {
		t.Fatalf("error_count = %d, want 1", snap.ErrorCount)
	}
	if !strings.Contains(snap.Message, "失败") {
		t.Fatalf("message = %q", snap.Message)
	}
}

// TestRunTaskPublishesOutcome 验证全量备份实际执行结束后，RunTask 把结束
// 摘要与计数写入 Bus。
func TestRunTaskPublishesOutcome(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatalf("写入源文件失败: %v", err)
	}
	store, err := config.Open(filepath.Join(dataDir, "backupd.db"))
	if err != nil {
		t.Fatalf("打开应用数据库失败: %v", err)
	}
	defer func() { _ = store.Close() }()

	now := time.Now().UTC().Format(time.RFC3339)
	task := config.Task{
		ID:               "task-a",
		Name:             "task-a",
		Type:             config.TaskTypeFull,
		SourcePath:       source,
		TargetPath:       target,
		Schedule:         "23:59",
		ScheduleDays:     "all",
		CompressionLevel: 6,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := store.CreateTask(context.Background(), &task); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}

	bus := state.New(10)
	lockDir := filepath.Join(dataDir, "locks")
	engine := full.New(full.Options{Bus: bus, LockDir: lockDir})
	runner := newBackupRunner(store, engine, nil, filepath.Join(dataDir, "index"), lockDir, nil, bus)
	if err := runner.RunTask(context.Background(), task); err != nil {
		t.Fatalf("RunTask 失败: %v", err)
	}

	snap := bus.Snapshot()
	if !strings.Contains(snap.Message, "完成") {
		t.Fatalf("Bus message = %q", snap.Message)
	}
	if snap.ErrorCount != 0 {
		t.Fatalf("error_count = %d, want 0", snap.ErrorCount)
	}
	if len(snap.Active) != 0 {
		t.Fatalf("备份结束后 active 应为空: %+v", snap.Active)
	}
}

// TestBackupRunnerTaskLock 验证维护阶段任务锁被占用时返回 acquired=false。
func TestBackupRunnerTaskLock(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "locks")
	runner := &backupRunner{lockDir: lockDir}
	lock, acquired, err := runner.acquireTaskLock("task-a")
	if err != nil || !acquired {
		t.Fatalf("首次获取任务锁 = %v/%v", acquired, err)
	}
	if _, acquired, err := runner.acquireTaskLock("task-a"); err != nil || acquired {
		t.Fatalf("第二次获取任务锁 = %v/%v, 期望 false/nil", acquired, err)
	}
	runner.releaseTaskLock("task-a", lock)

	again, acquired, err := runner.acquireTaskLock("task-a")
	if err != nil || !acquired {
		t.Fatalf("释放后获取任务锁 = %v/%v", acquired, err)
	}
	runner.releaseTaskLock("task-a", again)
}
