// Package app 负责装配各模块并管理进程生命周期。
package app

import (
	"context"
	"errors"
)

// Options 是命令行传入的运行参数。
type Options struct {
	// DataDir 是数据目录，默认与可执行文件同级。
	DataDir string
	// Listen 非空时覆盖数据库中的 web.host/web.port。
	Listen string
}

// Run 启动应用并阻塞到 ctx 取消或发生致命错误。
func Run(ctx context.Context, opts Options) error {
	return errors.New("应用装配尚未实现（P0-5/P0-8 集成阶段完成）")
}
