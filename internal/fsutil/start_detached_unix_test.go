//go:build !windows

package fsutil

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestStartDetachedMissingPath 验证路径不存在时返回错误，且不会静默成功。
func TestStartDetachedMissingPath(t *testing.T) {
	err := StartDetached(filepath.Join(t.TempDir(), "does-not-exist"), []string{"does-not-exist"}, "")
	if err == nil {
		t.Fatal("启动不存在的程序应返回错误")
	}
}

// TestStartDetachedStarts 启动一个无害的短命进程，验证 Setsid 启动能被系统
// 接受。用 true 命令模拟一次正常启动，不产生副作用。
func TestStartDetachedStarts(t *testing.T) {
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skipf("找不到 true 命令: %v", err)
	}
	if err := StartDetached(truePath, []string{truePath}, t.TempDir()); err != nil {
		t.Fatalf("启动 detached 进程失败: %v", err)
	}
}
