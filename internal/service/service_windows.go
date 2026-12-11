//go:build windows

package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows/svc"
)

const (
	// stopTimeout 是 SCM 请求停止后等待 run 回调完成清理的上限。
	// 与 deploy/autobackup.service 的 TimeoutStopSec=30 保持一致。
	stopTimeout = 30 * time.Second
)

// IsWindowsService 判断当前进程是否由 Windows 服务控制管理器启动。
// 普通命令行进程返回 false；检测失败也按非服务进程处理。
func IsWindowsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

// Run 以服务方式运行 run 回调。
//
// 当进程由 SCM 启动时，Run 注册服务入口并阻塞到服务停止；收到 Stop 或
// Shutdown 时取消传给 run 的 ctx，并等待其完成清理（最长 stopTimeout）。
// 因停止请求产生的 context.Canceled/DeadlineExceeded 视为正常停止并返回 nil。
// 普通进程直接以 Background 上下文执行 run；需要响应 Ctrl+C 的调用方应
// 自行创建信号上下文（见包注释）。
func Run(name string, run func(ctx context.Context) error) error {
	if run == nil {
		return errors.New("run 回调不能为空")
	}

	isService, err := svc.IsWindowsService()
	if err != nil {
		return fmt.Errorf("检测 Windows 服务环境失败: %w", err)
	}
	if !isService {
		return run(context.Background())
	}
	if err := validateName(name); err != nil {
		return err
	}

	h := newHandler(run)
	if err := svc.Run(name, h); err != nil {
		return fmt.Errorf("启动 Windows 服务 %q 失败: %w", name, err)
	}

	// Execute 在 svc.Run 返回前把 run 的结果写入缓冲通道；这里不会阻塞。
	select {
	case err := <-h.resultCh:
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil
		}
		return err
	default:
		return nil
	}
}

// handler 把 SCM 的生命周期映射为可取消的 context。
type handler struct {
	run      func(context.Context) error
	resultCh chan error
}

func newHandler(run func(context.Context) error) *handler {
	return &handler{
		run:      run,
		resultCh: make(chan error, 1),
	}
}

// Execute 实现 svc.Handler。
//
// 返回值中第一个参数表示退出码是否为服务专属退出码，第二个参数是退出码。
// 正常结束或收到停止请求返回 (false, 0)；run 返回错误返回 (true, 1)。
func (h *handler) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepts = svc.AcceptStop | svc.AcceptShutdown

	changes <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- h.run(ctx) }()

	changes <- svc.Status{State: svc.Running, Accepts: accepts}

	for {
		select {
		case err := <-done:
			changes <- svc.Status{State: svc.StopPending}
			return h.finish(err)
		case req := <-requests:
			switch req.Cmd {
			case svc.Interrogate:
				changes <- req.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				cancel()
				return h.finish(h.wait(done))
			}
		}
	}
}

// wait 等待 run 在取消后完成，避免 Execute 提前返回导致进程在清理途中退出。
func (h *handler) wait(done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-time.After(stopTimeout):
		return fmt.Errorf("等待任务退出超时（%s）", stopTimeout)
	}
}

func (h *handler) finish(err error) (bool, uint32) {
	h.resultCh <- err
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, 0
	}
	return true, 1
}
