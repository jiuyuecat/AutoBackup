package full

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/state"
	"autobackup/internal/taskpause"
)

// waitOutcome 承载 Run 在测试中的异步返回。
type waitOutcome struct {
	result Result
	err    error
}

// runWithGate 在后台启动一次带门闸的全量备份，返回结果通道。
func runWithGate(t *testing.T, gate *taskpause.Gate, src, tgt string, bus *state.Bus) <-chan waitOutcome {
	t.Helper()
	ctx := taskpause.WithGate(context.Background(), gate)
	done := make(chan waitOutcome, 1)
	go func() {
		result, err := newTestEngineWithBus(bus).Run(ctx, testTask(src, tgt))
		done <- waitOutcome{result: result, err: err}
	}()
	return done
}

func newTestEngineWithBus(bus *state.Bus) *Engine {
	return New(Options{Bus: bus, Now: func() time.Time { return testTime }})
}

func awaitOutcome(t *testing.T, done <-chan waitOutcome, timeout time.Duration) waitOutcome {
	t.Helper()
	select {
	case out := <-done:
		return out
	case <-time.After(timeout):
		t.Fatal("Run 未在超时时间内返回")
		return waitOutcome{}
	}
}

// TestRunPauseBeforeStartResumeCompletes 验证在 Run 起点暂停时任务原地冻结，
// Resume 后从冻结处继续并完成，产物正确。
func TestRunPauseBeforeStartResumeCompletes(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	writeTestFile(t, filepath.Join(src, "hello.txt"), "pause-resume-data")

	gate := taskpause.New()
	gate.Pause()
	done := runWithGate(t, gate, src, tgt, nil)

	// 暂停期间不得完成、不得产生正式 zip 或 .tmp。
	select {
	case out := <-done:
		t.Fatalf("暂停期间 Run 不应返回: %+v", out)
	case <-time.After(150 * time.Millisecond):
	}
	if names := dirNames(t, tgt); len(names) != 0 {
		t.Fatalf("暂停期间不应有产物: %v", names)
	}

	gate.Resume()
	out := awaitOutcome(t, done, 20*time.Second)
	if out.err != nil {
		t.Fatalf("Resume 后 Run 错误: %v", out.err)
	}
	if out.result.Files != 1 {
		t.Fatalf("文件数 = %d, want 1", out.result.Files)
	}
	entries := readZip(t, out.result.OutputPath)
	entry, ok := entries["hello.txt"]
	if !ok || !bytes.Equal(entry.data, []byte("pause-resume-data")) {
		t.Fatalf("恢复后 zip 内容不符: %+v", entries)
	}
}

// TestRunCancelWhilePaused 验证暂停期间取消优先于门闸：Run 以 ctx.Err()
// 返回，清理路径删除 .tmp，不产生正式 zip。
func TestRunCancelWhilePaused(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	writeTestFile(t, filepath.Join(src, "hello.txt"), "cancel-while-paused")

	gate := taskpause.New()
	gate.Pause()
	ctx, cancel := context.WithCancel(taskpause.WithGate(context.Background(), gate))
	defer cancel()
	done := make(chan waitOutcome, 1)
	go func() {
		result, err := newTestEngineWithBus(nil).Run(ctx, testTask(src, tgt))
		done <- waitOutcome{result: result, err: err}
	}()

	// 确认已经进入暂停阻塞，再取消。
	time.Sleep(50 * time.Millisecond)
	cancel()

	out := awaitOutcome(t, done, 20*time.Second)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("取消暂停任务错误 = %v, want context.Canceled", out.err)
	}
	for _, name := range dirNames(t, tgt) {
		if strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".tmp") {
			t.Fatalf("取消后残留半成品: %s", name)
		}
	}
}

// TestRunPauseMidCompress 验证压缩中途暂停后文件数不再增长、任务不结束，
// Resume 后继续完成。用多个文件确保 Pause 命中后续的门闸检查点。
func TestRunPauseMidCompress(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	for i := 0; i < 12; i++ {
		writeTestBytes(t, filepath.Join(src, "f"+string(rune('a'+i))+".bin"), bytes.Repeat([]byte{byte(i)}, 1<<20))
	}

	bus := state.New(50)
	gate := taskpause.New()
	done := runWithGate(t, gate, src, tgt, bus)

	// 等到压缩已推进至少一个文件，再暂停。
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if active, ok := bus.ActiveByTask("fulltest"); ok && active.FilesDone >= 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	gate.Pause()

	// 暂停后给在途 worker 一点时间走到门闸，再采样文件数；暂停期间不得完成。
	time.Sleep(200 * time.Millisecond)
	select {
	case out := <-done:
		t.Fatalf("暂停期间 Run 不应返回: %+v", out)
	default:
	}
	frozen, _ := bus.ActiveByTask("fulltest")
	time.Sleep(200 * time.Millisecond)
	if after, ok := bus.ActiveByTask("fulltest"); ok && after.FilesDone > frozen.FilesDone {
		t.Fatalf("暂停期间文件数仍在增长: %d -> %d", frozen.FilesDone, after.FilesDone)
	}

	gate.Resume()
	out := awaitOutcome(t, done, 30*time.Second)
	if out.err != nil {
		t.Fatalf("Resume 后 Run 错误: %v", out.err)
	}
	if out.result.Files != 12 {
		t.Fatalf("文件数 = %d, want 12", out.result.Files)
	}
	if _, err := os.Stat(out.result.OutputPath); err != nil {
		t.Fatalf("产物不存在: %v", err)
	}
}
