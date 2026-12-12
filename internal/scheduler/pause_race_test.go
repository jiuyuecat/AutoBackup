package scheduler

import (
	"context"
	"sync"
	"testing"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/state"
)

// stepRunner 每次运行向 started 报告开始，然后等待测试为本次运行提供的
// release 通道，用于精确控制“运行结束”与 PauseTask 的并发顺序。
type stepRunner struct {
	started  chan struct{}
	releases chan chan struct{}
}

func newStepRunner() *stepRunner {
	return &stepRunner{
		started:  make(chan struct{}, 1),
		releases: make(chan chan struct{}, 1),
	}
}

func (r *stepRunner) RunTask(ctx context.Context, task config.Task) error {
	select {
	case r.started <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	var release chan struct{}
	select {
	case release = <-r.releases:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestPauseTaskRaceWithRunEndDoesNotStick 反复并发触发“PauseTask”与“运行结束”：
// 无论两者谁先，任务结束后 Active.Paused 都不能残留 true，任务也不能卡在暂停态。
func TestPauseTaskRaceWithRunEndDoesNotStick(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	// 固定计划（未来时刻）避免自动触发；运行完全由手动入队驱动。
	createTestTask(t, store, "a", true, "23:59")

	runner := newStepRunner()
	bus := state.New(0)
	s := New(testOptions(store, clock, runner))
	s.SetBus(bus)
	startScheduler(t, s)

	const iterations = 200
	for i := 0; i < iterations; i++ {
		if !s.Enqueue("a") {
			t.Fatalf("第 %d 次入队失败", i)
		}
		select {
		case <-runner.started:
		case <-time.After(2 * time.Second):
			t.Fatalf("第 %d 次等待任务启动超时", i)
		}
		release := make(chan struct{})
		runner.releases <- release

		// 暂停与运行结束并发发生：旧实现会在解锁后写回 paused=true，
		// 而 run() 已清空门闸，导致 Active.Paused 永久卡住。
		// 用紧密循环反复 PauseTask，才能在“解锁后、写 bus 前”的窄窗口内
		// 与 run() 的清理交错，稳定复现该逻辑竞态。
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for s.Status("a") == statusRunning {
				s.PauseTask("a")
			}
		}()
		go func() {
			defer wg.Done()
			close(release)
		}()
		wg.Wait()

		waitFor(t, "任务结束", 2*time.Second, func() bool { return s.Status("a") == statusIdle })
		if s.IsPaused("a") {
			t.Fatalf("第 %d 次结束后任务不应仍处于暂停", i)
		}
		if a, ok := bus.ActiveByTask("a"); ok && a.Paused {
			t.Fatalf("第 %d 次结束后 Active.Paused 不应残留 true: %+v", i, a)
		}
	}
}

// TestCancelPausedQueuedTaskRemovesActiveEntry 验证暂停排队任务后取消，
// 不会在 active 中残留仅含 TaskID 的空条目。
func TestCancelPausedQueuedTaskRemovesActiveEntry(t *testing.T) {
	bus := state.New(0)
	s := New(testOptions(newTestStore(t), newFakeClock(at(2026, 12, 8, 10, 0)), newChannelRunner()))
	s.SetBus(bus)

	// 不启动循环，直接构造 queued 状态，避免异步 dispatch 抢跑。
	s.mu.Lock()
	s.started = true
	s.tasks["a"] = &taskEntry{task: config.Task{ID: "a"}, status: statusQueued}
	s.queue = append(s.queue, "a")
	s.mu.Unlock()

	if !s.PauseTask("a") {
		t.Fatal("queued 任务应可暂停")
	}
	if a, ok := bus.ActiveByTask("a"); !ok || !a.Paused {
		t.Fatalf("暂停 queued 任务后应写入占位 active: %+v, ok=%v", a, ok)
	}

	if !s.Cancel("a") {
		t.Fatal("取消 queued 任务应返回 true")
	}
	if a, ok := bus.ActiveByTask("a"); ok {
		t.Fatalf("取消后不应残留 active 条目: %+v", a)
	}
	if got := len(bus.Snapshot().Active); got != 0 {
		t.Fatalf("取消后 active 条数 = %d, 期望 0", got)
	}
}

// TestCancelAfterResumeQueuedClearsPlaceholder 锁定既有契约：ResumeTask 只清
// Paused 标志、不移除占位 active 条目（留给运行/结束清理）。若任务随后被取消
// 且从未真正运行，取消路径的 clearTaskGateLocked -> ClearActivePaused 仍会
// 移除该占位条目，不会残留一条永不清除的空 Active。
func TestCancelAfterResumeQueuedClearsPlaceholder(t *testing.T) {
	bus := state.New(0)
	s := New(testOptions(newTestStore(t), newFakeClock(at(2026, 12, 8, 10, 0)), newChannelRunner()))
	s.SetBus(bus)

	// 不启动循环，直接构造 queued 状态，避免异步 dispatch 抢跑。
	s.mu.Lock()
	s.started = true
	s.tasks["a"] = &taskEntry{task: config.Task{ID: "a"}, status: statusQueued}
	s.queue = append(s.queue, "a")
	s.mu.Unlock()

	if !s.PauseTask("a") {
		t.Fatal("queued 任务应可暂停")
	}
	if !s.ResumeTask("a") {
		t.Fatal("ResumeTask 应返回 true")
	}
	// 既有契约：Resume 只清 paused，占位条目仍在（由运行或结束路径清理）。
	a, ok := bus.ActiveByTask("a")
	if !ok {
		t.Fatal("Resume 后占位 active 条目应保留（既有契约）")
	}
	if a.Paused {
		t.Fatalf("Resume 后 Paused 应为 false: %+v", a)
	}
	if !isPlaceholderActiveForTest(a) {
		t.Fatalf("Resume 后条目应仍是占位记录: %+v", a)
	}

	if !s.Cancel("a") {
		t.Fatal("取消排队任务应返回 true")
	}
	if a, ok := bus.ActiveByTask("a"); ok {
		t.Fatalf("取消后不应残留占位 active 条目: %+v", a)
	}
	if got := len(bus.Snapshot().Active); got != 0 {
		t.Fatalf("取消后 active 条数 = %d, 期望 0", got)
	}
}

// isPlaceholderActiveForTest 对应 state 包的占位判定：无 StartedAt、无 Phase。
func isPlaceholderActiveForTest(a state.Active) bool {
	return a.StartedAt == "" && a.Phase == ""
}
