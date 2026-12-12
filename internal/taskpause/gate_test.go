package taskpause

import (
	"context"
	"testing"
	"time"
)

func TestGatePauseResume(t *testing.T) {
	g := New()
	if g.IsPaused() {
		t.Fatal("新门闸不应处于暂停状态")
	}
	g.Pause()
	g.Pause() // 幂等
	if !g.IsPaused() {
		t.Fatal("Pause 后 IsPaused 应为 true")
	}
	g.Resume()
	g.Resume() // 幂等
	if g.IsPaused() {
		t.Fatal("Resume 后 IsPaused 应为 false")
	}
}

func TestWaitWithoutGateReturnsCtxErr(t *testing.T) {
	if err := Wait(context.Background()); err != nil {
		t.Fatalf("未注入门闸且 ctx 未取消时 Wait 应返回 nil，得到 %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Wait(ctx); err != context.Canceled {
		t.Fatalf("ctx 取消时 Wait 应返回 context.Canceled，得到 %v", err)
	}
}

// TestWaitBlocksUntilResume 验证暂停时 Wait 阻塞，Resume 后唤醒返回。
func TestWaitBlocksUntilResume(t *testing.T) {
	g := New()
	ctx := WithGate(context.Background(), g)
	g.Pause()

	done := make(chan error, 1)
	go func() { done <- Wait(ctx) }()

	select {
	case err := <-done:
		t.Fatalf("暂停期间 Wait 不应返回，得到 %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	g.Resume()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Resume 后 Wait 应返回 nil，得到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Resume 后 Wait 超时未返回")
	}
}

// TestWaitCancelPreemptsPause 验证取消优先于暂停：即使门闸仍处于暂停，
// ctx 取消也能让 Wait 立即返回 ctx.Err()。
func TestWaitCancelPreemptsPause(t *testing.T) {
	g := New()
	g.Pause()
	ctx, cancel := context.WithCancel(WithGate(context.Background(), g))

	done := make(chan error, 1)
	go func() { done <- Wait(ctx) }()

	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("取消应让 Wait 返回 context.Canceled，得到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("取消后 Wait 超时未返回")
	}
	if !g.IsPaused() {
		t.Fatal("ctx 取消不应改变门闸的暂停状态")
	}
}
