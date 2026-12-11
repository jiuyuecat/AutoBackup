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
// 目标已存在且是只读普通文件时，先清除只读属性再覆盖，否则 Windows 会以
// ACCESS_DENIED 拒绝覆盖（恢复只读文件第二次会失败）。清除属性失败时不改变
// 原始 rename 错误，仍按原逻辑重试/返回。目标被占用/拒绝访问时按
// 50/100/200/400/800ms 退避重试，最终仍失败则返回包装错误。
func AtomicRename(oldPath, newPath string) error {
	clearReadOnlyTarget(newPath)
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

// clearReadOnlyTarget 在覆盖 rename 前清除已存在普通文件的只读属性。
//
// 只处理普通文件：目录/重解析点/符号链接不碰，避免影响链接目标或改变
// 目录语义。任何读取/写入属性失败都静默返回，让后续 rename 保持原有错误。
func clearReadOnlyTarget(path string) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	ptr, err := windows.UTF16PtrFromString(LongPath(path))
	if err != nil {
		return
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil || attrs&windows.FILE_ATTRIBUTE_READONLY == 0 {
		return
	}
	_ = windows.SetFileAttributes(ptr, attrs&^windows.FILE_ATTRIBUTE_READONLY)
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
