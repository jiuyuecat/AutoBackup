//go:build linux

package restore

import (
	"os"
	"strings"
	"testing"
)

func restoreWarnings(warnings []string) string {
	return strings.Join(warnings, "\n")
}

// TestRestoreLinuxSourceZeroOwnerWarns Linux 源且文件本来就是 root:root 时，
// 非 root 恢复必须报告“属主未恢复”。
func TestRestoreLinuxSourceZeroOwnerWarns(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 运行时可以恢复属主，跳过非 root 告警测试")
	}

	f := restoreNewFixture(t)
	f.setSourceOS("linux")
	f.addFile("root-owned.txt", []byte("data"))
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(t.Context(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if !restoreWarningContains(report.Warnings, "属主未恢复") {
		t.Fatalf("Warnings = %s，期望包含属主未恢复", restoreWarnings(report.Warnings))
	}
}

// TestRestoreWindowsSourceZeroOwnerSilent Windows 源的 uid/gid 无意义，
// 0/0 不应产生属主告警；来源未知时保持原有行为。
func TestRestoreWindowsSourceZeroOwnerSilent(t *testing.T) {
	for _, sourceOS := range []string{"windows", ""} {
		f := restoreNewFixture(t)
		f.setSourceOS(sourceOS)
		f.addFile("zero.txt", []byte("data"))
		f.build()

		engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
		report, err := engine.Restore(t.Context(), Request{}, f.task)
		if err != nil {
			t.Fatalf("恢复失败: %v", err)
		}
		if restoreWarningContains(report.Warnings, "属主未恢复") {
			t.Fatalf("sourceOS=%q 不应告警，Warnings = %s", sourceOS, restoreWarnings(report.Warnings))
		}
	}
}
