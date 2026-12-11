//go:build !windows

package service

import (
	"context"
	"errors"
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
