//go:build !windows

package fsutil

// IsFileBusy 在 Windows 之外的平台恒为 false：共享/独占锁错误是 Windows 特有，
// Linux 读取普通文件不会返回这类错误，保持原行为（读取失败为致命错误）。
func IsFileBusy(err error) bool { return false }
