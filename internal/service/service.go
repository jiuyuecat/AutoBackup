// Package service 封装以系统服务方式运行 AutoBackup 的平台差异。
//
// Windows 下使用服务控制管理器（SCM）：Run 通过 golang.org/x/sys/windows/svc
// 注册服务入口。Linux 下进程由 systemd 托管（unit 模板见
// deploy/autobackup.service），Run 直接执行回调。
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
