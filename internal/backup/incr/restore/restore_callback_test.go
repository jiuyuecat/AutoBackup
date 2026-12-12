package restore

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"autobackup/internal/state"
)

// TestRestoreCallbacksRealtimeAndFinal 验证增量恢复 OnProgress/OnWarning 实时回调：
// 逐条警告与报告一致，进度计数单调不减且终态等于报告。
func TestRestoreCallbacksRealtimeAndFinal(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture

	var progress []struct{ restored, skipped, bytes int64 }
	var warnings []string
	engine := New(Options{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.restoreDir,
		OnProgress: func(restored, skipped, bytes int64) {
			progress = append(progress, struct{ restored, skipped, bytes int64 }{restored, skipped, bytes})
		},
		OnWarning: func(msg string) {
			warnings = append(warnings, msg)
		},
	})
	report, err := engine.Restore(context.Background(), Request{VersionID: f.filesetID}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Restored != 4 || report.Skipped != 0 {
		t.Fatalf("报告不符: Restored=%d Skipped=%d", report.Restored, report.Skipped)
	}
	if len(progress) == 0 {
		t.Fatal("OnProgress 从未被调用")
	}
	for i := 1; i < len(progress); i++ {
		if progress[i].restored < progress[i-1].restored ||
			progress[i].skipped < progress[i-1].skipped ||
			progress[i].bytes < progress[i-1].bytes {
			t.Fatalf("进度回调非单调: %+v -> %+v", progress[i-1], progress[i])
		}
	}
	last := progress[len(progress)-1]
	if last.restored != report.Restored || last.skipped != report.Skipped || last.bytes != report.Bytes {
		t.Fatalf("终态进度与报告不一致: %+v vs Restored=%d Skipped=%d Bytes=%d",
			last, report.Restored, report.Skipped, report.Bytes)
	}
	if !reflect.DeepEqual(warnings, report.Warnings) {
		t.Fatalf("OnWarning 列表与报告不一致: %v vs %v", warnings, report.Warnings)
	}
}

// TestRestoreSkipQuietIncrementsSkipped 验证静默跳过（用户选择的 skip 冲突策略）
// 也递增 Skipped 并回调进度，但不产生警告。
func TestRestoreSkipQuietIncrementsSkipped(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture
	dir := filepath.Join(f.baseDir, "callback-skip-quiet")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), []byte("old content"), 0o644); err != nil {
		t.Fatalf("写入旧文件失败: %v", err)
	}

	var skipValues []int64
	engine := New(Options{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: dir,
		Conflict:  ConflictSkip,
		OnProgress: func(restored, skipped, bytes int64) {
			skipValues = append(skipValues, skipped)
		},
	})
	report, err := engine.Restore(context.Background(), Request{Paths: []string{"small.txt"}}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Restored != 0 || report.Skipped != 1 {
		t.Fatalf("报告不符: Restored=%d Skipped=%d", report.Restored, report.Skipped)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("skip 策略不应产生警告: %v", report.Warnings)
	}
	if len(skipValues) == 0 || skipValues[len(skipValues)-1] != 1 {
		t.Fatalf("skip 静默跳过未回调 Skipped=1: %v", skipValues)
	}
}

// TestRestoreProgressReportsStartedAt 验证增量恢复的 Active.StartedAt 非空且为
// UTC RFC3339 格式，供前端计算 ETA。
func TestRestoreProgressReportsStartedAt(t *testing.T) {
	bus := state.New(10)
	started := time.Now()
	r := &restoreRun{bus: bus, taskID: "t", started: started}
	r.updateActive("", true)

	active, ok := bus.ActiveByTask("t")
	if !ok {
		t.Fatal("未上报 active")
	}
	parsed, err := time.Parse(time.RFC3339, active.StartedAt)
	if err != nil {
		t.Fatalf("StartedAt 不是 RFC3339: %q: %v", active.StartedAt, err)
	}
	if parsed.Location() != time.UTC {
		t.Fatalf("StartedAt 非 UTC: %q", active.StartedAt)
	}
	if got := started.UTC().Format(time.RFC3339); active.StartedAt != got {
		t.Fatalf("StartedAt = %q，期望 %q", active.StartedAt, got)
	}
}
