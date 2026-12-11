//go:build windows

package fsutil

// HasDriveLetter 报告路径是否以盘符开头（如 C:foo 或 C:\dir）。
//
// Windows 上盘符/盘符相对路径不是合法的版本内相对路径，恢复与导出必须拒绝；
// Linux 允许把 C:foo 当作普通文件名，对应实现恒为 false。
func HasDriveLetter(path string) bool {
	return len(path) >= 2 && path[1] == ':' &&
		((path[0] >= 'a' && path[0] <= 'z') || (path[0] >= 'A' && path[0] <= 'Z'))
}
