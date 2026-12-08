//go:build windows

package service

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

var errTestRun = errors.New("测试用 run 错误")

// TestIsWindowsServiceInTestProcess 验证普通 go test 进程不被识别为服务。
func TestIsWindowsServiceInTestProcess(t *testing.T) {
	if IsWindowsService() {
		t.Skip("当前测试进程由 SCM 启动，无法验证非服务分支")
	}
}

// TestRunNonService 验证普通进程下 Run 直接执行回调并透传结果。
func TestRunNonService(t *testing.T) {
	if IsWindowsService() {
		t.Skip("当前测试进程由 SCM 启动，无法验证非服务分支")
	}

	called := false
	err := Run("AutoBackupTest", func(ctx context.Context) error {
		called = true
		if ctx == nil {
			t.Fatal("run 收到 nil context")
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("普通进程的 context 不应被取消: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if !called {
		t.Fatal("Run 未执行回调")
	}

	err = Run("AutoBackupTest", func(context.Context) error { return errTestRun })
	if !errors.Is(err, errTestRun) {
		t.Fatalf("Run 未透传回调错误: got %v", err)
	}
}

// TestHandlerRunCompletes 验证回调正常结束时返回成功状态并记录 nil 结果。
func TestHandlerRunCompletes(t *testing.T) {
	h := newHandler(func(context.Context) error { return nil })
	changes := make(chan svc.Status, 8)
	requests := make(chan svc.ChangeRequest)
	done := make(chan struct{})
	var specific bool
	var code uint32

	go func() {
		specific, code = h.Execute(nil, requests, changes)
		close(done)
	}()

	waitDone(t, done)
	if specific || code != 0 {
		t.Fatalf("正常结束退出状态 = (%v, %d), want (false, 0)", specific, code)
	}
	if err := <-h.resultCh; err != nil {
		t.Fatalf("result = %v, want nil", err)
	}
	assertStatusSequence(t, changes, []svc.State{svc.StartPending, svc.Running, svc.StopPending})
}

// TestHandlerRunError 验证回调失败时返回服务专属退出码 1。
func TestHandlerRunError(t *testing.T) {
	h := newHandler(func(context.Context) error { return errTestRun })
	changes := make(chan svc.Status, 8)
	requests := make(chan svc.ChangeRequest)
	done := make(chan struct{})
	var specific bool
	var code uint32

	go func() {
		specific, code = h.Execute(nil, requests, changes)
		close(done)
	}()

	waitDone(t, done)
	if !specific || code != 1 {
		t.Fatalf("失败退出状态 = (%v, %d), want (true, 1)", specific, code)
	}
	if err := <-h.resultCh; !errors.Is(err, errTestRun) {
		t.Fatalf("result = %v, want %v", err, errTestRun)
	}
}

// TestHandlerStopCancels 验证 Stop/Shutdown 会取消上下文、等待回调退出，
// 并把 context.Canceled 视为正常停止。
func TestHandlerStopCancels(t *testing.T) {
	for _, cmd := range []svc.Cmd{svc.Stop, svc.Shutdown} {
		t.Run(cmdName(cmd), func(t *testing.T) {
			started := make(chan struct{})
			h := newHandler(func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			})
			changes := make(chan svc.Status, 8)
			requests := make(chan svc.ChangeRequest, 1)
			done := make(chan struct{})
			var specific bool
			var code uint32

			go func() {
				specific, code = h.Execute(nil, requests, changes)
				close(done)
			}()

			// 等待回调开始，确保 Stop 发生在 Running 之后。
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("回调未启动")
			}
			requests <- svc.ChangeRequest{Cmd: cmd}

			waitDone(t, done)
			if specific || code != 0 {
				t.Fatalf("停止退出状态 = (%v, %d), want (false, 0)", specific, code)
			}
			if err := <-h.resultCh; !errors.Is(err, context.Canceled) {
				t.Fatalf("result = %v, want context.Canceled", err)
			}
			assertStatusSequence(t, changes, []svc.State{svc.StartPending, svc.Running, svc.StopPending})
		})
	}
}

// TestInstallValidatesInput 只覆盖不接触 SCM 的参数校验分支。
func TestInstallValidatesInput(t *testing.T) {
	if err := Install("", "AutoBackup", "unused.exe", ""); err == nil {
		t.Fatal("空服务名未报错")
	}
	missing := filepath.Join(t.TempDir(), "missing.exe")
	if err := Install("AutoBackupTest", "AutoBackup", missing, ""); err == nil {
		t.Fatal("不存在的可执行文件未报错")
	}
}

// TestUninstallValidatesInput 只覆盖不接触 SCM 的参数校验分支。
func TestUninstallValidatesInput(t *testing.T) {
	if err := Uninstall(""); err == nil {
		t.Fatal("空服务名未报错")
	}
	if err := Uninstall("bad/name"); err == nil {
		t.Fatal("包含斜杠的服务名未报错")
	}
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler 未在超时内返回")
	}
}

func assertStatusSequence(t *testing.T, changes <-chan svc.Status, want []svc.State) {
	t.Helper()
	for i, state := range want {
		select {
		case got := <-changes:
			if got.State != state {
				t.Fatalf("第 %d 个状态 = %v, want %v", i+1, got.State, state)
			}
		case <-time.After(time.Second):
			t.Fatalf("未收到第 %d 个状态 %v", i+1, state)
		}
	}
}

func cmdName(cmd svc.Cmd) string {
	switch cmd {
	case svc.Stop:
		return "Stop"
	case svc.Shutdown:
		return "Shutdown"
	default:
		return "Unknown"
	}
}
