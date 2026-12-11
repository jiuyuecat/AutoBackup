//go:build windows

package fsutil

import (
	"errors"

	"golang.org/x/sys/windows"
)

// IsFileBusy 报告 err（通常是 *os.PathError）是否由 Windows 共享冲突或独占锁
// 引起。读取已打开文件时os.Open 成功但 Read 失败属于这种场景：文件被其他进程
// 以独占方式锁定，跳过该文件比让整个备份任务失败更符合预期。
func IsFileBusy(err error) bool {
	if err == nil {
		return false
	}
	var errno windows.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return isWindowsBusyErrno(uintptr(errno))
}
