//go:build linux

package fsutil

import "os"

// EnableConsoleColor 判断标准输出是否直连终端。
//
// Linux 终端都支持 ANSI 转义序列，标准输出是字符设备（未被重定向）时即可
// 着色。与同包其它 unix 实现一致使用 linux 约束；macOS 等平台不在 v1 范围。
func EnableConsoleColor() bool {
	info, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
