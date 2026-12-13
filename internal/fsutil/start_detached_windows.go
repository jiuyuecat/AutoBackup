//go:build windows

package fsutil

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// StartDetached 启动一个与当前进程脱离控制台和进程组的子进程，并立即释放
// 进程句柄。dir 为空表示继承当前工作目录，非空则作为子进程工作目录。
//
// 用途：自动更新器必须在主程序被 Ctrl+C 或关闭控制台窗口时存活，否则会
// 与主程序一起被杀，导致替换永远不会发生。Windows 上 Ctrl+C/关窗口会通知
// 整个控制台进程组，因此子进程用 DETACHED_PROCESS（不附加任何控制台）+
// CREATE_NEW_PROCESS_GROUP（不加入父进程组）启动，只受自己的生命周期约束。
//
// 子进程不继承标准句柄：脱离控制台后原句柄已无意义，继承无效句柄反而可能
// 让启动失败。注意 Windows 的 syscall.StartProcess 强制要求 Files 至少 3 项，
// 因此用三个 nil 占位表示“不复制任何句柄”。
func StartDetached(path string, args []string, dir string) error {
	proc, err := os.StartProcess(path, args, &os.ProcAttr{
		Dir:   dir,
		Files: make([]*os.File, 3),
		Sys: &syscall.SysProcAttr{
			CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
		},
	})
	if err != nil {
		return err
	}
	return proc.Release()
}
