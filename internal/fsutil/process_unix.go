//go:build !windows

package fsutil

import (
	"errors"

	"golang.org/x/sys/unix"
)

// ProcessAlive 报告 pid 对应的进程是否仍存在。用 kill(pid, 0) 探测：
// 返回 nil 表示存在且可发信号；EPERM 表示进程存在但当前用户无权发信号，
// 同样视为存活；ESRCH 表示不存在。
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := unix.Kill(pid, 0)
	if err == nil {
		return true
	}
	return errors.Is(err, unix.EPERM)
}
