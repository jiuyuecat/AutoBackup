//go:build linux

package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewLockPermissionsLinux(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "locks", "test.lock")

	l, err := NewLock(path)
	if err != nil {
		t.Fatalf("NewLock 失败: %v", err)
	}
	defer l.Close()

	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat 锁文件失败: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("锁文件权限 = %04o, want 0600", fileInfo.Mode().Perm())
	}

	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("Stat 锁目录失败: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("锁目录权限 = %04o, want 0700", dirInfo.Mode().Perm())
	}
}
