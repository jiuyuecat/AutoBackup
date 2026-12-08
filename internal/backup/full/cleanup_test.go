package full

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"autobackup/internal/config"
)

func cleanupTask(target string, autoDelete bool, keepCount int) config.Task {
	return config.Task{
		ID:         "fulltest",
		Name:       "fulltest",
		Type:       config.TaskTypeFull,
		TargetPath: target,
		AutoDelete: autoDelete,
		KeepCount:  keepCount,
	}
}

func TestCleanup(t *testing.T) {
	tgt := t.TempDir()
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.Local) }

	backups := []string{
		"fulltest_20260101_000000.zip",
		"fulltest_20260102_000000.zip",
		"fulltest_20260103_000000.zip",
		"fulltest_20260104_000000.zip",
	}
	for i, name := range backups {
		writePlaceholderZip(t, filepath.Join(tgt, name), day(i+1))
	}

	staleTmp := []string{
		"fulltest_20260105_000000.zip.tmp",
		"fulltest_20260105_000000_2.zip.tmp",
	}
	for _, name := range staleTmp {
		writeTestFile(t, filepath.Join(tgt, name), "tmp")
	}

	// 不应被清理逻辑碰到的文件/目录。
	untouchedFiles := []string{
		"fulltest_notes.txt",
		"fulltest_backup.zip",
		"fulltest_20260101_00000.zip",  // 时间戳位数不对
		"fulltest_20260109_000000.ZIP", // 扩展名大小写不同
		"fulltest2_20260101_000000.zip",
		"other_20260101_000000.zip",
	}
	for _, name := range untouchedFiles {
		writeTestFile(t, filepath.Join(tgt, name), "keep")
	}
	matchingDir := filepath.Join(tgt, "fulltest_20260101_999999.zip")
	if err := os.Mkdir(matchingDir, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}

	if err := newTestEngine().Cleanup(context.Background(), cleanupTask(tgt, true, 2)); err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}

	for _, name := range staleTmp {
		if _, err := os.Stat(filepath.Join(tgt, name)); !os.IsNotExist(err) {
			t.Fatalf("残留临时文件未删除: %s (%v)", name, err)
		}
	}
	for _, name := range backups[:2] {
		if _, err := os.Stat(filepath.Join(tgt, name)); !os.IsNotExist(err) {
			t.Fatalf("旧备份未删除: %s (%v)", name, err)
		}
	}
	wantRemaining := []string{
		"fulltest_20260103_000000.zip",
		"fulltest_20260104_000000.zip",
	}
	wantRemaining = append(wantRemaining, untouchedFiles...)
	wantRemaining = append(wantRemaining, filepath.Base(matchingDir))

	got := dirNames(t, tgt)
	if len(got) != len(wantRemaining) {
		t.Fatalf("剩余条目 = %v, want %v", got, wantRemaining)
	}
	want := make(map[string]struct{}, len(wantRemaining))
	for _, name := range wantRemaining {
		want[name] = struct{}{}
	}
	for _, name := range got {
		if _, ok := want[name]; !ok {
			t.Fatalf("不应存在的条目: %s（全部: %v）", name, got)
		}
	}
}

func TestCleanupAutoDeleteDisabled(t *testing.T) {
	tgt := t.TempDir()
	for i := 1; i <= 4; i++ {
		name := fmt.Sprintf("fulltest_2026010%d_000000.zip", i)
		writePlaceholderZip(t, filepath.Join(tgt, name), time.Date(2026, 1, i, 0, 0, 0, 0, time.Local))
	}
	writeTestFile(t, filepath.Join(tgt, "fulltest_20260105_000000.zip.tmp"), "tmp")

	if err := newTestEngine().Cleanup(context.Background(), cleanupTask(tgt, false, 2)); err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	if names := dirNames(t, tgt); len(names) != 4 {
		t.Fatalf("auto_delete=false 时正式 zip 应全部保留: %v", names)
	}
}

func TestCleanupKeepCountZero(t *testing.T) {
	tgt := t.TempDir()
	writePlaceholderZip(t, filepath.Join(tgt, "fulltest_20260101_000000.zip"), time.Now())
	writePlaceholderZip(t, filepath.Join(tgt, "fulltest_20260102_000000.zip"), time.Now())
	writeTestFile(t, filepath.Join(tgt, "fulltest_20260103_000000.zip.tmp"), "tmp")

	if err := newTestEngine().Cleanup(context.Background(), cleanupTask(tgt, true, 0)); err != nil {
		t.Fatalf("Cleanup 失败: %v", err)
	}
	if names := dirNames(t, tgt); len(names) != 2 {
		t.Fatalf("keep_count=0 时正式 zip 应全部保留: %v", names)
	}
}

func TestCleanupMissingOrInvalidTarget(t *testing.T) {
	if err := newTestEngine().Cleanup(context.Background(), cleanupTask(filepath.Join(t.TempDir(), "missing"), true, 2)); err != nil {
		t.Fatalf("目标目录不存在时应视为无操作: %v", err)
	}

	file := filepath.Join(t.TempDir(), "target-file")
	writeTestFile(t, file, "x")
	if err := newTestEngine().Cleanup(context.Background(), cleanupTask(file, true, 2)); err == nil {
		t.Fatal("目标是文件时应返回错误")
	}
}

func TestCleanupCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := newTestEngine().Cleanup(ctx, cleanupTask(t.TempDir(), true, 2))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Cleanup 错误 = %v, want context.Canceled", err)
	}
}

func TestRunAutoDeleteAfterBackup(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	writeTestFile(t, filepath.Join(src, "data.txt"), "data")

	base := time.Now()
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("fulltest_2026010%d_000000.zip", i)
		writePlaceholderZip(t, filepath.Join(tgt, name), base.Add(-time.Duration(4-i)*time.Hour))
	}

	task := testTask(src, tgt)
	task.AutoDelete = true
	task.KeepCount = 2

	result, err := newTestEngine().Run(context.Background(), task)
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("不应有 warning: %v", result.Warnings)
	}

	want := []string{
		"fulltest_20260103_000000.zip",
		"fulltest_20261208_030000.zip",
	}
	got := dirNames(t, tgt)
	if len(got) != len(want) {
		t.Fatalf("运行后目标目录 = %v, want %v", got, want)
	}
	wantSet := map[string]struct{}{want[0]: {}, want[1]: {}}
	for _, name := range got {
		if _, ok := wantSet[name]; !ok {
			t.Fatalf("不应保留的备份: %s（全部: %v）", name, got)
		}
	}
}
