//go:build !windows

package fsutil

import (
	"os"
	"syscall"
)

// StartDetached 启动一个与当前进程脱离会话/终端的子进程，并立即释放进程
// 句柄。dir 为空表示继承当前工作目录，非空则作为子进程工作目录。
//
// 用途：自动更新器必须在主程序被 Ctrl+C 或关闭终端时存活，否则会与主程序
// 一起被杀，导致替换永远不会发生。Unix 上子进程以 Setsid 启动，成为新会话
// 的首进程且没有控制终端，因此终端产生的 SIGHUP/SIGINT 不会送达更新器。
//
// 子进程不继承终端句柄：脱离终端后原句柄已无意义，诊断输出统一丢弃到
// /dev/null，避免写入已关闭的 fd 产生 EBADF 噪音。
func StartDetached(path string, args []string, dir string) error {
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = devNull.Close() }()

	proc, err := os.StartProcess(path, args, &os.ProcAttr{
		Dir:   dir,
		Files: []*os.File{devNull, devNull, devNull},
		Sys:   &syscall.SysProcAttr{Setsid: true},
	})
	if err != nil {
		return err
	}
	return proc.Release()
}
