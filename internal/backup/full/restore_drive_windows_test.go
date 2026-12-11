//go:build windows

package full

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRestoreRejectsDriveLetterWindows 验证 Windows 上 C:foo 仍按盘符拒绝。
func TestRestoreRejectsDriveLetterWindows(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "drive.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: "C:foo", data: []byte("x"), mode: 0o644},
	})

	target := t.TempDir()
	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Files != 0 || report.Skipped != 1 {
		t.Fatalf("报告 = %+v，期望跳过盘符条目", report)
	}
	if !restoreHasWarning(report.Warnings, "盘符") {
		t.Fatalf("告警未包含盘符: %v", report.Warnings)
	}
	if _, err := os.Lstat(filepath.Join(target, "C:foo")); !os.IsNotExist(err) {
		t.Fatalf("不应创建盘符路径，stat = %v", err)
	}
}
