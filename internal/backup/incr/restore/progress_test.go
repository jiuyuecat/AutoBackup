package restore

import (
	"testing"

	"autobackup/internal/state"
)

// TestUpdateActiveBlockThrottle 验证逐块进度更新按字节/时间节流，且文件
// 边界强制更新当前文件。
func TestUpdateActiveBlockThrottle(t *testing.T) {
	bus := state.New(10)
	r := &restoreRun{bus: bus, taskID: "t", bytesTotal: 10 << 20}

	r.updateActive("a", true)
	active, ok := bus.ActiveByTask("t")
	if !ok || active.BytesDone != 0 {
		t.Fatalf("首次上报应为 0 字节，active=%+v ok=%v", active, ok)
	}

	r.curBytes = 1024
	r.updateActive("a", false)
	active, _ = bus.ActiveByTask("t")
	if active.BytesDone != 0 {
		t.Fatalf("小块更新应被节流，BytesDone=%d", active.BytesDone)
	}

	r.curBytes = 2 << 20
	r.updateActive("a", false)
	active, _ = bus.ActiveByTask("t")
	if active.BytesDone != 2<<20 {
		t.Fatalf("字节增量超过阈值应上报，BytesDone=%d", active.BytesDone)
	}

	r.curBytes = 0
	r.bytesDone = 2 << 20
	r.updateActive("b", true)
	active, _ = bus.ActiveByTask("t")
	if active.CurrentFile != "b" {
		t.Fatalf("强制上报应更新当前文件，CurrentFile=%q", active.CurrentFile)
	}
}

// TestUpdateActiveReportsKindAndJobID 验证恢复引擎把作业类型与作业 ID 写入
// state.Active；Kind 留空时按 restore 处理，供系统状态页区分备份/恢复。
func TestUpdateActiveReportsKindAndJobID(t *testing.T) {
	bus := state.New(10)
	r := &restoreRun{bus: bus, taskID: "t", kind: "restore", jobID: "job-9"}
	r.updateActive("", true)

	active, ok := bus.ActiveByTask("t")
	if !ok || active.Kind != "restore" || active.JobID != "job-9" {
		t.Fatalf("上报的 active 缺少 kind/job_id: %+v ok=%v", active, ok)
	}
}

// TestUpdateActiveDefaultsKindToRestore 验证直接使用引擎（未注入 Kind）时仍
// 标记为 restore，而不是被前端当作 backup。
func TestUpdateActiveDefaultsKindToRestore(t *testing.T) {
	bus := state.New(10)
	r := &restoreRun{bus: bus, taskID: "t"}
	r.updateActive("", true)

	active, _ := bus.ActiveByTask("t")
	if active.Kind != "restore" {
		t.Fatalf("空 Kind 应按 restore 上报，实际 %q", active.Kind)
	}
}
