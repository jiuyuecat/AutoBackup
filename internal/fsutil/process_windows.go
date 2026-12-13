//go:build windows

package fsutil

import "golang.org/x/sys/windows"

// stillActive 是 GetExitCodeProcess 对“进程尚未退出”的返回值（STILL_ACTIVE）。
const stillActive = 259

// ProcessAlive 报告 pid 对应的进程是否仍存在。Windows 上没有 kill(pid, 0)
// 这类探测，因此打开进程句柄查询退出码：打开失败（进程已退出或无权限）
// 视为不存活，退出码仍为 STILL_ACTIVE 视为存活。
//
// 该函数只供更新器等待旧进程退出使用，读到权限不足等异常时按“不存活”处理，
// 让更新器尽快继续替换流程，而不是无限等待。
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return false
	}
	return code == stillActive
}
