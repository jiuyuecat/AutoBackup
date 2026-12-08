//go:build windows

package fsutil

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func windowsAttrs(t *testing.T, path string) uint32 {
	t.Helper()
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString(%q) 失败: %v", path, err)
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		t.Fatalf("GetFileAttributes(%q) 失败: %v", path, err)
	}
	return attrs
}

func setWindowsAttrs(t *testing.T, path string, attrs uint32) {
	t.Helper()
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString(%q) 失败: %v", path, err)
	}
	if err := windows.SetFileAttributes(ptr, attrs); err != nil {
		t.Fatalf("SetFileAttributes(%q) 失败: %v", path, err)
	}
}

func TestStatWindowsAttributes(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "data.bin")
	writeTestFile(t, file, "abc")
	t.Cleanup(func() { _ = os.Chmod(file, 0o644) })

	meta, err := Stat(file)
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if meta.Type != "file" {
		t.Fatalf("Type = %q, want file", meta.Type)
	}
	if meta.Attrs == 0 {
		t.Fatal("Windows 文件 Attrs 不应为 0")
	}
	if meta.Mode != 0o644 {
		t.Fatalf("Mode = %04o, want 0644", meta.Mode)
	}
	if meta.UID != 0 || meta.GID != 0 {
		t.Fatalf("Windows 元数据 UID/GID 应为 0, got %d/%d", meta.UID, meta.GID)
	}

	if err := os.Chmod(file, 0o444); err != nil {
		t.Fatalf("设置只读失败: %v", err)
	}
	meta, err = Stat(file)
	if err != nil {
		t.Fatalf("Stat 只读文件失败: %v", err)
	}
	if meta.Mode != 0o444 {
		t.Fatalf("只读文件 Mode = %04o, want 0444", meta.Mode)
	}
	if meta.Attrs&windows.FILE_ATTRIBUTE_READONLY == 0 {
		t.Fatal("只读文件缺少 FILE_ATTRIBUTE_READONLY")
	}

	dirMeta, err := Stat(dir)
	if err != nil {
		t.Fatalf("Stat 目录失败: %v", err)
	}
	if dirMeta.Mode != 0o755 {
		t.Fatalf("目录 Mode = %04o, want 0755", dirMeta.Mode)
	}
}

func TestApplyMetaPreservesOtherAttributes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "hidden.txt")
	writeTestFile(t, file, "x")
	t.Cleanup(func() { _ = os.Chmod(file, 0o644) })

	attrs := windowsAttrs(t, file)
	setWindowsAttrs(t, file, attrs|windows.FILE_ATTRIBUTE_HIDDEN)
	t.Cleanup(func() { setWindowsAttrs(t, file, attrs) })

	if warns := ApplyMeta(file, Meta{Type: "file", Mode: 0o444}); len(warns) != 0 {
		t.Fatalf("ApplyMeta 返回告警: %v", warns)
	}
	got := windowsAttrs(t, file)
	if got&windows.FILE_ATTRIBUTE_READONLY == 0 {
		t.Fatal("ApplyMeta 后应设置只读属性")
	}
	if got&windows.FILE_ATTRIBUTE_HIDDEN == 0 {
		t.Fatal("ApplyMeta 不应清除隐藏属性")
	}

	if warns := ApplyMeta(file, Meta{Type: "file", Mode: 0o644}); len(warns) != 0 {
		t.Fatalf("ApplyMeta 恢复可写返回告警: %v", warns)
	}
	got = windowsAttrs(t, file)
	if got&windows.FILE_ATTRIBUTE_READONLY != 0 {
		t.Fatal("ApplyMeta 应清除只读属性")
	}
	if got&windows.FILE_ATTRIBUTE_HIDDEN == 0 {
		t.Fatal("ApplyMeta 不应清除隐藏属性")
	}
}

func TestApplyMetaRestoresWindowsAttributes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "attrs.txt")
	writeTestFile(t, file, "x")
	t.Cleanup(func() { _ = os.Chmod(file, 0o644) })

	want := uint32(windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_ARCHIVE)
	if warns := ApplyMeta(file, Meta{Type: "file", Attrs: want}); len(warns) != 0 {
		t.Fatalf("ApplyMeta 返回告警: %v", warns)
	}
	got := windowsAttrs(t, file)
	if got&windows.FILE_ATTRIBUTE_READONLY == 0 || got&windows.FILE_ATTRIBUTE_HIDDEN == 0 {
		t.Fatalf("属性未恢复: got %#x, want 至少包含 %#x", got, want)
	}
	if got&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		t.Fatal("普通文件不应带目录属性")
	}

	// 清除隐藏与只读，保留归档位。
	if warns := ApplyMeta(file, Meta{Type: "file", Attrs: windows.FILE_ATTRIBUTE_ARCHIVE}); len(warns) != 0 {
		t.Fatalf("ApplyMeta 返回告警: %v", warns)
	}
	got = windowsAttrs(t, file)
	if got&(windows.FILE_ATTRIBUTE_READONLY|windows.FILE_ATTRIBUTE_HIDDEN) != 0 {
		t.Fatalf("只读/隐藏属性应被清除: got %#x", got)
	}
}
