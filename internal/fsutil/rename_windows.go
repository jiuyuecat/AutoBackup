//go:build windows

package fsutil

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// renameBackoff 是 Windows 改名遇占用时的重试间隔（共 5 次）。
var renameBackoff = []time.Duration{
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	400 * time.Millisecond,
	800 * time.Millisecond,
}

// AtomicRename 原子改名；目标存在时覆盖（MoveFileEx REPLACE_EXISTING）。
//
// 目标被占用/拒绝访问时按 50/100/200/400/800ms 退避重试，最终仍失败则返回包装错误。
func AtomicRename(oldPath, newPath string) error {
	err := os.Rename(oldPath, newPath)
	if err == nil {
		return nil
	}
	if !isRetryableRenameError(err) {
		return fmt.Errorf("原子改名失败 %s -> %s: %w", oldPath, newPath, err)
	}

	for _, delay := range renameBackoff {
		time.Sleep(delay)
		if err = os.Rename(oldPath, newPath); err == nil {
			return nil
		}
		if !isRetryableRenameError(err) {
			break
		}
	}
	return fmt.Errorf("原子改名失败（重试后目标仍被占用） %s -> %s: %w", oldPath, newPath, err)
}

// isRetryableRenameError 判断改名错误是否值得退避重试。
func isRetryableRenameError(err error) bool {
	var errno windows.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_ACCESS_DENIED,
		windows.ERROR_LOCK_VIOLATION:
		return true
	}
	return false
}
