//go:build !windows

package fsutil

import "os"

// EnableConsoleColor 判断标准输出是否直连终端。
//
// Unix 终端都支持 ANSI 转义序列，标准输出是字符设备（未被重定向）时即可着色。
// 文件名带 _unix 但没有隐式的平台过滤，因此显式使用 !windows 约束。
func EnableConsoleColor() bool {
	info, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
