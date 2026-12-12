package repairjob

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/repair"
	"autobackup/internal/config"
	"autobackup/internal/state"
)

const repairjobTestTimeout = 5 * time.Second

type repairjobHarness struct {
	t       *testing.T
	dataDir string
	store   *config.Store
	bus     *state.Bus
}

func newRepairjobHarness(t *testing.T) *repairjobHarness {
	t.Helper()
	root := t.TempDir()
	h := &repairjobHarness{t: t, dataDir: filepath.Join(root, "data"), bus: state.New(0)}
	store, err := config.Open(filepath.Join(h.dataDir, "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	h.store = store
	t.Cleanup(func() { _ = store.Close() })
	return h
}

func (h *repairjobHarness) task(id, taskType string) config.Task {
	h.t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	task := config.Task{
		ID:               id,
		Name:             id,
		Type:             taskType,
		Enabled:          false,
		SourcePath:       h.dataDir,
		TargetPath:       filepath.Join(h.dataDir, "backup"),
		Schedule:         "23:59",
		ScheduleDays:     "all",
		CompressionLevel: 6,
		Blocksize:        1 << 20,
		DblockSize:       8 << 20,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := h.store.CreateTask(context.Background(), &task); err != nil {
		h.t.Fatalf("创建测试任务失败: %v", err)
	}
	return task
}

func (h *repairjobHarness) manager(run RunFunc) *Manager {
	h.t.Helper()
	if run == nil {
		run = func(context.Context, repair.Options) (repair.Report, error) {
			return repair.Report{}, errors.New("测试未注入修复引擎")
		}
	}
	return New(Options{DataDir: h.dataDir, Store: h.store, Bus: h.bus, Run: run})
}

func startRepairjobManager(t *testing.T, m *Manager) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := m.Start(ctx); err != nil {
		cancel()
		t.Fatalf("启动校验/修复管理器失败: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		m.Wait()
	})
}

func waitRepairjob(t *testing.T, m *Manager, id string) *Job {
	t.Helper()
	deadline := time.Now().Add(repairjobTestTimeout)
	for {
		job, ok := m.Get(id)
		if !ok {
			t.Fatalf("作业 %s 不存在", id)
		}
		if terminal(job.Status) {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待作业 %s 结束超时，当前状态 %s（%s）", id, job.Status, job.Error)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSubmitValidatesTaskAndRejectsDuplicate 覆盖非增量拒绝、默认模式与重复提交。
func TestSubmitValidatesTaskAndRejectsDuplicate(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("full-task", config.TaskTypeFull)
	h.task("inc-task", config.TaskTypeIncremental)

	started := make(chan struct{}, 1)
	m := h.manager(func(ctx context.Context, _ repair.Options) (repair.Report, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return repair.Report{}, ctx.Err()
	})
	startRepairjobManager(t, m)

	if _, err := m.Submit("full-task", ModeRepair); !errors.Is(err, ErrUnsupportedTask) {
		t.Fatalf("全量任务提交错误 = %v，期望 ErrUnsupportedTask", err)
	}

	job, err := m.Submit("inc-task", "")
	if err != nil {
		t.Fatalf("提交增量任务失败: %v", err)
	}
	if job.Mode != ModeRepair {
		t.Errorf("空模式未按 repair 处理，实际 %q", job.Mode)
	}

	select {
	case <-started:
	case <-time.After(repairjobTestTimeout):
		t.Fatal("等待修复引擎启动超时")
	}

	if _, err := m.Submit("inc-task", ModeVerify); !errors.Is(err, ErrDuplicateJob) {
		t.Fatalf("重复提交错误 = %v，期望 ErrDuplicateJob", err)
	}

	if !m.Cancel(job.ID) {
		t.Fatal("取消运行中作业失败")
	}
	done := waitRepairjob(t, m, job.ID)
	if done.Status != StatusCancelled {
		t.Errorf("取消后状态 = %s，期望 cancelled", done.Status)
	}

	// 终态作业不再阻止同一任务重新提交。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m2 := h.manager(func(context.Context, repair.Options) (repair.Report, error) {
		return repair.Report{}, nil
	})
	if err := m2.Start(ctx); err != nil {
		t.Fatalf("启动第二个管理器失败: %v", err)
	}
	job2, err := m2.Submit("inc-task", ModeVerify)
	if err != nil {
		t.Fatalf("终态后重新提交失败: %v", err)
	}
	waitRepairjob(t, m2, job2.ID)
	cancel()
	m2.Wait()
}

// TestJobSuccessCopiesProgressAndReport 验证进度、报告、警告和最终计数。
func TestJobSuccessCopiesProgressAndReport(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)

	type captured struct {
		indexPath  string
		verifyOnly bool
	}
	got := make(chan captured, 1)
	m := h.manager(func(_ context.Context, opts repair.Options) (repair.Report, error) {
		got <- captured{indexPath: opts.IndexPath, verifyOnly: opts.VerifyOnly}
		opts.Progress(repair.Progress{
			Phase:           "verifying",
			VolumesTotal:    5,
			VolumesChecked:  3,
			BadVolumes:      1,
			BlocksTotal:     20,
			BlocksChecked:   12,
			BlocksRecovered: 2,
			CurrentVolume:   "dblock-0001.zip",
		})
		return repair.Report{
			Mode:            repair.ModeRepair,
			VolumesChecked:  5,
			BadVolumes:      []repair.BadVolume{{Name: "dblock-0001.zip", Problem: "hash"}},
			Warnings:        []string{"块哈希不一致"},
			RecoveredBlocks: 2,
		}, nil
	})
	startRepairjobManager(t, m)

	job, err := m.Submit("inc-task", ModeRepair)
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	finished := waitRepairjob(t, m, job.ID)

	select {
	case c := <-got:
		want := filepath.Join(h.dataDir, "index", "inc-task.db")
		if c.indexPath != want {
			t.Errorf("IndexPath = %q，期望 %q", c.indexPath, want)
		}
		if c.verifyOnly {
			t.Error("repair 模式不应设置 VerifyOnly")
		}
	default:
		t.Fatal("未捕获引擎参数")
	}

	if finished.Status != StatusDone {
		t.Fatalf("状态 = %s，期望 done（%s）", finished.Status, finished.Error)
	}
	if finished.VolumesChecked != 5 || finished.BadVolumes != 1 ||
		finished.BlocksRecovered != 2 || finished.CurrentVolume != "dblock-0001.zip" {
		t.Errorf("最终进度未同步: %+v", finished)
	}
	if finished.Report == nil {
		t.Fatal("完成作业缺少报告")
	}
	if finished.Report.RecoveredBlocks != 2 || len(finished.Report.BadVolumes) != 1 {
		t.Errorf("报告内容不匹配: %+v", finished.Report)
	}
	if len(finished.Warnings) != 1 || finished.Warnings[0] != "块哈希不一致" {
		t.Errorf("警告未复制: %v", finished.Warnings)
	}
}

// TestJobReportErrorsBecomeErrorStatus 验证报告中的错误把作业置为 error 但仍保留报告。
func TestJobReportErrorsBecomeErrorStatus(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)

	m := h.manager(func(context.Context, repair.Options) (repair.Report, error) {
		return repair.Report{
			Mode:     repair.ModeRepair,
			Warnings: []string{"索引库版本不一致"},
			Errors:   []string{"存在无法恢复的块", "第二个错误"},
		}, nil
	})
	startRepairjobManager(t, m)

	job, err := m.Submit("inc-task", ModeRepair)
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	finished := waitRepairjob(t, m, job.ID)
	if finished.Status != StatusError {
		t.Fatalf("状态 = %s，期望 error", finished.Status)
	}
	if finished.Error != "存在无法恢复的块" {
		t.Errorf("error = %q，期望首条报告错误", finished.Error)
	}
	if finished.Report == nil || len(finished.Report.Errors) != 2 {
		t.Errorf("报告未保留: %+v", finished.Report)
	}
	if len(finished.Warnings) != 1 {
		t.Errorf("警告数量 = %d，期望 1", len(finished.Warnings))
	}
}

// TestCancelQueuedAndRunningJobs 验证串行队列与取消语义。
func TestCancelQueuedAndRunningJobs(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("task-a", config.TaskTypeIncremental)
	h.task("task-b", config.TaskTypeIncremental)

	started := make(chan string, 2)
	m := h.manager(func(ctx context.Context, opts repair.Options) (repair.Report, error) {
		started <- opts.Task.ID
		<-ctx.Done()
		return repair.Report{}, ctx.Err()
	})
	startRepairjobManager(t, m)

	first, err := m.Submit("task-a", ModeVerify)
	if err != nil {
		t.Fatalf("提交第一个作业失败: %v", err)
	}
	select {
	case id := <-started:
		if id != "task-a" {
			t.Fatalf("先启动的任务 = %s，期望 task-a", id)
		}
	case <-time.After(repairjobTestTimeout):
		t.Fatal("等待第一个作业启动超时")
	}

	second, err := m.Submit("task-b", ModeRepair)
	if err != nil {
		t.Fatalf("提交第二个作业失败: %v", err)
	}
	if second.Status != StatusQueued {
		t.Errorf("第二个作业状态 = %s，期望 queued", second.Status)
	}

	if !m.Cancel(second.ID) {
		t.Fatal("取消排队作业失败")
	}
	queuedDone, ok := m.Get(second.ID)
	if !ok || queuedDone.Status != StatusCancelled {
		t.Fatalf("排队作业取消后 = %+v", queuedDone)
	}

	if !m.Cancel(first.ID) {
		t.Fatal("取消运行中作业失败")
	}
	firstDone := waitRepairjob(t, m, first.ID)
	if firstDone.Status != StatusCancelled {
		t.Errorf("运行中作业取消后状态 = %s", firstDone.Status)
	}

	if m.Cancel("missing") {
		t.Error("取消不存在的作业应返回 false")
	}
	if _, ok := m.Get("missing"); ok {
		t.Error("Get 不存在的作业应返回 false")
	}
}

// TestTrimKeepsRecentJobs 验证内存作业上限只淘汰已结束作业。
func TestTrimKeepsRecentJobs(t *testing.T) {
	m := New(Options{DataDir: "x"})
	for i := 0; i < maxJobs+5; i++ {
		id := fmt.Sprintf("job-%03d", i)
		m.jobs[id] = &jobEntry{job: Job{ID: id, TaskID: "task", Status: StatusDone}, done: make(chan struct{})}
		m.order = append(m.order, id)
	}
	oldestID := m.order[0]
	newestID := m.order[len(m.order)-1]

	m.mu.Lock()
	m.trimLocked()
	m.mu.Unlock()

	if len(m.order) != maxJobs {
		t.Fatalf("作业数 = %d，期望 %d", len(m.order), maxJobs)
	}
	if _, ok := m.jobs[oldestID]; ok {
		t.Errorf("最旧作业 %s 未被淘汰", oldestID)
	}
	if _, ok := m.jobs[newestID]; !ok {
		t.Errorf("最新作业 %s 被误删", newestID)
	}
}

// TestSubmitRejectsWhenRestoreActive 验证同任务有恢复/导出作业时提交直接
// 返回冲突，而不是先入队后失败。
func TestSubmitRejectsWhenRestoreActive(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)
	m := New(Options{
		DataDir: h.dataDir,
		Store:   h.store,
		Run: func(context.Context, repair.Options) (repair.Report, error) {
			return repair.Report{}, nil
		},
		RestoreActive: func(taskID string) bool { return taskID == "inc-task" },
	})
	startRepairjobManager(t, m)

	if _, err := m.Submit("inc-task", ModeVerify); !errors.Is(err, ErrRestoreJobActive) {
		t.Fatalf("提交错误 = %v，期望 ErrRestoreJobActive", err)
	} else if !errors.Is(err, ErrTaskBusy) {
		t.Fatalf("提交错误 %v 应同时匹配 ErrTaskBusy 以映射 409", err)
	}
	if _, ok := m.Get("missing"); ok {
		t.Fatal("冲突提交不应创建作业")
	}
}

