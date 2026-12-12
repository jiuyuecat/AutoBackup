package restorejob

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"autobackup/internal/backup/restorecommon"
	"autobackup/internal/config"
	"autobackup/internal/state"
	"autobackup/internal/taskpause"
)

// TestPauseTaskStates 直接构造内存作业表，验证 PauseTask/ResumeTask/IsPaused
// 在各状态下的返回语义与 bus 标志（无需启动 worker，避免异步干扰）。
func TestPauseTaskStates(t *testing.T) {
	bus := state.New(0)
	m := New(Options{Bus: bus, DataDir: "d", Store: &config.Store{}})
	entry := &jobEntry{job: Job{ID: "j", TaskID: "task", Status: StatusQueued}}
	m.jobs["j"] = entry

	if !m.PauseTask("j") {
		t.Fatal("queued 作业应可暂停")
	}
	if !m.IsPaused("j") {
		t.Fatal("PauseTask 后 IsPaused 应为 true")
	}
	if !m.PauseTask("j") {
		t.Fatal("重复 PauseTask 应幂等返回 true")
	}
	if a, ok := bus.ActiveByTask("task"); !ok || !a.Paused {
		t.Fatal("PauseTask 后 Active.Paused 应为 true")
	}
	if !m.ResumeTask("j") {
		t.Fatal("ResumeTask 应返回 true")
	}
	if m.IsPaused("j") {
		t.Fatal("ResumeTask 后 IsPaused 应为 false")
	}
	if m.ResumeTask("j") {
		t.Fatal("未暂停时 ResumeTask 应返回 false")
	}
	// 运行中作业同样可暂停（恢复/导出与备份共用 task_id 门闸语义）。
	entry.job.Status = StatusRunning
	if !m.PauseTask("j") {
		t.Fatal("running 作业应可暂停")
	}
	if !m.ResumeTask("j") {
		t.Fatal("running 作业暂停后应可恢复")
	}
	// 未知作业与终态作业不能暂停/恢复。
	if m.PauseTask("missing") || m.ResumeTask("missing") {
		t.Fatal("未知作业不应可暂停/恢复")
	}
	entry.job.Status = StatusDone
	if m.PauseTask("j") {
		t.Fatal("done 作业不应可暂停")
	}
}

// TestPauseResumeFreezesRestore 验证排队作业暂停后派发即冻结：进度不动、作业
// 不结束；Resume 后从冻结处继续完成，终态门闸被清理。
func TestPauseResumeFreezesRestore(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	version := task.ID + "_20261208_030000.zip"
	restorejobWriteZip(t, filepath.Join(h.backupDir, version), map[string][]byte{
		"a.txt": []byte("alpha"),
		"b.txt": []byte("bravo"),
	})

	m := h.manager(Options{})
	// 尚未启动 worker：作业停在 queued，此时暂停会懒创建门闸并写入占位 Active。
	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore")})
	if err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}
	if !m.PauseTask(job.ID) {
		t.Fatal("排队作业应可暂停")
	}
	if !m.IsPaused(job.ID) {
		t.Fatal("暂停后 IsPaused 应为 true")
	}
	if a, ok := h.bus.ActiveByTask(task.ID); !ok || !a.Paused {
		t.Fatal("暂停后 Active.Paused 应为 true")
	}

	restorejobStartManager(t, m)
	// 门闸在派发前已暂停，worker 必然冻结在引擎的第一个 Wait 检查点。
	time.Sleep(200 * time.Millisecond)
	frozen, _ := m.Get(job.ID)
	if frozen.Status != StatusRunning {
		t.Fatalf("冻结期间作业状态 = %s，期望 running", frozen.Status)
	}
	if frozen.FilesDone != 0 {
		t.Fatalf("冻结期间不应恢复文件，FilesDone = %d", frozen.FilesDone)
	}

	if !m.ResumeTask(job.ID) {
		t.Fatal("ResumeTask 应返回 true")
	}
	if a, ok := h.bus.ActiveByTask(task.ID); ok && a.Paused {
		t.Fatal("ResumeTask 后 Active.Paused 应为 false")
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("resume 后作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if done.Restored != 2 {
		t.Fatalf("恢复文件数 = %d，期望 2", done.Restored)
	}
	if m.IsPaused(job.ID) {
		t.Fatal("终态后 IsPaused 应为 false")
	}
	m.mu.Lock()
	gateNil := m.jobs[job.ID].gate == nil
	m.mu.Unlock()
	if !gateNil {
		t.Fatal("终态后 entry.gate 应被清理")
	}
}

