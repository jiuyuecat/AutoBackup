package full

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"autobackup/internal/state"
)

// TestRestoreCallbacksRealtimeAndFinal 验证 OnProgress/OnWarning 在全量恢复中
// 按条目实时回调：警告逐条与报告一致，进度计数单调不减且终态与报告相等。
func TestRestoreCallbacksRealtimeAndFinal(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "cb.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: "a.txt", data: []byte("alpha"), mode: 0o644},
		{name: "../escape.txt", data: []byte("bad"), mode: 0o644}, // 非法路径：跳过 + 告警
		{name: "b.txt", data: []byte("beta"), mode: 0o644},
	})

	var progress []struct{ restored, skipped, bytes int64 }
	var warnings []string
	report, err := Restore(context.Background(), RestoreOptions{
		ZipPath:   zipPath,
		TargetDir: filepath.Join(t.TempDir(), "target"),
		OnProgress: func(restored, skipped, bytes int64) {
			progress = append(progress, struct{ restored, skipped, bytes int64 }{restored, skipped, bytes})
		},
		OnWarning: func(msg string) {
			warnings = append(warnings, msg)
		},
	})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Files != 2 || report.Skipped != 1 {
		t.Fatalf("报告不符: Files=%d Skipped=%d", report.Files, report.Skipped)
	}
	if len(progress) == 0 {
		t.Fatal("OnProgress 从未被调用")
	}
	// 计数单调不减。
	for i := 1; i < len(progress); i++ {
		if progress[i].restored < progress[i-1].restored ||
			progress[i].skipped < progress[i-1].skipped ||
			progress[i].bytes < progress[i-1].bytes {
			t.Fatalf("进度回调非单调: %+v -> %+v", progress[i-1], progress[i])
		}
	}
	last := progress[len(progress)-1]
	if last.restored != report.Files || last.skipped != report.Skipped || last.bytes != report.Bytes {
		t.Fatalf("终态进度与报告不一致: %+v vs Files=%d Skipped=%d Bytes=%d",
			last, report.Files, report.Skipped, report.Bytes)
	}
	// 警告逐条一致（含顺序）。
	if !reflect.DeepEqual(warnings, report.Warnings) {
		t.Fatalf("OnWarning 列表与报告不一致: %v vs %v", warnings, report.Warnings)
	}
}

// TestRestoreProgressReportsStartedAt 验证全量恢复的 Active.StartedAt 非空且
// 为 UTC RFC3339 格式，供前端计算 ETA。
func TestRestoreProgressReportsStartedAt(t *testing.T) {
	bus := state.New(10)
	started := time.Now()
	run := &restoreRun{bus: bus, taskID: "t", started: started}
	run.progress("")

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
