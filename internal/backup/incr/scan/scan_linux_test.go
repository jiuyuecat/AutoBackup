//go:build linux

package scan

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// TestScanSkipsFIFO 验证 Unix 特殊文件（FIFO）被跳过并产生 warning。
func TestScanSkipsFIFO(t *testing.T) {
	root := t.TempDir()
	scanWriteFile(t, filepath.Join(root, "normal.txt"), "x")
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Fatalf("创建 FIFO 失败: %v", err)
	}

	entries, warnings, err := Scan(context.Background(), Options{SourcePath: root})
	if err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	if got := scanEntryPaths(entries); !slices.Equal(got, []string{"normal.txt"}) {
		t.Fatalf("条目 = %v, want [normal.txt]", got)
	}
	if !scanWarningContains(warnings, "跳过特殊文件 pipe") {
		t.Fatalf("warning = %v, want 包含 FIFO 跳过提示", warnings)
	}
}

// TestScanSkipsNonUTF8Name 验证非 UTF-8 文件名被跳过并产生 warning。
func TestScanSkipsNonUTF8Name(t *testing.T) {
	root := t.TempDir()
	badName := string([]byte{'b', 'a', 'd', 0xff})
	badPath := filepath.Join(root, badName)
	if err := os.WriteFile(badPath, []byte("x"), 0o644); err != nil {
		t.Fatalf("创建非 UTF-8 文件名失败: %v", err)
	}
	scanWriteFile(t, filepath.Join(root, "ok.txt"), "ok")

	entries, warnings, err := Scan(context.Background(), Options{SourcePath: root})
	if err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	if got := scanEntryPaths(entries); !slices.Equal(got, []string{"ok.txt"}) {
		t.Fatalf("条目 = %v, want [ok.txt]", got)
	}
	if !scanWarningContains(warnings, "不是合法的 UTF-8") {
		t.Fatalf("warning = %v, want 包含非 UTF-8 提示", warnings)
	}
}

// TestScanSkipsUnreadableDir 验证子目录不可读时跳过并 warning，不中断扫描。
// root 用户不受权限位限制，跳过本测试。
func TestScanSkipsUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 用户不受目录权限限制")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	scanWriteFile(t, filepath.Join(locked, "inside.txt"), "x")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatalf("修改目录权限失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	entries, warnings, err := Scan(context.Background(), Options{SourcePath: root})
	if err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	// locked 目录本身被记录，但内部文件不可见。
	if got := scanEntryPaths(entries); !slices.Equal(got, []string{"locked"}) {
		t.Fatalf("条目 = %v, want [locked]", got)
	}
	if !scanWarningContains(warnings, "跳过目录 locked") {
		t.Fatalf("warning = %v, want 包含目录跳过提示", warnings)
	}
}
