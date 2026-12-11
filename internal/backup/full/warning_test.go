package full

import (
	"strings"
	"testing"

	"autobackup/internal/state"
)

// TestRealtimeWarning 验证 runState.addWarning 产生的通知立即推送到 Bus，
// 并简化为中文短因；原始 warning 仍保留在 Result.Warnings（含绝对路径/英文）。
func TestRealtimeWarning(t *testing.T) {
	bus := state.New(10)
	engine := &Engine{bus: bus}
	rs := &runState{engine: engine, taskID: "plot", warned: map[string]struct{}{}}

	rs.addWarning(`跳过文件 C:\mc\session.lock: open session.lock: The process cannot access the file because another process has locked a portion of the file`)

	snap := bus.Snapshot()
	if len(snap.Warnings) != 1 || snap.WarningCount != 1 {
		t.Fatalf("Bus warnings = %v, count = %d", snap.Warnings, snap.WarningCount)
	}
	if snap.Warnings[0] != "[plot] 跳过 session.lock：文件被其他程序占用" {
		t.Fatalf("推送文案 = %q", snap.Warnings[0])
	}
	if len(rs.warnings) != 1 || !strings.Contains(rs.warnings[0], `C:\mc\session.lock`) {
		t.Fatalf("原始 warning 应保留完整路径与英文错误: %v", rs.warnings)
	}

	// 业务警告（非 IO 错误）保持原文并补任务前缀。
	rs.addWarning("跳过文件 x: 文件名不是合法的 UTF-8")
	snap = bus.Snapshot()
	if snap.Warnings[1] != "[plot] 跳过文件 x: 文件名不是合法的 UTF-8" {
		t.Fatalf("业务警告文案 = %q", snap.Warnings[1])
	}
}
