//go:build !windows

package full

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRestoreDriveLikeNameLinux 验证 Linux 上 C:foo 是合法文件名，不应按
// Windows 盘符拒绝。
func TestRestoreDriveLikeNameLinux(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "drive.zip")
	names := []string{"C:foo", `C:\evil.txt`}
	items := make([]restoreZipItem, 0, len(names))
	for _, name := range names {
		items = append(items, restoreZipItem{name: name, data: []byte("x"), mode: 0o644})
	}
	restoreWriteZip(t, zipPath, items)

	target := t.TempDir()
	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Files != int64(len(names)) || report.Skipped != 0 {
		t.Fatalf("报告 = %+v，期望全部恢复", report)
	}
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(target, name)); err != nil {
			t.Fatalf("文件 %q 未恢复: %v", name, err)
		}
	}
}
