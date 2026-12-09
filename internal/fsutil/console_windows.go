//go:build windows

package fsutil

import "golang.org/x/sys/windows"

// EnableConsoleColor 尝试为标准输出启用 ANSI 转义序列。
//
// 只有标准输出绑定到真实控制台、且 SetConsoleMode 成功时才返回 true。
// 输出被重定向到文件/管道、服务模式没有控制台，或系统不支持虚拟终端
// 时返回 false，调用方据此保持无颜色输出。
func EnableConsoleColor() bool {
	handle, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
	if err != nil || handle == windows.InvalidHandle {
		return false
	}
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		// 标准输出被重定向时通常返回 ERROR_INVALID_HANDLE。
		return false
	}
	// 可能已经由系统或启动环境启用过，避免重复设置。
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	if err := windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
		return false
	}
	return true
}
