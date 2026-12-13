//go:build windows

package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

// TestStartDetachedMissingPath 验证路径不存在时返回错误，且不会静默成功。
func TestStartDetachedMissingPath(t *testing.T) {
	err := StartDetached(filepath.Join(t.TempDir(), "does-not-exist.exe"), []string{"does-not-exist.exe"}, "")
	if err == nil {
		t.Fatal("启动不存在的程序应返回错误")
	}
}

// TestStartDetachedStarts 启动一个无害的短命进程，验证 DETACHED_PROCESS /
// CREATE_NEW_PROCESS_GROUP 组合能被系统接受。更新器是控制台程序，用 cmd 的
// `exit` 子命令模拟一次正常启动即可，不覆盖任何文件。
func TestStartDetachedStarts(t *testing.T) {
	cmdPath := os.Getenv("COMSPEC")
	if cmdPath == "" {
		cmdPath = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	if _, err := os.Stat(cmdPath); err != nil {
		t.Skipf("找不到 cmd.exe: %v", err)
	}

	args := []string{cmdPath, "/c", "exit", "0"}
	if err := StartDetached(cmdPath, args, t.TempDir()); err != nil {
		t.Fatalf("启动 detached 进程失败: %v", err)
	}
}
