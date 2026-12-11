package full

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"autobackup/internal/fsutil"
)

// TestRunSkipsWhenTaskLockHeld 验证全量备份在任务锁被占用时跳过并告警，
// 不会写输出文件。
func TestRunSkipsWhenTaskLockHeld(t *testing.T) {
	source := t.TempDir()
	target := t.TempDir()
	lockDir := filepath.Join(t.TempDir(), "locks")
	writeTestFile(t, filepath.Join(source, "a.txt"), "a")

	task := testTask(source, target)
	held, err := fsutil.NewLock(filepath.Join(lockDir, task.ID+".lock"))
	if err != nil {
		t.Fatalf("创建测试锁失败: %v", err)
	}
	if err := held.Lock(); err != nil {
		t.Fatalf("持有测试锁失败: %v", err)
	}
	defer func() { _ = held.Close() }()

	engine := New(Options{Now: func() time.Time { return testTime }, LockDir: lockDir})
	result, err := engine.Run(context.Background(), task)
	if err != nil {
		t.Fatalf("锁被占用时 Run 应跳过而非报错: %v", err)
	}
	if result.OutputPath != "" {
		t.Fatalf("跳过时不应分配输出路径: %q", result.OutputPath)
	}
	if !hasWarning(result.Warnings, "任务锁") {
		t.Fatalf("应返回任务锁告警: %v", result.Warnings)
	}
	if files := dirNames(t, target); len(files) != 0 {
		t.Fatalf("跳过时不应产生备份文件: %v", files)
	}
}

// TestRunReleasesTaskLock 验证 Run 结束后任务锁可被再次获取。
func TestRunReleasesTaskLock(t *testing.T) {
	source := t.TempDir()
	target := t.TempDir()
	lockDir := filepath.Join(t.TempDir(), "locks")
	writeTestFile(t, filepath.Join(source, "a.txt"), "a")

	task := testTask(source, target)
	engine := New(Options{Now: func() time.Time { return testTime }, LockDir: lockDir})
	if _, err := engine.Run(context.Background(), task); err != nil {
		t.Fatalf("Run 失败: %v", err)
	}

	lock, err := fsutil.NewLock(filepath.Join(lockDir, task.ID+".lock"))
	if err != nil {
		t.Fatalf("重新打开任务锁失败: %v", err)
	}
	defer func() { _ = lock.Close() }()
	if err := lock.Lock(); err != nil {
		if errors.Is(err, fsutil.ErrLocked) {
			t.Fatal("Run 结束后任务锁仍被占用")
		}
		t.Fatalf("获取任务锁失败: %v", err)
	}
}

// TestCleanupSkipsWhenTaskLockHeld 验证启动清理在锁被占用时跳过，不删除
// 其他实例可能正在使用的临时文件或旧备份。
func TestCleanupSkipsWhenTaskLockHeld(t *testing.T) {
	target := t.TempDir()
	lockDir := filepath.Join(t.TempDir(), "locks")
	task := testTask(t.TempDir(), target)
	tmpPath := filepath.Join(target, task.ID+"_20261208_030000.zip.tmp")
	oldPath := filepath.Join(target, task.ID+"_20261207_030000.zip")
	writeTestFile(t, tmpPath, "tmp")
	writeTestFile(t, oldPath, "old")

	held, err := fsutil.NewLock(filepath.Join(lockDir, task.ID+".lock"))
	if err != nil {
		t.Fatalf("创建测试锁失败: %v", err)
	}
	if err := held.Lock(); err != nil {
		t.Fatalf("持有测试锁失败: %v", err)
	}
	defer func() { _ = held.Close() }()

	engine := New(Options{LockDir: lockDir})
	if err := engine.Cleanup(context.Background(), task); err != nil {
		t.Fatalf("锁被占用时 Cleanup 应跳过而非报错: %v", err)
	}
	if _, err := os.Stat(tmpPath); err != nil {
		t.Fatalf("跳过清理时不应删除临时文件: %v", err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("跳过清理时不应删除旧备份: %v", err)
	}
}
