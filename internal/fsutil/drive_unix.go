//go:build !windows

package fsutil

// HasDriveLetter 报告路径是否以盘符开头。Linux 上 `C:foo` 是合法文件名，
// 不是盘符，因此恒为 false。
func HasDriveLetter(path string) bool {
	return false
}
