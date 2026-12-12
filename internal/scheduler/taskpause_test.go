package scheduler

import (
	"context"
	"testing"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/state"
	"autobackup/internal/taskpause"
)

// TestPauseTaskStates 直接构造内存表，验证 PauseTask/ResumeTask/IsPaused
// 在各状态下的返回语义（无需启动调度循环，避免异步 dispatch 干扰）。
func TestPauseTaskStates(t *testing.T) {
	s := New(testOptions(newTestStore(t), newFakeClock(at(2026, 12, 8, 10, 0)), newChannelRunner()))
	task := config.Task{ID: "a"}

	s.mu.Lock()
	s.started = true
	s.tasks["a"] = &taskEntry{task: task, status: statusQueued}
	s.mu.Unlock()

	if !s.PauseTask("a") {
		t.Fatal("queued 任务应可暂停")
	}
	if !s.IsPaused("a") {
		t.Fatal("PauseTask 后 IsPaused 应为 true")
	}
	if !s.PauseTask("a") {
		t.Fatal("重复 PauseTask 应幂等返回 true")
	}
	if !s.ResumeTask("a") {
		t.Fatal("ResumeTask 应返回 true")
	}
	if s.IsPaused("a") {
		t.Fatal("ResumeTask 后 IsPaused 应为 false")
	}
	if s.ResumeTask("a") {
		t.Fatal("未暂停时 ResumeTask 应返回 false")
	}

	// 未知任务 / idle 任务不能暂停或恢复。
	if s.PauseTask("missing") || s.ResumeTask("missing") {
		t.Fatal("未知任务不应可暂停/恢复")
	}
	s.mu.Lock()
	s.tasks["a"].status = statusIdle
	s.mu.Unlock()
	if s.PauseTask("a") {
		t.Fatal("idle 任务不应可暂停")
	}
}

// pauseRun 是一次运行的控制句柄；每次 RunTask 调用都创建独立的通道，
// 避免测试在不同 run 之间复用/改写通道造成数据竞争。
type pauseRun struct {
	id         string
	ready      chan struct{} // runner 到达 Wait 前发出，测试据此先完成暂停
	proceed    chan struct{}
	release    chan struct{}
	passedWait chan string
}

// pauseAwareRunner 在 proceed 后调用 taskpause.Wait(ctx)，
// 用于验证门闸通过 context 注入并在暂停时真正冻结执行。
type pauseAwareRunner struct {
	started chan *pauseRun
}

func newPauseAwareRunner() *pauseAwareRunner {
	return &pauseAwareRunner{started: make(chan *pauseRun, 16)}
}

