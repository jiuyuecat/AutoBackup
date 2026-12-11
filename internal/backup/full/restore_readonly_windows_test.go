//go:build windows

package full

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRestoreOverwritesReadOnlyFileTwice 验证第一次恢复设置的只读文件可以
// 在第二次 overwrite 恢复时被成功替换。
func TestRestoreOverwritesReadOnlyFileTwice(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "fulltest_20261208_030000.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: "readonly.txt", data: []byte("content"), mode: 0o444},
	})
	target := t.TempDir()

	first, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("第一次恢复失败: %v", err)
	}
	if first.Files != 1 || len(first.Warnings) != 0 {
		t.Fatalf("第一次报告 = %+v", first)
	}
	dest := filepath.Join(target, "readonly.txt")
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("第一次恢复后文件不存在: %v", err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("第一次恢复后应为只读: mode=%v", info.Mode())
	}

	second, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("第二次恢复失败: %v", err)
	}
	if second.Files != 1 || second.Skipped != 0 || len(second.Warnings) != 0 {
		t.Fatalf("第二次报告 = %+v，期望覆盖成功且无警告", second)
	}
	if got := string(restoreReadBytes(t, dest)); got != "content" {
		t.Fatalf("第二次恢复内容 = %q", got)
	}
}
