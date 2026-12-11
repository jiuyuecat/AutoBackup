//go:build !windows

package service

import (
	"context"
	"errors"
	"fmt"
)

// IsWindowsService 在非 Windows 系统上恒为 false。
func IsWindowsService() bool {
	return false
}

// Run 直接执行 run 回调。Linux 下由 systemd 管理进程与信号（见
// deploy/autobackup.service），本包不介入生命周期。
func Run(_ string, run func(ctx context.Context) error) error {
	if run == nil {
		return errors.New("run 回调不能为空")
	}
	return run(context.Background())
}

// Install 在非 Windows 系统上不可用。Linux 请使用 deploy/autobackup.service
// 与 systemctl 安装为系统服务。当前 cmd 入口不调用该函数，仅测试覆盖。
func Install(_, _, _, _ string) error {
	return fmt.Errorf("Windows 服务安装仅在 Windows 支持；Linux 请使用 deploy/autobackup.service 与 systemctl: %w", ErrUnsupported)
}

// Uninstall 在非 Windows 系统上不可用。Linux 请使用 systemctl 卸载服务。
// 当前 cmd 入口不调用该函数，仅测试覆盖。
func Uninstall(_ string) error {
	return fmt.Errorf("Windows 服务卸载仅在 Windows 支持；Linux 请使用 systemctl disable --now autobackup: %w", ErrUnsupported)
}
