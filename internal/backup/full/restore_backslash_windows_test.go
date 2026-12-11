//go:build windows

package full

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRestoreBackslashNameWindowsSplitsPath 验证 Windows 上外部 zip 的
// `a\b` 条目按分隔符规范化为目录 a 下的文件 b。
func TestRestoreBackslashNameWindowsSplitsPath(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "fulltest_20261208_030000.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: `dir\`, mode: os.ModeDir | 0o755},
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
	if got := string(restoreReadBytes(t, filepath.Join(target, "a", "b"))); got != "backslash" {
		t.Fatalf("文件内容 = %q", got)
	}
	info, err := os.Stat(filepath.Join(target, "dir"))
	if err != nil || !info.IsDir() {
		t.Fatalf("尾部反斜杠目录条目未创建为目录: info=%v err=%v", info, err)
	}
}
