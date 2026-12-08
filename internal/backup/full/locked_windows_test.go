//go:build windows

package full

import (
	"context"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// TestRunSkipsExclusivelyOpenedFile 用 Windows 独占打开模拟被占用文件：
// 扫描能读到元数据，压缩阶段 os.Open 失败，应跳过并记 warning，其余文件照常备份。
func TestRunSkipsExclusivelyOpenedFile(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()

	writeTestFile(t, filepath.Join(src, "ok.txt"), "ok content")
	lockedPath := filepath.Join(src, "locked.txt")
	writeTestFile(t, lockedPath, "locked content")

	name, err := windows.UTF16PtrFromString(lockedPath)
	if err != nil {
		t.Fatalf("转换路径失败: %v", err)
	}
	handle, err := windows.CreateFile(
		name,
		windows.GENERIC_READ,
		0, // 不共享：其他句柄无法打开该文件
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		t.Fatalf("独占打开测试文件失败: %v", err)
	}
	defer windows.CloseHandle(handle) //nolint:errcheck

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if !hasWarning(result.Warnings, "跳过文件 locked.txt") {
		t.Fatalf("Warnings 未包含被占用文件: %v", result.Warnings)
	}

	entries := readZip(t, result.OutputPath)
	assertEntryNames(t, entries, []string{"ok.txt"})
	if string(entries["ok.txt"].data) != "ok content" {
		t.Fatalf("ok.txt 内容 = %q", string(entries["ok.txt"].data))
	}
	if result.Files != 1 {
		t.Fatalf("Files = %d, want 1", result.Files)
	}
}
