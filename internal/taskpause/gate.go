// Package taskpause 提供任务级的“暂停/继续”门闸。
//
// 备份引擎在执行循环的既有 ctx 检查点旁调用 Wait：未暂停时立即返回，
// 暂停时阻塞直到 Resume 或 ctx 取消。取消优先于暂停，保证取消路径仍能退出。
// 门闸通过 context value 传入执行链，不侵入 RunTask 等函数签名；未注入门闸的
// context（如单测直接调用引擎）行为与原来的 ctx.Err() 检查完全一致。
package taskpause

import (
	"context"
	"sync"
)

type ctxKey struct{}

// Gate 是一个可恢复的暂停门闸。零值可用，但建议使用 New 创建。
type Gate struct {
	mu     sync.Mutex
	paused bool
	wake   chan struct{}
}

// New 创建一个未暂停的门闸。
func New() *Gate {
	return &Gate{wake: make(chan struct{})}
}

// Pause 进入暂停状态；重复调用无副作用。
func (g *Gate) Pause() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.wake == nil {
		g.wake = make(chan struct{})
	}
	g.paused = true
}

// Resume 退出暂停并唤醒所有等待者；未暂停时无副作用。
func (g *Gate) Resume() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.paused {
		return
	}
	g.paused = false
	close(g.wake)
	g.wake = make(chan struct{})
}

// IsPaused 报告当前是否处于暂停状态。
func (g *Gate) IsPaused() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused
}

// Wait 在暂停时阻塞，Resume 或 ctx 取消后返回；ctx 取消优先。
// 没有门闸的 context 直接返回 ctx.Err()，与原有 ctx 检查语义一致。
func Wait(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if g, ok := ctx.Value(ctxKey{}).(*Gate); ok && g != nil {
		return g.wait(ctx)
	}
	return ctx.Err()
}

func (g *Gate) wait(ctx context.Context) error {
	for {
		g.mu.Lock()
		if !g.paused {
			g.mu.Unlock()
			return nil
		}
		wake := g.wake
		g.mu.Unlock()
		select {
		case <-wake:
			// 被 Resume 唤醒，回到循环重新检查状态；可能已被再次 Pause。
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// WithGate 把门闸注入 context；g 为 nil 时原样返回 ctx。
func WithGate(ctx context.Context, g *Gate) context.Context {
	if g == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, g)
}
