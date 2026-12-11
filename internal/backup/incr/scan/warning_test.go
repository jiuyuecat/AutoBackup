package scan

import (
	"testing"

	"autobackup/internal/state"
)

// TestWarnPushesToBus 验证扫描阶段警告立即推送到 Bus，并简化为中文短因。
func TestWarnPushesToBus(t *testing.T) {
	bus := state.New(10)
	s := &scanner{bus: bus, taskID: "plot", warnings: []string{}}

	s.warn("跳过文件 %s: %v", "session.lock", "open session.lock: Access is denied")

	snap := bus.Snapshot()
	if len(snap.Warnings) != 1 || snap.WarningCount != 1 {
		t.Fatalf("Bus warnings = %v, count = %d", snap.Warnings, snap.WarningCount)
	}
	if snap.Warnings[0] != "[plot] 跳过 session.lock：没有读取权限" {
		t.Fatalf("推送文案 = %q", snap.Warnings[0])
	}
	if len(s.warnings) != 1 || s.warnings[0] != "跳过文件 session.lock: open session.lock: Access is denied" {
		t.Fatalf("原始 warning 应保留: %v", s.warnings)
	}
}
