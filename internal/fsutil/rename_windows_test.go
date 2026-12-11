//go:build windows

package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAtomicRenameOverwritesReadOnlyTarget(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "new.tmp")
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(oldPath, []byte("new"), 0o644); err != nil {
		t.Fatalf("写入源文件失败: %v", err)
	}
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatalf("写入目标文件失败: %v", err)
	}
	if err := os.Chmod(target, 0o444); err != nil {
		t.Fatalf("设置目标只读失败: %v", err)
	}

	if err := AtomicRename(oldPath, target); err != nil {
		t.Fatalf("覆盖只读目标失败: %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("读取覆盖后的目标失败: %v", err)
	}
	if string(data) != "new" {
		t.Fatalf("覆盖后内容 = %q, want new", data)
	}
}
