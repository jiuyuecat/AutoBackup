//go:build !windows

package full

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRestoreBackslashNameUnixKeepsFileName 验证 Linux 备份中合法的 `a\b`
// 文件名恢复后仍是单个文件，不会被当成目录分隔符。
func TestRestoreBackslashNameUnixKeepsFileName(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "fulltest_20261208_030000.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: `a\b`, data: []byte("backslash"), mode: 0o644},
	})

	target := t.TempDir()
	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Files != 1 || report.Skipped != 0 {
		t.Fatalf("报告 = %+v, 期望 1 个文件无跳过", report)
	}
	if got := string(restoreReadBytes(t, filepath.Join(target, `a\b`))); got != "backslash" {
		t.Fatalf("文件内容 = %q", got)
	}
	if _, err := os.Stat(filepath.Join(target, "a")); !os.IsNotExist(err) {
		t.Fatalf("反斜杠不应被当作目录分隔符，a 目录状态 err=%v", err)
	}
}
