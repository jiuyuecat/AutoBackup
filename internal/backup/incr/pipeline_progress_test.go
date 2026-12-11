package incr

import (
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/state"
)

func TestSumFileBytesIgnoresNonFiles(t *testing.T) {
	entries := []core.Entry{
		{Meta: fsutil.Meta{Type: "file", Size: 5}},
		{Meta: fsutil.Meta{Type: "dir"}},
		{Meta: fsutil.Meta{Type: "symlink"}},
		{Meta: fsutil.Meta{Type: "file", Size: 7}},
	}
	if got := sumFileBytes(entries); got != 12 {
		t.Fatalf("sumFileBytes = %d，期望 12", got)
	}
}

func TestSetActiveUsesChangedBytesAndThrottles(t *testing.T) {
	bus := state.New(0)
	startedAt := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	r := &run{
		p:         &Pipeline{bus: bus},
		task:      config.Task{ID: "progress"},
		startedAt: startedAt,
		procTotal: 2,
		procBytes: 100,
	}

	r.setActive("a", true)
	active := pipelineActive(t, bus, "progress")
	if active.BytesTotal != 100 || active.FilesDone != 0 {
		t.Fatalf("初始进度 = %+v，期望 BytesTotal=100 FilesDone=0", active)
	}
	// started_at 必须是本次运行开始时刻（UTC RFC3339），与“下次运行”无关。
	if active.StartedAt != startedAt.Format(time.RFC3339) {
		t.Fatalf("started_at = %q，期望 %q", active.StartedAt, startedAt.Format(time.RFC3339))
	}

	// 100 条 < 128 且间隔不足 100ms：不应刷新。
	r.procDone = 100
	r.bytesDone = 50
	r.setActive("b", false)
	active = pipelineActive(t, bus, "progress")
	if active.FilesDone != 0 || active.BytesDone != 0 {
		t.Fatalf("节流未生效，进度 = %+v", active)
	}

	// 达到 128 条后刷新。
	r.procDone = 128
	r.bytesDone = 60
	r.setActive("c", false)
	active = pipelineActive(t, bus, "progress")
	if active.FilesDone != 128 || active.BytesDone != 60 {
		t.Fatalf("达到条目阈值后进度 = %+v，期望 FilesDone=128 BytesDone=60", active)
	}

	// force 终态即使未达到阈值也刷新。
	r.procDone = 129
	r.setActive("d", true)
	active = pipelineActive(t, bus, "progress")
	if active.FilesDone != 129 || active.CurrentFile != "d" {
		t.Fatalf("终态进度 = %+v，期望 FilesDone=129 CurrentFile=d", active)
	}
}

func pipelineActive(t *testing.T, bus *state.Bus, taskID string) state.Active {
	t.Helper()
	for _, active := range bus.Snapshot().Active {
		if active.TaskID == taskID {
			return active
		}
	}
	t.Fatalf("未找到任务 %s 的 active 进度", taskID)
	return state.Active{}
}