// TestPublishOutcomeToBus 验证维护作业结束时把警告、摘要与计数写入 Bus。
func TestPublishOutcomeToBus(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)
	m := h.manager(func(context.Context, repair.Options) (repair.Report, error) {
		return repair.Report{
			Warnings: []string{"w1", "w1"},
			Errors:   []string{"bad volume"},
		}, nil
	})
	startRepairjobManager(t, m)

	job, err := m.Submit("inc-task", ModeVerify)
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	done := waitRepairjob(t, m, job.ID)
	if done.Status != StatusError {
		t.Fatalf("作业状态 = %s, 期望 error", done.Status)
	}

	snap := h.bus.Snapshot()
	// warning_count = 1 条 warn + 1 条 error 摘要（作业失败，errorCount=1）。
	if snap.WarningCount != 2 || snap.ErrorCount != 1 {
		t.Fatalf("Bus 计数 = %d/%d, 期望 1/2", snap.ErrorCount, snap.WarningCount)
	}
	if len(snap.Warnings) != 1 || snap.Warnings[0] != "[修复] w1" {
		t.Fatalf("Bus warnings = %v（摘要不应进入 warnings）", snap.Warnings)
	}
	if len(snap.Notices) != 2 || snap.Notices[1].Text != snap.Message || snap.Notices[1].Level != "error" {
		t.Fatalf("Bus notices = %+v", snap.Notices)
	}
	if !strings.Contains(snap.Message, "失败") || !strings.Contains(snap.Message, "bad volume") {
		t.Fatalf("Bus message = %q", snap.Message)
	}
}

