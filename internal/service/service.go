// Package service 封装以系统服务方式运行和安装 AutoBackup 的平台差异。
//
// Windows 下使用服务控制管理器（SCM）：Run 通过 golang.org/x/sys/windows/svc
// 注册服务入口，Install/Uninstall 通过 svc/mgr 创建或删除服务。Linux 下进程
// 由 systemd 托管（unit 模板见 deploy/autobackup.service），Run 直接执行回调，
// Install/Uninstall 返回 ErrUnsupported 并提示使用 systemctl。
//
// 上层接入方式：普通进程保留 main 自己创建的信号上下文，只有 SCM 启动时
// 才交给 service.Run 管理生命周期。
//
//	run := func(ctx context.Context) error {
//		return app.Run(ctx, app.Options{DataDir: dataDir, Listen: listen})
//	}
//	if service.IsWindowsService() {
//		err = service.Run("AutoBackup", run)
//	} else {
//		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
//		defer stop()
//		err = run(ctx)
//	}
package service

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrNotExist 表示目标 Windows 服务不存在。Uninstall 返回的错误可用
	// errors.Is(err, ErrNotExist) 判断。
	ErrNotExist = errors.New("服务不存在")

	// ErrUnsupported 表示当前操作系统不支持该操作。Linux 下 Install/Uninstall
	// 返回的错误可用 errors.Is(err, ErrUnsupported) 判断。
	ErrUnsupported = errors.New("当前系统不支持该操作")
)

// validateName 校验服务名。SCM 服务名不能包含斜杠，长度上限为 256 个字符。
func validateName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("服务名不能为空")
	}
	if len(name) > 256 {
		return fmt.Errorf("服务名过长（%d 字符，上限 256）", len(name))
	}
	if strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("服务名 %q 不能包含斜杠", name)
	}
	return nil
}
