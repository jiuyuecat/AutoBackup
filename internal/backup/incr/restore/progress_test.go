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
