package scheduler

import (
	"testing"
	"time"
)

// TestPauseBlocksAutoTriggerAndEnqueue 验证暂停期间不触发、不可手动入队，
// Resume 后已到点的任务立即恢复执行。
func TestPauseBlocksAutoTriggerAndEnqueue(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	runner := newChannelRunner()
	scheduler := New(testOptions(store, clock, runner))

	// 在启动前暂停：首次运行已到点，但不应自动入队。
	scheduler.Pause()
	if !scheduler.Paused() {
		t.Fatal("Pause 后 Paused 应为 true")
	}
	startScheduler(t, scheduler)

	select {
	case id := <-runner.started:
		t.Fatalf("暂停期间任务 %s 不应自动运行", id)
	case <-time.After(150 * time.Millisecond):
	}

	if scheduler.Enqueue("a") {
		t.Fatal("暂停期间 Enqueue 应返回 false")
	}

	scheduler.Resume()
	if scheduler.Paused() {
		t.Fatal("Resume 后 Paused 应为 false")
	}

	receiveTask(t, runner.started, 2*time.Second, "a")
	receiveTask(t, runner.finished, 2*time.Second, "a")
	waitFor(t, "a 运行结束", 2*time.Second, func() bool {
		return scheduler.Status("a") == statusIdle
	})

	// 下一次到点后应自动触发，验证 Resume 不是只恢复了手动入队。
	clock.Advance(time.Hour)
	receiveTask(t, runner.started, 2*time.Second, "a")
	receiveTask(t, runner.finished, 2*time.Second, "a")
	waitFor(t, "a 第二次运行结束", 2*time.Second, func() bool {
		return scheduler.Status("a") == statusIdle
	})
}

// TestPauseDoesNotInterruptRunningTask 验证运行中的任务继续完成，暂停只阻止
// 新的入队；Resume 后手动入队恢复。
func TestPauseDoesNotInterruptRunningTask(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	runner := newGateRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	receiveTask(t, runner.started, 2*time.Second, "a")
	scheduler.Pause()

	if got := scheduler.Status("a"); got != statusRunning {
		t.Fatalf("暂停后运行中任务状态 = %q，期望 running", got)
	}

	close(runner.release)
	waitFor(t, "运行中任务完成", 2*time.Second, func() bool {
		return scheduler.Status("a") == statusIdle
	})

	if scheduler.Enqueue("a") {
		t.Fatal("暂停期间空闲任务也不应能手动入队")
	}

	scheduler.Resume()
	if !scheduler.Enqueue("a") {
		t.Fatal("Resume 后应能手动入队")
	}
	if !scheduler.Cancel("a") {
		t.Fatal("取消排队任务应返回 true")
	}
}