// TestPublishOutcomeSimplifiesWarningText 验证右下角通知里的英文重复路径被
// 折叠为一句中文短因；业务警告保持原文；两者都带 [修复] 前缀。
func TestPublishOutcomeSimplifiesWarningText(t *testing.T) {
	const raw = `读取源文件 world/session.lock 失败: 读取文件 D:\plot\world\session.lock 失败: read D:\plot\world\session.lock: The process cannot access the file because another process has locked a portion of the file.`
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)
	m := h.manager(func(context.Context, repair.Options) (repair.Report, error) {
		return repair.Report{
			Warnings: []string{raw, "仅校验模式：没有修改任何卷或索引库"},
		}, nil
	})
	startRepairjobManager(t, m)

	job, err := m.Submit("inc-task", ModeVerify)
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	waitRepairjob(t, m, job.ID)

	// finish 先在锁内写终态、解锁后才 publishOutcome 写 Bus，waitRepairjob
	// 看到终态时通知可能尚未写入；轮询等待三条通知（两条警告 + 一条摘要）到齐。
	deadline := time.Now().Add(repairjobTestTimeout)
	var snap state.Snapshot
	for {
		snap = h.bus.Snapshot()
		if len(snap.Notices) >= 3 {
			break
		}
		if time.Now().After(deadline) {
			break // 超时仍断言，让失败信息显示实际 notices
		}
		time.Sleep(5 * time.Millisecond)
	}
	want := []string{
		"[修复] 跳过 session.lock：文件被其他程序占用",
		"[修复] 仅校验模式：没有修改任何卷或索引库",
	}
	if len(snap.Warnings) != len(want) {
		t.Fatalf("Bus warnings = %v，期望 %v（摘要不入 warnings）", snap.Warnings, want)
	}
	for i := range want {
		if snap.Warnings[i] != want[i] {
			t.Errorf("warning[%d] = %q, want %q", i, snap.Warnings[i], want[i])
		}
	}
	// 结束摘要作为 info 通知进入 notices（最后一条），仅校验前缀即可。
	if len(snap.Notices) != len(want)+1 {
		t.Fatalf("Bus notices = %+v，期望 %v 加一条结束摘要", snap.Notices, want)
	}
	if last := snap.Notices[len(snap.Notices)-1]; !strings.Contains(last.Text, "完成") || last.Level != "info" {
		t.Errorf("摘要应作为 info 进入通知列表: %+v", last)
	}

	// job.Warnings 与 Report.Warnings 是排障历史，应保留原始完整文案。
	done, _ := m.Get(job.ID)
	if len(done.Warnings) != 2 || done.Warnings[0] != raw {
		t.Errorf("作业历史警告应保留原文: %v", done.Warnings)
	}
}