// TestCancelWhilePaused 验证暂停中取消优先于门闸：作业以 cancelled 退出，
// 目标目录无 .tmp 残留，门闸与暂停标志均被清理。
func TestCancelWhilePaused(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	version := task.ID + "_20261208_030000.zip"
	restorejobWriteZip(t, filepath.Join(h.backupDir, version), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	m := h.manager(Options{})
	target := filepath.Join(h.root, "restore")
	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: target})
	if err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}
	if !m.PauseTask(job.ID) {
		t.Fatal("排队作业应可暂停")
	}
	restorejobStartManager(t, m)
	time.Sleep(150 * time.Millisecond)
	if !m.Cancel(job.ID) {
		t.Fatal("取消运行中作业应返回 true")
	}

	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusCancelled {
		t.Fatalf("取消后状态 = %s，期望 cancelled（错误 %s）", done.Status, done.Error)
	}
	if m.IsPaused(job.ID) {
		t.Fatal("取消后门闸应被清理")
	}
	if a, ok := h.bus.ActiveByTask(task.ID); ok && a.Paused {
		t.Fatal("取消后 Active.Paused 应为 false")
	}
	// 冻结在引擎入口，未创建任何临时文件/产物。
	entries, err := os.ReadDir(target)
	if err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("读取目标目录失败: %v", err)
		}
		return
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Fatalf("取消后残留临时文件: %s", e.Name())
		}
	}
}

// TestCancelQueuedPausedClearsGate 验证排队作业暂停后取消：门闸被清理且不会
// 残留仅由 SetActivePaused 追加的占位 Active 记录。
func TestCancelQueuedPausedClearsGate(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	version := task.ID + "_20261208_030000.zip"
	restorejobWriteZip(t, filepath.Join(h.backupDir, version), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	// 不启动 worker：两个作业都停留在 queued。
	m := h.manager(Options{})
	first, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore-first")})
	if err != nil {
		t.Fatalf("提交第一个作业失败: %v", err)
	}
	second, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore-second")})
	if err != nil {
		t.Fatalf("提交第二个作业失败: %v", err)
	}
	if !m.PauseTask(second.ID) {
		t.Fatal("第二个作业应可暂停")
	}
	if !m.Cancel(second.ID) {
		t.Fatal("取消排队作业应返回 true")
	}
	if m.IsPaused(second.ID) {
		t.Fatal("取消后门闸应被清理")
	}
	m.mu.Lock()
	gateNil := m.jobs[second.ID].gate == nil
	m.mu.Unlock()
	if !gateNil {
		t.Fatal("取消后 entry.gate 应置 nil")
	}
	// first 仍是 queued（未暂停），占位记录只属于被取消的 second 任务 ID；
	// 两者 TaskID 相同，ClearActivePaused 不应误伤仍需运行作业的状态。
	if got, _ := m.Get(first.ID); got.Status != StatusQueued {
		t.Fatalf("第一个作业应仍在排队，实际 %s", got.Status)
	}

	restorejobStartManager(t, m)
	if done := restorejobWaitJob(t, m, first.ID); done.Status != StatusDone {
		t.Fatalf("第一个作业状态 = %s，错误 %s", done.Status, done.Error)
	}
}

// TestShutdownClearsGate 验证生命周期结束时，排队作业的门闸也被清理。
func TestShutdownClearsGate(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	version := task.ID + "_20261208_030000.zip"
	restorejobWriteZip(t, filepath.Join(h.backupDir, version), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	m := h.manager(Options{})
	ctx, cancel := context.WithCancel(context.Background())
	if err := m.Start(ctx); err != nil {
		cancel()
		t.Fatalf("启动管理器失败: %v", err)
	}
	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore")})
	if err != nil {
		cancel()
		m.Wait()
		t.Fatalf("Submit 失败: %v", err)
	}
	if !m.PauseTask(job.ID) {
		cancel()
		m.Wait()
		t.Fatal("排队作业应可暂停")
	}
	cancel()
	m.Wait()
	if m.IsPaused(job.ID) {
		t.Fatal("shutdown 后门闸应被清理")
	}
	m.mu.Lock()
	gateNil := m.jobs[job.ID].gate == nil
	m.mu.Unlock()
	if !gateNil {
		t.Fatal("shutdown 后 entry.gate 应置 nil")
	}
	if a, ok := h.bus.ActiveByTask(task.ID); ok && a.Paused {
		t.Fatal("shutdown 后 Active.Paused 应为 false")
	}
}

// TestContextReaderFreezeAndCancel 验证全量恢复大文件读取路径上的门闸：暂停
// 时读取阻塞，取消后 Read 立即返回 ctx.Err()（取消优先于暂停）。
func TestContextReaderFreezeAndCancel(t *testing.T) {
	gate := taskpause.New()
	gate.Pause()
	ctx, cancel := context.WithCancel(taskpause.WithGate(context.Background(), gate))
	defer cancel()

	reader := restorecommon.NewContextReader(ctx, bytes.NewReader(bytes.Repeat([]byte("x"), 4096)))
	buf := make([]byte, 1024)
	done := make(chan error, 1)
	go func() {
		_, err := reader.Read(buf)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("暂停期间 Read 不应返回: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("取消后 Read 错误 = %v，期望 context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后 Read 未返回")
	}
}
