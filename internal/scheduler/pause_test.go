package scheduler

import (
	"testing"
	"time"
)

// TestPauseOwnersAreIndependent 验证多个 owner 的暂停引用互相独立：
// 任一 owner 持有时保持暂停，只有最后一个释放后才恢复；重复获取幂等。
func TestPauseOwnersAreIndependent(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	scheduler := New(testOptions(newTestStore(t), clock, newChannelRunner()))

	if scheduler.Paused() {
		t.Fatal("初始状态不应暂停")
	}

	scheduler.AcquirePause("repair")
	if !scheduler.Paused() {
		t.Fatal("repair 获取暂停后 Paused 应为 true")
	}
	scheduler.AcquirePause("repair")
	if !scheduler.Paused() {
		t.Fatal("重复获取同一 owner 不应改变暂停状态")
	}

	scheduler.AcquirePause("restore")
	scheduler.ReleasePause("repair")
	if !scheduler.Paused() {
		t.Fatal("restore 仍持有暂停时 Paused 应为 true")
	}

	scheduler.ReleasePause("unknown")
	if !scheduler.Paused() {
		t.Fatal("释放未持有的 owner 不应影响其他暂停引用")
	}

	scheduler.ReleasePause("restore")
	if scheduler.Paused() {
		t.Fatal("最后一个 owner 释放后 Paused 应为 false")
	}
	scheduler.ReleasePause("repair")
	if scheduler.Paused() {
		t.Fatal("重复释放不应改变暂停状态")
	}
}

// TestManualOwnerPauseRelease 验证按 owner 释放暂停不会提前恢复其他 owner。
func TestPauseResumeManualOwner(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	scheduler := New(testOptions(newTestStore(t), clock, newChannelRunner()))

	scheduler.AcquirePause("manual")
	if !scheduler.Paused() {
		t.Fatal("AcquirePause(manual) 后 Paused 应为 true")
	}
	scheduler.AcquirePause("manual")
	scheduler.AcquirePause("restore")
	scheduler.ReleasePause("manual")
	if !scheduler.Paused() {
		t.Fatal("ReleasePause(manual) 只应释放 manual 引用，restore 仍持有暂停")
	}
	scheduler.ReleasePause("restore")
	if scheduler.Paused() {
		t.Fatal("restore 释放后 Paused 应为 false")
	}

	// 未持有时 ReleasePause(manual) 是空操作。
	scheduler.ReleasePause("manual")
	if scheduler.Paused() {
		t.Fatal("空 ReleasePause(manual) 不应改变暂停状态")
	}
}

// TestPauseBlocksAutoTriggerAndEnqueue 验证暂停期间不触发、不可手动入队，
// 释放 owner 后已到点的任务立即恢复执行。
func TestPauseBlocksAutoTriggerAndEnqueue(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	runner := newChannelRunner()
	scheduler := New(testOptions(store, clock, runner))

	// 在启动前暂停：首次运行已到点，但不应自动入队。
	scheduler.AcquirePause("manual")
	if !scheduler.Paused() {
		t.Fatal("AcquirePause(manual) 后 Paused 应为 true")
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

	scheduler.ReleasePause("manual")
	if scheduler.Paused() {
		t.Fatal("ReleasePause(manual) 后 Paused 应为 false")
	}

	receiveTask(t, runner.started, 2*time.Second, "a")
	receiveTask(t, runner.finished, 2*time.Second, "a")
	waitFor(t, "a 运行结束", 2*time.Second, func() bool {
		return scheduler.Status("a") == statusIdle
	})

	// 下一次到点后应自动触发，验证恢复暂停后任务继续按调度运行。
	clock.Advance(time.Hour)
	receiveTask(t, runner.started, 2*time.Second, "a")
	receiveTask(t, runner.finished, 2*time.Second, "a")
	waitFor(t, "a 第二次运行结束", 2*time.Second, func() bool {
		return scheduler.Status("a") == statusIdle
	})
}

// TestPauseDoesNotInterruptRunningTask 验证运行中的任务继续完成，暂停只阻止
// 新的入队；释放 owner 后手动入队恢复。
func TestPauseDoesNotInterruptRunningTask(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	runner := newGateRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	receiveTask(t, runner.started, 2*time.Second, "a")
	scheduler.AcquirePause("manual")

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

	scheduler.ReleasePause("manual")
	if !scheduler.Enqueue("a") {
		t.Fatal("ReleasePause(manual) 后应能手动入队")
	}
	if !scheduler.Cancel("a") {
		t.Fatal("取消排队任务应返回 true")
	}
}