// TestReuseVerifyPlanForwarded 验证复用意图只由 SubmitRequest 显式开启时
// 才传给 repair 引擎；不传字段时保持原有全量扫描行为（API 向后兼容）。
func TestReuseVerifyPlanForwarded(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)
	got := make(chan bool, 2)
	m := h.manager(func(_ context.Context, opts repair.Options) (repair.Report, error) {
		got <- opts.ReuseVerifyPlan
		return repair.Report{}, nil
	})
	startRepairjobManager(t, m)

	job1, err := m.Submit("inc-task", ModeRepair)
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	waitRepairjob(t, m, job1.ID)
	if used := <-got; used {
		t.Fatal("未声明复用时不应启用 ReuseVerifyPlan")
	}

	// 同一任务需等待前一个作业结束（done 后允许再次提交）。
	job2, err := m.SubmitRequest(SubmitRequest{
		TaskID: "inc-task", Mode: ModeRepair, ReuseVerifyPlan: true,
	})
	if err != nil {
		t.Fatalf("提交复用作业失败: %v", err)
	}
	waitRepairjob(t, m, job2.ID)
	if used := <-got; !used {
		t.Fatal("SubmitRequest.ReuseVerifyPlan 未传给 repair 引擎")
	}

	// verify 模式即使带上意图也不生效。
	job3, err := m.SubmitRequest(SubmitRequest{
		TaskID: "inc-task", Mode: ModeVerify, ReuseVerifyPlan: true,
	})
	if err != nil {
		t.Fatalf("提交 verify 失败: %v", err)
	}
	waitRepairjob(t, m, job3.ID)
	if used := <-got; used {
		t.Fatal("verify 模式不应启用 ReuseVerifyPlan")
	}
}

