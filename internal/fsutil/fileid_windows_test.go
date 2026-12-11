//go:build windows

package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFileIDWindowsFileAndDirectory(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("写入文件失败: %v", err)
	}

	fileID, err := FileID(file)
	if err != nil {
		t.Fatalf("FileID(file) 失败: %v", err)
	}
	if fileID.Index == 0 {
		t.Fatalf("文件索引不应为零: %+v", fileID)
	}
	again, err := FileID(file)
	if err != nil {
		t.Fatalf("重复 FileID(file) 失败: %v", err)
	}
	if again != fileID {
		t.Fatalf("同一文件 ID 不稳定: %+v != %+v", again, fileID)
	}

	dirID, err := FileID(dir)
	if err != nil {
		t.Fatalf("FileID(dir) 失败: %v", err)
	}
	if dirID.Index == 0 {
		t.Fatalf("目录索引不应为零: %+v", dirID)
	}
	if dirID == fileID {
		t.Fatalf("目录与文件不应共享 ID: %+v", dirID)
	}

	hard := filepath.Join(dir, "hard.txt")
	if err := os.Link(file, hard); err != nil {
		t.Fatalf("创建硬链接失败: %v", err)
	}
	hardID, err := FileID(hard)
	if err != nil {
		t.Fatalf("FileID(hard) 失败: %v", err)
	}
	if hardID != fileID {
		t.Fatalf("硬链接 ID = %+v, want %+v", hardID, fileID)
	}

	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(file, link); err != nil {
		t.Logf("当前环境不允许创建符号链接，跳过跟随测试: %v", err)
		return
	}
	linkID, err := FileID(link)
	if err != nil {
		t.Fatalf("FileID(symlink) 失败: %v", err)
	}
	if linkID != fileID {
		t.Fatalf("符号链接 ID = %+v, want 跟随目标 %+v", linkID, fileID)
	}
}
