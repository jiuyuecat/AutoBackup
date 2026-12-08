//go:build linux

package fsutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsValidNameLinux(t *testing.T) {
	valid := []string{
		`a\b`,
		"a b",
		"中文.txt",
		strings.Repeat("a", 255),
	}
	for _, name := range valid {
		if err := IsValidName(name); err != nil {
			t.Errorf("IsValidName(%q) = %v, want nil", name, err)
		}
	}

	invalid := []string{
		string([]byte{0xff, 0xfe}),
		"a\x00b",
		strings.Repeat("a", 256),
		"a/b",
	}
	for _, name := range invalid {
		if err := IsValidName(name); err == nil {
			t.Errorf("IsValidName(%q) = nil, want error", name)
		}
	}

	if err := IsValidName(string([]byte{0xff})); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("非 UTF-8 文件名错误信息应说明原因, got %v", err)
	}
}

func TestLongPathLinux(t *testing.T) {
	long := "/" + strings.Repeat("a", 300)
	if got := LongPath(long); got != long {
		t.Fatalf("Linux 上 LongPath 应原样返回, got %q", got)
	}
}

func TestListRootsLinux(t *testing.T) {
	roots, err := ListRoots()
	if err != nil {
		t.Fatalf("ListRoots 失败: %v", err)
	}
	if len(roots) != 1 || roots[0] != "/" {
		t.Fatalf("ListRoots = %v, want [/]", roots)
	}
}

func TestSyncDirLinuxMissing(t *testing.T) {
	if err := SyncDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("SyncDir 不存在的目录应返回错误")
	}
}

func TestAtomicRenameLinux(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.tmp")
	dst := filepath.Join(dir, "a")
	writeTestFile(t, src, "a")
	writeTestFile(t, dst, "b")

	if err := AtomicRename(src, dst); err != nil {
		t.Fatalf("AtomicRename 覆盖失败: %v", err)
	}
	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("读取目标失败: %v", err)
	}
	if string(b) != "a" {
		t.Fatalf("目标内容 = %q, want a", b)
	}
}
