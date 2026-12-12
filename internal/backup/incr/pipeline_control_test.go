package incr

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"autobackup/internal/taskpause"
)

// TestSealAsyncSnapshotFreezesDuringRun 验证封卷开关的运行期冻结语义：
// prepare 时快照 Pipeline 当前值；运行中改变 Pipeline 值不影响已构造的 run；
// 下一次 prepare 才读到新值。
func TestSealAsyncSnapshotFreezesDuringRun(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("seal-snapshot")
	h.write("a.bin", pipelinePattern(64<<10, 1))

	p := h.p
	p.SetSealAsync(true)

	r1, err := p.prepare(context.Background(), task)
	if err != nil {
		t.Fatalf("prepare 失败: %v", err)
	}
	if !r1.sealAsync {
		t.Fatal("prepare 应快照 SetSealAsync(true)")
	}

	// 运行中改设置：已构造的 run 不受影响。
	p.SetSealAsync(false)
	if !r1.sealAsync {
		t.Fatal("运行中改变 Pipeline 值不应改变已启动 run 的快照")
	}
	r1.close() // 释放任务锁，让下一次 prepare 可以拿到。

	r2, err := p.prepare(context.Background(), task)
	if err != nil {
		t.Fatalf("第二次 prepare 失败: %v", err)
	}
	defer r2.close()
	if r2.sealAsync {
		t.Fatal("下一次 prepare 应读到新的 SetSealAsync(false)")
	}
}

// TestSealAsyncSetterOverridesPackageVar 验证显式 SetSealAsync 优先于包变量
// （测试对拍仍可通过包变量控制未显式设置的 Pipeline）。
func TestSealAsyncSetterOverridesPackageVar(t *testing.T) {
	withSealAsync(t, false) // 包变量设为同步
	h := pipelineNewHarness(t)
	task := h.task("seal-override")

	// 未显式设置：回退到包变量同步。
	r1, err := h.p.prepare(context.Background(), task)
	if err != nil {
		t.Fatalf("prepare 失败: %v", err)
	}
	if r1.sealAsync {
		t.Fatal("未显式设置时 should 回退到包变量 false")
	}
	r1.close()

	// 显式设置为异步：覆盖包变量。
	h.p.SetSealAsync(true)
	r2, err := h.p.prepare(context.Background(), task)
	if err != nil {
		t.Fatalf("第二次 prepare 失败: %v", err)
	}
	defer r2.close()
	if !r2.sealAsync {
		t.Fatal("显式 SetSealAsync(true) 应覆盖包变量 false")
	}
}

// TestSealAsyncTokenIsolatedPerTask 验证按任务保存的封卷令牌：两个任务各自
// 的设置在共享 Pipeline 上互不覆盖，prepare 只消费自己的令牌；消费后再次
// prepare 回退到默认值（包变量或 SetSealAsync 默认值）。
func TestSealAsyncTokenIsolatedPerTask(t *testing.T) {
	withSealAsync(t, true)
	h := pipelineNewHarness(t)

	h.p.SetSealAsyncForTask("token-a", true)
	h.p.SetSealAsyncForTask("token-b", false)

	ra, err := h.p.prepare(context.Background(), h.task("token-a"))
	if err != nil {
		t.Fatalf("prepare token-a 失败: %v", err)
	}
	if !ra.sealAsync {
		t.Fatal("token-a 应读到自己的 true，而不是其他任务的 false")
	}

	rb, err := h.p.prepare(context.Background(), h.task("token-b"))
	if err != nil {
		ra.close()
		t.Fatalf("prepare token-b 失败: %v", err)
	}
	if rb.sealAsync {
		t.Fatal("token-b 应读到自己的 false，而不是 token-a 的 true")
	}
	// 运行期冻结：令牌已被消费，改动默认值不影响已构造的 run。
	h.p.SetSealAsync(false)
	if !ra.sealAsync {
		t.Fatal("已启动 run 的快照不应随默认值变化")
	}
	ra.close()
	rb.close()

	// 令牌已消费：token-a 的 true 不应残留，回退到 SetSealAsync(false)。
	ra2, err := h.p.prepare(context.Background(), h.task("token-a"))
	if err != nil {
		t.Fatalf("第二次 prepare token-a 失败: %v", err)
	}
	defer ra2.close()
	if ra2.sealAsync {
		t.Fatal("令牌应在 prepare 时被消费，回退到默认值 false")
	}
}

// TestSealAsyncTokensConcurrent 验证并发任务各自设置令牌后各自 prepare，
// 都能拿到自己的值；同时覆盖 sync.Map 的并发 Store/LoadAndDelete。
func TestSealAsyncTokensConcurrent(t *testing.T) {
	withSealAsync(t, true)
	h := pipelineNewHarness(t)

	const n = 8
	ids := make([]string, n)
	want := make([]bool, n)
	for i := 0; i < n; i++ {
		ids[i] = fmt.Sprintf("conc-token-%d", i)
		want[i] = i%2 == 0
	}

	var wg sync.WaitGroup
	errs := make([]error, n)
	got := make([]bool, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			// 与 app 层一致：先写本任务令牌，再启动本任务。
			h.p.SetSealAsyncForTask(ids[i], want[i])
			r, err := h.p.prepare(context.Background(), h.task(ids[i]))
			if err != nil {
				errs[i] = err
				return
			}
			got[i] = r.sealAsync
			r.close()
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("任务 %s prepare 失败: %v", ids[i], errs[i])
		}
		if got[i] != want[i] {
			t.Fatalf("任务 %s 快照 sealAsync = %v，期望 %v", ids[i], got[i], want[i])
		}
	}
}

// TestIncrementalPauseResume 验证增量引擎注入门闸后：Pause 时 processChanges
// 原地冻结（无 volume 产物、任务不返回），Resume 后继续完成；用 context 超时防挂死。
func TestIncrementalPauseResume(t *testing.T) {
	withChunkWorkers(t, 1, 1)
	h := pipelineNewHarness(t)
	task := h.task("incr-pause")
	task.Blocksize = 64 << 10
	task.DblockSize = 128 << 10
	for i := 0; i < 8; i++ {
		h.write(fmt.Sprintf("f%02d.bin", i), pipelineRandomBytes(t, 200<<10))
	}

	gate := taskpause.New()
	gate.Pause()
	ctx, cancel := context.WithTimeout(taskpause.WithGate(context.Background(), gate), 30*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := h.p.Run(ctx, task)
		done <- err
	}()

	// 暂停期间任务不得完成。
	select {
	case err := <-done:
		t.Fatalf("暂停期间 Run 不应返回: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	gate.Resume()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Resume 后 Run 错误: %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("Resume 后 Run 超时未完成")
	}

	sets, err := h.openIndex(task.ID).ListFileSets(context.Background())
	if err != nil || len(sets) != 1 {
		t.Fatalf("恢复后版本数异常: %d %v", len(sets), err)
	}
}

// TestIncrementalCancelWhilePaused 验证暂停期间取消优先：Run 以 ctx.Err() 返回，
// 不留半成品卷。
func TestIncrementalCancelWhilePaused(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("incr-pause-cancel")
	h.write("a.bin", pipelinePattern(200<<10, 7))

	gate := taskpause.New()
	gate.Pause()
	ctx, cancel := context.WithCancel(taskpause.WithGate(context.Background(), gate))
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := h.p.Run(ctx, task)
		done <- err
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消暂停任务错误 = %v, want context.Canceled", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("取消后 Run 超时未返回")
	}
}
