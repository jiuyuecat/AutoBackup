//go:build linux

package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFileIDLinuxFollowsSymlinkAndHardlink(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("写入文件失败: %v", err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(file, link); err != nil {
		t.Fatalf("创建符号链接失败: %v", err)
	}
	hard := filepath.Join(dir, "hard.txt")
	if err := os.Link(file, hard); err != nil {
		t.Fatalf("创建硬链接失败: %v", err)
	}

	base, err := FileID(file)
	if err != nil {
		t.Fatalf("FileID(file) 失败: %v", err)
	}
	if base.Volume == 0 && base.Index == 0 {
		t.Fatalf("文件 ID 不应为零: %+v", base)
	}
	for _, path := range []string{link, hard} {
		got, err := FileID(path)
		if err != nil {
			t.Fatalf("FileID(%s) 失败: %v", path, err)
		}
		if got != base {
			t.Fatalf("FileID(%s) = %+v, want %+v", path, got, base)
		}
	}

	other := filepath.Join(dir, "other.txt")
	if err := os.WriteFile(other, []byte("y"), 0o644); err != nil {
		t.Fatalf("写入第二个文件失败: %v", err)
	}
	otherID, err := FileID(other)
	if err != nil {
		t.Fatalf("FileID(other) 失败: %v", err)
	}
	if otherID == base {
		t.Fatalf("不同文件不应共享 ID: %+v", otherID)
	}
}

func TestFileIDLinuxDirectory(t *testing.T) {
	dir := t.TempDir()
	id, err := FileID(dir)
	if err != nil {
		t.Fatalf("FileID(dir) 失败: %v", err)
	}
	if id.Volume == 0 || id.Index == 0 {
		t.Fatalf("目录 ID 不应为零: %+v", id)
	}
	again, err := FileID(dir)
	if err != nil {
		t.Fatalf("重复 FileID 失败: %v", err)
	}
	if again != id {
		t.Fatalf("同一目录 ID 不稳定: %+v != %+v", again, id)
	}
}