// ---------- 空闲状态与结束通知 ----------

// TestBusyReflectsQueuedJobs 验证未启动 worker 时排队作业算忙，取消后回到空闲。
func TestBusyReflectsQueuedJobs(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)

	m := h.manager(nil)
	if m.Busy() {
		t.Fatal("没有作业时不应视为忙")
	}
	job, err := m.Submit("inc-task", ModeVerify)
	if err != nil {
		t.Fatalf("提交作业失败: %v", err)
	}
	if !m.Busy() {
		t.Fatal("排队中的维护作业应视为忙")
	}
	if !m.Cancel(job.ID) {
		t.Fatal("取消排队作业失败")
	}
	if m.Busy() {
		t.Fatal("取消后应回到空闲")
	}
}

// TestIdleNotifyAfterFinish 验证作业结束时回调被调用，且回调时管理器已空闲。
func TestIdleNotifyAfterFinish(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)

	m := h.manager(func(context.Context, repair.Options) (repair.Report, error) {
		return repair.Report{}, nil
	})
	notified := make(chan bool, 4)
	m.SetIdleNotify(func() {
		select {
		case notified <- m.Busy():
		default:
		}
	})
	startRepairjobManager(t, m)

	job, err := m.Submit("inc-task", ModeVerify)
	if err != nil {
		t.Fatalf("提交作业失败: %v", err)
	}
	waitRepairjob(t, m, job.ID)
	select {
	case busy := <-notified:
		if busy {
			t.Fatal("结束通知发出时管理器应已空闲")
		}
	case <-time.After(repairjobTestTimeout):
		t.Fatal("作业结束后应发出空闲通知")
	}
}