func (r *pauseAwareRunner) RunTask(ctx context.Context, task config.Task) error {
	run := &pauseRun{
		id:         task.ID,
		ready:      make(chan struct{}),
		proceed:    make(chan struct{}),
		release:    make(chan struct{}),
		passedWait: make(chan string, 1),
	}
	r.started <- run
	close(run.ready)
	select {
	case <-run.proceed:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := taskpause.Wait(ctx); err != nil {
		return err
	}
	run.passedWait <- task.ID
	select {
	case <-run.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func receivePauseRun(t *testing.T, r *pauseAwareRunner) *pauseRun {
	t.Helper()
	select {
	case run := <-r.started:
		return run
	case <-time.After(2 * time.Second):
		t.Fatal("等待任务启动超时")
		return nil
	}
}

// TestTaskPauseFreezesRunner 验证：运行中暂停后，引擎的 Wait 被冻结；
// Resume 后立即继续；任务结束后门闸被清理，下次运行拿到全新的门闸。
func TestTaskPauseFreezesRunner(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	// 固定计划（未来时刻）避免启动时自动触发；运行完全由手动入队驱动。
	createTestTask(t, store, "a", true, "23:59")

	runner := newPauseAwareRunner()
	bus := state.New(0)
	s := New(testOptions(store, clock, runner))
	s.SetBus(bus)
	startScheduler(t, s)

	if !s.Enqueue("a") {
		t.Fatal("手动入队失败")
	}
	run1 := receivePauseRun(t, runner)
	<-run1.ready

	if !s.PauseTask("a") {
		t.Fatal("运行中任务应可暂停")
	}
	s.mu.Lock()
	gate1 := s.tasks["a"].gate
	s.mu.Unlock()
	if gate1 == nil {
		t.Fatal("暂停后 entry.gate 不应为 nil")
	}
	if a, ok := bus.ActiveByTask("a"); !ok || !a.Paused {
		t.Fatal("PauseTask 后 Active.Paused 应为 true")
	}

	// 放行到 Wait 之前，暂停应冻结执行。
	close(run1.proceed)
	select {
	case id := <-run1.passedWait:
		t.Fatalf("暂停期间任务 %s 不应越过 Wait", id)
	case <-time.After(100 * time.Millisecond):
	}

	if !s.ResumeTask("a") {
		t.Fatal("ResumeTask 应返回 true")
	}
	if a, ok := bus.ActiveByTask("a"); !ok || a.Paused {
		t.Fatal("ResumeTask 后 Active.Paused 应为 false")
	}
	receiveTask(t, run1.passedWait, 2*time.Second, "a")

	// 结束本次运行，确认门闸被清理。
	close(run1.release)
	waitFor(t, "任务结束", 2*time.Second, func() bool { return s.Status("a") == statusIdle })
	if s.IsPaused("a") {
		t.Fatal("任务结束后门闸应被清理")
	}
	s.mu.Lock()
	cleared := s.tasks["a"].gate == nil
	s.mu.Unlock()
	if !cleared {
		t.Fatal("任务结束后 entry.gate 应置 nil")
	}

	// 第二次运行应拿到全新门闸对象。
	if !s.Enqueue("a") {
		t.Fatal("第二次手动入队失败")
	}
	receivePauseRun(t, runner)
	if !s.PauseTask("a") {
		t.Fatal("第二次运行应能暂停")
	}
	s.mu.Lock()
	gate2 := s.tasks["a"].gate
	s.mu.Unlock()
	if gate2 == nil || gate2 == gate1 {
		t.Fatal("第二次运行应拿到全新门闸对象")
	}
	if !s.IsPaused("a") {
		t.Fatal("第二次暂停后 IsPaused 应为 true")
	}

	// 用 Cancel 收尾：取消优先于暂停，并随结束清理门闸。
	if !s.Cancel("a") {
		t.Fatal("取消运行中任务应返回 true")
	}
	waitFor(t, "任务取消后结束", 2*time.Second, func() bool { return s.Status("a") == statusIdle })
	if s.IsPaused("a") {
		t.Fatal("取消结束后门闸应被清理，避免下次运行继承暂停")
	}
	if a, ok := bus.ActiveByTask("a"); ok && a.Paused {
		t.Fatal("取消结束后 Active.Paused 应为 false")
	}
}

// TestCancelQueuedClearsGate 验证取消排队任务会清理门闸。
func TestCancelQueuedClearsGate(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	s := New(testOptions(store, clock, newChannelRunner()))
	// 不启动循环，直接构造 queued 状态。
	s.mu.Lock()
	s.started = true
	entry := &taskEntry{task: config.Task{ID: "a"}, status: statusQueued}
	s.tasks["a"] = entry
	s.queue = append(s.queue, "a")
	s.mu.Unlock()

	if !s.PauseTask("a") {
		t.Fatal("queued 任务应可暂停")
	}
	if !s.Cancel("a") {
		t.Fatal("取消 queued 任务应返回 true")
	}
	if s.IsPaused("a") {
		t.Fatal("取消后门闸应被清理")
	}
	if entry.gate != nil {
		t.Fatal("取消后 entry.gate 应置 nil")
	}
	if entry.status != statusIdle {
		t.Fatalf("取消后状态应为 idle，得到 %q", entry.status)
	}
}
