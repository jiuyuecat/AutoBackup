//go:build !windows

package service

import (
	"context"
	"errors"
	"testing"
)

// TestIsWindowsServiceFalse 验证非 Windows 平台恒为 false。
func TestIsWindowsServiceFalse(t *testing.T) {
	if IsWindowsService() {
		t.Fatal("非 Windows 平台 IsWindowsService 应为 false")
	}
}

// TestRunInvokesCallback 验证非 Windows 平台 Run 直接透传回调结果。
func TestRunInvokesCallback(t *testing.T) {
	called := false
	err := Run("autobackup", func(ctx context.Context) error {
		called = true
		if ctx == nil {
			t.Fatal("run 收到 nil context")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if !called {
		t.Fatal("Run 未执行回调")
	}

	want := errors.New("测试错误")
	if err := Run("autobackup", func(context.Context) error { return want }); !errors.Is(err, want) {
		t.Fatalf("Run 未透传回调错误: got %v", err)
	}
}

// TestInstallUnsupported 验证 Linux 下安装操作返回明确的不支持错误。
func TestInstallUnsupported(t *testing.T) {
	err := Install("autobackup", "AutoBackup", "/usr/local/bin/autobackup", "/var/lib/autobackup")
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Install 错误 = %v, want ErrUnsupported", err)
	}
}

// TestUninstallUnsupported 验证 Linux 下卸载操作返回明确的不支持错误。
func TestUninstallUnsupported(t *testing.T) {
	err := Uninstall("autobackup")
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Uninstall 错误 = %v, want ErrUnsupported", err)
	}
}
