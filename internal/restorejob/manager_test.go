package restorejob

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/repair"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/repairjob"
	"autobackup/internal/scheduler"
	"autobackup/internal/state"
)

const restorejobTestTimeout = 5 * time.Second

// restorejobHarness 把数据目录、应用数据库与备份目标集中到临时目录。
type restorejobHarness struct {
	t         *testing.T
	root      string
	dataDir   string
	backupDir string
	store     *config.Store
	bus       *state.Bus
}

func restorejobNewHarness(t *testing.T) *restorejobHarness {
	t.Helper()
	root := t.TempDir()
	h := &restorejobHarness{
		t:         t,
		root:      root,
		dataDir:   filepath.Join(root, "data"),
		backupDir: filepath.Join(root, "backup"),
		bus:       state.New(0),
	}
	if err := os.MkdirAll(h.backupDir, 0o755); err != nil {
		t.Fatalf("创建备份目录失败: %v", err)
	}
	store, err := config.Open(filepath.Join(h.dataDir, "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	h.store = store
	t.Cleanup(func() { _ = store.Close() })
	return h
}

func (h *restorejobHarness) task(mutate func(*config.Task)) config.Task {
	h.t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	task := config.Task{
		ID:               "task",
		Name:             "task",
		Type:             config.TaskTypeFull,
		Enabled:          false,
		SourcePath:       h.root,
		TargetPath:       h.backupDir,
		Schedule:         "23:59",
		ScheduleDays:     "all",
		CompressionLevel: 6,
		Blocksize:        1 << 20,
		DblockSize:       8 << 20,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if mutate != nil {
		mutate(&task)
	}
	if err := h.store.CreateTask(context.Background(), &task); err != nil {
		h.t.Fatalf("创建测试任务失败: %v", err)
	}
	return task
}

func (h *restorejobHarness) manager(opts Options) *Manager {
	h.t.Helper()
	if opts.DataDir == "" {
		opts.DataDir = h.dataDir
	}
	if opts.Store == nil {
		opts.Store = h.store
	}
	if opts.Bus == nil {
		opts.Bus = h.bus
	}
	return New(opts)
}

// restorejobStartManager 启动管理器并在测试结束时取消、等待退出。
// 必须在使用数据库的 Cleanup 之后调用，保证管理器先退出。
func restorejobStartManager(t *testing.T, m *Manager) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := m.Start(ctx); err != nil {
		cancel()
		t.Fatalf("启动恢复管理器失败: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		m.Wait()
	})
	return cancel
}

func restorejobWaitJob(t *testing.T, m *Manager, id string) Job {
	t.Helper()
	deadline := time.Now().Add(restorejobTestTimeout)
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

func restorejobWriteZip(t *testing.T, path string, files map[string][]byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建 zip 目录失败: %v", err)
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatalf("创建 zip 失败: %v", err)
	}
	zw := zip.NewWriter(out)
	for name, data := range files {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetModTime(time.Date(2026, 12, 8, 3, 0, 0, 0, time.Local))
		w, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatalf("写入 zip 条目 %s 失败: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("写入 zip 内容 %s 失败: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 zip 失败: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("关闭 zip 文件失败: %v", err)
	}
}

func restorejobReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取恢复文件 %s 失败: %v", path, err)
	}
	return data
}

func restorejobGateRunner() (*restorejobGate, chan struct{}) {
	release := make(chan struct{})
	return &restorejobGate{started: make(chan string, 4), release: release}, release
}

type restorejobGate struct {
	started chan string
	release chan struct{}
}

func (r *restorejobGate) RunTask(ctx context.Context, task config.Task) error {
	select {
	case r.started <- task.ID:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-r.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func restorejobStartScheduler(t *testing.T, store *config.Store, runner scheduler.Runner) *scheduler.Scheduler {
	t.Helper()
	sched := scheduler.New(scheduler.Options{
		Store:  store,
		Runner: runner,
		Tick:   10 * time.Millisecond,
		Reload: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := sched.Start(ctx); err != nil {
		cancel()
		t.Fatalf("启动调度器失败: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		sched.Wait()
	})
	return sched
}

// TestSubmitFullRestore 验证全量恢复作业从提交到完成的状态与结果。
func TestSubmitFullRestore(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) {
		task.Type = config.TaskTypeFull
	})
	version := task.ID + "_20261208_030000.zip"
	restorejobWriteZip(t, filepath.Join(h.backupDir, version), map[string][]byte{
		"a.txt":     []byte("alpha"),
		"dir/b.txt": []byte("bravo"),
	})

	m := h.manager(Options{})
	restorejobStartManager(t, m)

	restoreDir := filepath.Join(h.root, "restore")
	job, msg, err := m.Submit(SubmitRequest{
		TaskID:    task.ID,
		TargetDir: restoreDir,
	})
	if err != nil {
		t.Fatalf("Submit 失败: %v（%s）", err, msg)
	}
	if job.Status != StatusQueued && job.Status != StatusRunning {
		t.Fatalf("新作业状态 = %s，期望 queued/running", job.Status)
	}
	if job.Kind != "backup" || job.TaskType != config.TaskTypeFull {
		t.Fatalf("作业类型 = %q/%q", job.TaskType, job.Kind)
	}
	if job.Version != version {
		t.Fatalf("作业版本 = %q，期望 %q", job.Version, version)
	}

	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if done.Restored != 2 || done.Skipped != 0 {
		t.Fatalf("恢复统计 = %d/%d，期望 2/0", done.Restored, done.Skipped)
	}
	if done.BytesDone != int64(len("alpha")+len("bravo")) {
		t.Fatalf("恢复字节 = %d", done.BytesDone)
	}
	if done.StartedAt == "" || done.FinishedAt == "" || done.CreatedAt == "" {
		t.Fatalf("时间字段不完整: %+v", done)
	}
	if done.Warnings == nil {
		t.Fatal("Warnings 不应为 nil")
	}
	if got := restorejobReadFile(t, filepath.Join(restoreDir, "a.txt")); !bytes.Equal(got, []byte("alpha")) {
		t.Fatalf("a.txt 内容 = %q", got)
	}
	if got := restorejobReadFile(t, filepath.Join(restoreDir, "dir", "b.txt")); !bytes.Equal(got, []byte("bravo")) {
		t.Fatalf("dir/b.txt 内容 = %q", got)
	}
}

// TestSubmitRejectsWhenRepairActive 验证同任务有校验/修复作业时恢复提交直接
// 返回冲突，并同时匹配 web 层使用的 409 哨兵。
func TestSubmitRejectsWhenRepairActive(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	m := h.manager(Options{
		RepairActive: func(taskID string) bool { return taskID == task.ID },
	})
	_, msg, err := m.Submit(SubmitRequest{
		TaskID:    task.ID,
		TargetDir: filepath.Join(h.root, "restore"),
	})
	if !errors.Is(err, ErrRepairJobActive) {
		t.Fatalf("提交错误 = %v，期望 ErrRepairJobActive", err)
	}
	if !errors.Is(err, ErrBackupRunning) {
		t.Fatalf("提交错误 %v 应同时匹配 ErrBackupRunning 以映射 409", err)
	}
	if !strings.Contains(msg, "校验/修复") {
		t.Fatalf("冲突消息 = %q", msg)
	}
}

// TestRestorePublishesOutcomeToBus 验证恢复结束摘要、警告与计数写入 Bus。
func TestRestorePublishesOutcomeToBus(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"ok.txt":      []byte("ok"),
		"../evil.txt": []byte("evil"),
	})

	m := h.manager(Options{})
	restorejobStartManager(t, m)
	job, _, err := m.Submit(SubmitRequest{
		TaskID:    task.ID,
		TargetDir: filepath.Join(h.root, "restore"),
	})
	if err != nil {
		t.Fatalf("提交恢复失败: %v", err)
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("作业状态 = %s，错误 %s", done.Status, done.Error)
	}

	snap := h.bus.Snapshot()
	// warning_count 只统计真警告：跳过提示一条；正常完成摘要作为 info 入列。
	if snap.WarningCount != 1 || snap.ErrorCount != 0 {
		t.Fatalf("Bus 计数 = %d/%d, 期望 0/1", snap.ErrorCount, snap.WarningCount)
	}
	if len(snap.Warnings) != 1 || !strings.Contains(snap.Warnings[0], "evil") {
		t.Fatalf("Bus warnings = %v", snap.Warnings)
	}
	if len(snap.Notices) != 2 || !strings.Contains(snap.Notices[1].Text, "完成") || snap.Notices[1].Level != "info" {
		t.Fatalf("摘要应作为 info 进入通知列表: %+v", snap.Notices)
	}
	if !strings.Contains(snap.Message, "完成") {
		t.Fatalf("Bus message = %q", snap.Message)
	}
}

// TestRestoreRejectedWhileBackupRuns 验证有备份运行或排队时拒绝提交恢复；
// 备份结束后恢复可以正常提交、暂停调度并在完成后恢复。
func TestRestoreRejectedWhileBackupRuns(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	runner, release := restorejobGateRunner()
	sched := restorejobStartScheduler(t, h.store, runner)
	if !sched.Enqueue(task.ID) {
		t.Fatal("手动入队备份任务失败")
	}
	select {
	case got := <-runner.started:
		if got != task.ID {
			t.Fatalf("备份任务 = %q", got)
		}
	case <-time.After(restorejobTestTimeout):
		t.Fatal("等待备份任务开始超时")
	}

	m := h.manager(Options{Sched: sched})
	restorejobStartManager(t, m)

	restoreDir := filepath.Join(h.root, "restore")
	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: restoreDir})
	if !errors.Is(err, ErrBackupRunning) {
		t.Fatalf("备份运行中 Submit 错误 = %v，期望 ErrBackupRunning", err)
	}
	if job != nil {
		t.Fatal("拒绝时不应返回作业")
	}
	if sched.Paused() {
		t.Fatal("拒绝恢复不应暂停调度器")
	}

	close(release)
	deadline := time.Now().Add(restorejobTestTimeout)
	for sched.Status(task.ID) != "idle" {
		if time.Now().After(deadline) {
			t.Fatal("等待备份结束超时")
		}
		time.Sleep(5 * time.Millisecond)
	}

	job, _, err = m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: restoreDir})
	if err != nil {
		t.Fatalf("备份结束后 Submit 失败: %v", err)
	}
	if !sched.Paused() {
		t.Fatal("提交恢复作业后调度器应处于暂停状态")
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("恢复作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if got := restorejobReadFile(t, filepath.Join(restoreDir, "a.txt")); !bytes.Equal(got, []byte("alpha")) {
		t.Fatalf("a.txt 内容 = %q", got)
	}
	deadline = time.Now().Add(restorejobTestTimeout)
	for sched.Paused() {
		if time.Now().After(deadline) {
			t.Fatal("恢复结束后调度器仍处于暂停状态")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRestoreDoesNotReleaseRepairPause 验证修复作业运行期间提交并完成恢复时，
// 恢复只释放自己的暂停引用，调度器仍因修复作业保持暂停；修复结束后才恢复。
func TestRestoreDoesNotReleaseRepairPause(t *testing.T) {
	h := restorejobNewHarness(t)
	fullTask := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	incrTask := h.task(func(task *config.Task) {
		task.ID = "incr"
		task.Type = config.TaskTypeIncremental
		task.TargetPath = filepath.Join(h.root, "incr-backup")
	})
	restorejobWriteZip(t, filepath.Join(h.backupDir, fullTask.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	sched := restorejobStartScheduler(t, h.store, &restorejobGate{
		started: make(chan string, 4),
		release: make(chan struct{}),
	})

	repairStarted := make(chan struct{}, 1)
	repairRelease := make(chan struct{})
	rm := repairjob.New(repairjob.Options{
		DataDir: h.dataDir,
		Store:   h.store,
		Sched:   sched,
		Run: func(ctx context.Context, _ repair.Options) (repair.Report, error) {
			select {
			case repairStarted <- struct{}{}:
			default:
			}
			select {
			case <-repairRelease:
				return repair.Report{}, nil
			case <-ctx.Done():
				return repair.Report{}, ctx.Err()
			}
		},
	})
	repairCtx, repairCancel := context.WithCancel(context.Background())
	if err := rm.Start(repairCtx); err != nil {
		repairCancel()
		t.Fatalf("启动修复管理器失败: %v", err)
	}
	t.Cleanup(func() {
		repairCancel()
		rm.Wait()
	})

	repairJob, err := rm.Submit(incrTask.ID, repairjob.ModeRepair)
	if err != nil {
		t.Fatalf("提交修复作业失败: %v", err)
	}
	select {
	case <-repairStarted:
	case <-time.After(restorejobTestTimeout):
		t.Fatal("等待修复作业启动超时")
	}
	if !sched.Paused() {
		t.Fatal("修复作业运行期间调度器应处于暂停状态")
	}

	m := h.manager(Options{Sched: sched})
	restorejobStartManager(t, m)
	restoreDir := filepath.Join(h.root, "restore")
	job, msg, err := m.Submit(SubmitRequest{TaskID: fullTask.ID, TargetDir: restoreDir})
	if err != nil {
		t.Fatalf("修复期间提交恢复失败: %v（%s）", err, msg)
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("恢复作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if !sched.Paused() {
		t.Fatal("恢复完成后修复作业仍持有暂停，调度器不应恢复")
	}

	close(repairRelease)
	deadline := time.Now().Add(restorejobTestTimeout)
	for {
		got, ok := rm.Get(repairJob.ID)
		if !ok {
			t.Fatalf("修复作业 %s 不存在", repairJob.ID)
		}
		if got.Status == repairjob.StatusDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待修复作业结束超时，当前状态 %s（%s）", got.Status, got.Error)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if sched.Paused() {
		t.Fatal("修复作业结束后调度器应恢复")
	}
}

func TestExportFullVersionToTarget(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	version := task.ID + "_20261208_030000.zip"
	restorejobWriteZip(t, filepath.Join(h.backupDir, version), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	m := h.manager(Options{})
	restorejobStartManager(t, m)
	exportDir := filepath.Join(h.root, "export")
	job, _, err := m.Submit(SubmitRequest{
		TaskID:    task.ID,
		TargetDir: exportDir,
		ExportZip: true,
	})
	if err != nil {
		t.Fatalf("提交导出作业失败: %v", err)
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("导出作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if !done.ExportZip || done.Exported != 1 || done.OutputPath == "" {
		t.Fatalf("导出结果不完整: %+v", done)
	}
	got, err := os.ReadFile(done.OutputPath)
	if err != nil {
		t.Fatalf("读取导出文件失败: %v", err)
	}
	want, err := os.ReadFile(filepath.Join(h.backupDir, version))
	if err != nil {
		t.Fatalf("读取源 zip 失败: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("导出的 zip 与源 zip 不一致")
	}
}

// TestExportReportsActiveKind 验证导出作业向 state.Bus 上报 Kind="export"
// 与作业 ID，系统状态页据此显示“导出中”而不是备份/恢复。
func TestExportReportsActiveKind(t *testing.T) {
	h := restorejobNewHarness(t)
	m := h.manager(Options{})
	entry := &jobEntry{job: Job{ID: "job-export", TaskID: "task", ExportZip: true, TargetDir: h.root}}

	m.reportExportActive(entry, exportProgress{FilesTotal: 2, FilesDone: 1, BytesTotal: 10, BytesDone: 5}, true)

	active, ok := h.bus.ActiveByTask("task")
	if !ok {
		t.Fatal("导出作业应上报 active 条目")
	}
	if active.Kind != "export" || active.JobID != "job-export" || active.Phase != "exporting" {
		t.Fatalf("导出 active = %+v，期望 kind=export/job-export/exporting", active)
	}
	if active.FilesDone != 1 || active.BytesDone != 5 || active.StartedAt == "" {
		t.Fatalf("导出进度未透传: %+v", active)
	}
}

// TestExportJobClearsActiveAfterFinish 验证导出作业结束后移除 active 条目，
// 避免系统状态页残留“导出中”。
func TestExportJobClearsActiveAfterFinish(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	version := task.ID + "_20261208_030000.zip"
	restorejobWriteZip(t, filepath.Join(h.backupDir, version), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	m := h.manager(Options{})
	restorejobStartManager(t, m)
	job, _, err := m.Submit(SubmitRequest{
		TaskID:    task.ID,
		TargetDir: filepath.Join(h.root, "export"),
		ExportZip: true,
	})
	if err != nil {
		t.Fatalf("提交导出作业失败: %v", err)
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("导出作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if active, ok := h.bus.ActiveByTask(task.ID); ok {
		t.Fatalf("导出结束后不应残留 active: %+v", active)
	}
}

// TestExportProgressCallback 验证全量导出复制时按块回调进度，供 active 上报。
func TestExportProgressCallback(t *testing.T) {
	h := restorejobNewHarness(t)
	src := filepath.Join(h.root, "src.zip")
	payload := bytes.Repeat([]byte("x"), 3<<20+17)
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatalf("写入源文件失败: %v", err)
	}
	dest := filepath.Join(h.root, "copy.zip")

	var calls int
	var lastDone, lastTotal int64
	written, err := copyFileAtomic(context.Background(), src, dest, func(done, total int64) {
		calls++
		lastDone, lastTotal = done, total
	})
	if err != nil {
		t.Fatalf("复制失败: %v", err)
	}
	if written != int64(len(payload)) {
		t.Fatalf("复制字节 = %d, 期望 %d", written, len(payload))
	}
	if calls == 0 || lastDone != int64(len(payload)) || lastTotal != int64(len(payload)) {
		t.Fatalf("进度回调不完整: calls=%d done=%d total=%d", calls, lastDone, lastTotal)
	}
}

// TestExportProgressReporter 验证引擎回调经 exportProgressReporter 写入
// state.Active：第一次强制上报（真实总数立刻可见），后续按 200ms 节流，
// 且 files_done/bytes_done 单调不减。通过直接驱动回调避免依赖快速导出的
// 订阅时序，确定性覆盖增量导出接线的字段口径。
func TestExportProgressReporter(t *testing.T) {
	h := restorejobNewHarness(t)
	m := h.manager(Options{})
	entry := &jobEntry{job: Job{ID: "job-incr", TaskID: "task", ExportZip: true, TargetDir: h.root}}

	report := m.exportProgressReporter(entry)
	// 第一次回调强制上报，含真实总数。
	report(0, 3, 0, 23)
	active, ok := h.bus.ActiveByTask("task")
	if !ok || active.Kind != "export" || active.FilesTotal != 3 || active.BytesTotal != 23 {
		t.Fatalf("首次回调未上报真实总数: %+v ok=%v", active, ok)
	}

	// 后续回调被 200ms 节流：立刻再调一次不应改变进度。
	report(1, 3, 8, 23)
	active, _ = h.bus.ActiveByTask("task")
	if active.FilesDone != 0 || active.BytesDone != 0 {
		t.Fatalf("节流窗口内的回调不应上报: %+v", active)
	}

	// 等待超过节流窗口后再次回调，应上报新的进度且总数不变。
	time.Sleep(exportActiveInterval + 20*time.Millisecond)
	report(3, 3, 23, 23)
	active, _ = h.bus.ActiveByTask("task")
	if active.FilesDone != 3 || active.BytesDone != 23 || active.FilesTotal != 3 || active.BytesTotal != 23 {
		t.Fatalf("节流窗口后的回调进度错误: %+v", active)
	}
}

// TestCancelQueuedRestore 验证取消排队作业。
func TestCancelQueuedRestore(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	// 不启动 worker：两个作业都停留在排队状态，便于稳定验证 Cancel。
	m := h.manager(Options{})
	first, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore-first")})
	if err != nil {
		t.Fatalf("提交第一个作业失败: %v", err)
	}
	second, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore-second")})
	if err != nil {
		t.Fatalf("提交第二个作业失败: %v", err)
	}
	if !m.Cancel(second.ID) {
		t.Fatal("取消排队作业应返回 true")
	}
	if m.Cancel("missing") {
		t.Fatal("取消不存在的作业应返回 false")
	}
	cancelled, _ := m.Get(second.ID)
	if cancelled.Status != StatusCancelled {
		t.Fatalf("取消后状态 = %s，期望 cancelled", cancelled.Status)
	}

	restorejobStartManager(t, m)
	done := restorejobWaitJob(t, m, first.ID)
	if done.Status != StatusDone {
		t.Fatalf("第一个作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if _, err := os.Stat(filepath.Join(h.root, "restore-second")); !os.IsNotExist(err) {
		t.Fatalf("已取消作业不应创建目标目录，err=%v", err)
	}
}

// TestSubmitValidation 覆盖任务不存在、路径穿越、目标冲突与非法冲突策略。
func TestSubmitValidation(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	version := task.ID + "_20261208_030000.zip"
	restorejobWriteZip(t, filepath.Join(h.backupDir, version), map[string][]byte{"a.txt": []byte("alpha")})
	incrTask := h.task(func(task *config.Task) {
		task.ID = "incr"
		task.Type = config.TaskTypeIncremental
	})

	m := h.manager(Options{})
	restoreDir := filepath.Join(h.root, "restore")

	tests := []struct {
		name string
		req  SubmitRequest
		want string
	}{
		{
			name: "任务不存在",
			req:  SubmitRequest{TaskID: "missing", TargetDir: restoreDir},
			want: "不存在",
		},
		{
			name: "目标为备份目标",
			req:  SubmitRequest{TaskID: task.ID, TargetDir: h.backupDir},
			want: "不能与备份目标目录相同",
		},
		{
			name: "目标位于备份目录内",
			req:  SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.backupDir, "restore")},
			want: "互相包含",
		},
		{
			name: "目标包含备份目录",
			req:  SubmitRequest{TaskID: task.ID, TargetDir: h.root},
			want: "互相包含",
		},
		{
			name: "相对目标目录",
			req:  SubmitRequest{TaskID: task.ID, TargetDir: "relative/dir"},
			want: "绝对路径",
		},
		{
			name: "路径穿越版本",
			req:  SubmitRequest{TaskID: task.ID, Version: "../" + version, TargetDir: restoreDir},
			want: "文件名无效",
		},
		{
			name: "子目录版本",
			req:  SubmitRequest{TaskID: task.ID, Version: "sub/" + version, TargetDir: restoreDir},
			want: "文件名无效",
		},
		{
			name: "其他任务版本",
			req:  SubmitRequest{TaskID: task.ID, Version: "other_20261208_030000.zip", TargetDir: restoreDir},
			want: "文件名无效",
		},
		{
			name: "版本文件不存在",
			req:  SubmitRequest{TaskID: task.ID, Version: task.ID + "_20261208_040000.zip", TargetDir: restoreDir},
			want: "不存在",
		},
		{
			name: "非法冲突策略",
			req:  SubmitRequest{TaskID: task.ID, TargetDir: restoreDir, Conflict: "replace"},
			want: "冲突策略",
		},
		{
			name: "增量索引库不存在",
			req:  SubmitRequest{TaskID: incrTask.ID, TargetDir: restoreDir},
			want: "索引库不存在",
		},
		{
			name: "增量版本为负数",
			req:  SubmitRequest{TaskID: incrTask.ID, TargetDir: restoreDir, VersionID: -1},
			want: "负数",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job, msg, err := m.Submit(tc.req)
			if err == nil {
				t.Fatalf("Submit 应失败，实际返回作业 %+v", job)
			}
			if job != nil {
				t.Fatalf("失败时不应返回作业: %+v", job)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误 = %q，期望包含 %q", err.Error(), tc.want)
			}
			if msg != err.Error() {
				t.Fatalf("错误消息 = %q，error = %q", msg, err.Error())
			}
		})
	}
}

// TestIncrementalRestore 用真实增量备份生成版本并恢复最新版本。
func TestIncrementalRestore(t *testing.T) {
	h := restorejobNewHarness(t)
	source := filepath.Join(h.root, "source")
	if err := os.MkdirAll(filepath.Join(source, "dir"), 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	files := map[string][]byte{
		"a.txt":     []byte("alpha"),
		"dir/b.bin": []byte("bravo-bravo"),
	}
	for rel, data := range files {
		path := filepath.Join(source, filepath.FromSlash(rel))
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatalf("写入源文件 %s 失败: %v", rel, err)
		}
	}

	task := h.task(func(task *config.Task) {
		task.ID = "incr"
		task.Type = config.TaskTypeIncremental
		task.SourcePath = source
	})
	pipeline := incr.New(incr.Options{
		IndexDir: filepath.Join(h.dataDir, "index"),
		LockDir:  filepath.Join(h.dataDir, "locks"),
	})
	if _, err := pipeline.Run(context.Background(), task); err != nil {
		t.Fatalf("生成增量备份失败: %v", err)
	}

	m := h.manager(Options{})
	restorejobStartManager(t, m)

	restoreDir := filepath.Join(h.root, "restore")
	job, _, err := m.Submit(SubmitRequest{
		TaskID:    task.ID,
		VersionID: 0,
		TargetDir: restoreDir,
	})
	if err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}
	if job.Kind != "incremental" || job.Version == "" {
		t.Fatalf("增量作业元数据 = %+v", job)
	}

	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if done.Restored != int64(len(files)) {
		t.Fatalf("恢复文件数 = %d，期望 %d", done.Restored, len(files))
	}
	for rel, want := range files {
		got := restorejobReadFile(t, filepath.Join(restoreDir, filepath.FromSlash(rel)))
		if !bytes.Equal(got, want) {
			t.Fatalf("%s 内容 = %q，期望 %q", rel, got, want)
		}
	}
}

// TestTaskLockConflict 验证任务锁被占用时作业失败并给出中文错误。
func TestTaskLockConflict(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	lock, err := fsutil.NewLock(filepath.Join(h.dataDir, "locks", task.ID+".lock"))
	if err != nil {
		t.Fatalf("创建任务锁失败: %v", err)
	}
	if err := lock.Lock(); err != nil {
		t.Fatalf("占用任务锁失败: %v", err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	m := h.manager(Options{})
	restorejobStartManager(t, m)

	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore")})
	if err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusError {
		t.Fatalf("作业状态 = %s，期望 error", done.Status)
	}
	if !strings.Contains(done.Error, "任务锁") {
		t.Fatalf("错误 = %q，期望包含任务锁", done.Error)
	}
}

// TestSubmitValidationSymlinkAndCustomSource 覆盖符号链接与自定义恢复源的
// 恢复目标重叠校验。
func TestSubmitValidationSymlinkAndCustomSource(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(func(task *config.Task) { task.Type = config.TaskTypeFull })
	version := task.ID + "_20261208_030000.zip"
	restorejobWriteZip(t, filepath.Join(h.backupDir, version), map[string][]byte{"a.txt": []byte("alpha")})
	m := h.manager(Options{})

	link := filepath.Join(h.root, "backup-link")
	if err := os.Symlink(h.backupDir, link); err != nil {
		t.Skipf("当前环境无法创建符号链接: %v", err)
	}

	// 恢复目标通过符号链接指向备份目录：解析后必须拒绝。
	if _, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: link, Version: version}); err == nil {
		t.Fatal("符号链接指向备份目录时应拒绝恢复")
	}
	// 不存在的子目录经符号链接父级解析后仍位于备份目录内。
	if _, _, err := m.Submit(SubmitRequest{
		TaskID:    task.ID,
		TargetDir: filepath.Join(link, "restore"),
		Version:   version,
	}); err == nil {
		t.Fatal("符号链接父级下的目标位于备份目录内时应拒绝恢复")
	}

	// 自定义恢复源合成任务的 TargetPath 同样参与双向包含检查。
	source, err := m.ScanCustomSource(context.Background(), h.backupDir)
	if err != nil {
		t.Fatalf("扫描自定义恢复源失败: %v", err)
	}
	if _, _, err := m.Submit(SubmitRequest{
		SourceID:  source.ID,
		TargetDir: filepath.Join(h.backupDir, "restore"),
	}); err == nil {
		t.Fatal("自定义恢复源的目标位于备份目录内时应拒绝恢复")
	}
}

// ---------- 空闲状态与结束通知 ----------

// TestBusyReflectsQueuedJobs 验证未启动 worker 时排队作业算忙，取消后回到空闲。
func TestBusyReflectsQueuedJobs(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(nil)
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	m := h.manager(Options{})
	if m.Busy() {
		t.Fatal("没有作业时不应视为忙")
	}
	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore")})
	if err != nil {
		t.Fatalf("提交作业失败: %v", err)
	}
	if !m.Busy() {
		t.Fatal("排队中的恢复作业应视为忙")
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
	h := restorejobNewHarness(t)
	task := h.task(nil)
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	m := h.manager(Options{})
	notified := make(chan bool, 4)
	m.SetIdleNotify(func() {
		select {
		case notified <- m.Busy():
		default:
		}
	})
	restorejobStartManager(t, m)

	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore")})
	if err != nil {
		t.Fatalf("提交作业失败: %v", err)
	}
	restorejobWaitJob(t, m, job.ID)
	select {
	case busy := <-notified:
		if busy {
			t.Fatal("结束通知发出时管理器应已空闲")
		}
	case <-time.After(restorejobTestTimeout):
		t.Fatal("作业结束后应发出空闲通知")
	}
}

// TestExportProgressReporterWritesExported 验证增量导出的进度回调实时写入
// job.Exported（增量口径下 filesDone == result.Files），且带锁可读：
// Get() 拿到的是与回调一致的快照；全量导出分支不写 job.Exported。
func TestExportProgressReporterWritesExported(t *testing.T) {
	h := restorejobNewHarness(t)
	m := h.manager(Options{})
	entry := &jobEntry{
		job:  Job{ID: "job-incr", TaskID: "task", TaskType: config.TaskTypeIncremental, ExportZip: true, TargetDir: h.root},
		task: config.Task{ID: "task", Type: config.TaskTypeIncremental},
	}
	m.jobs[entry.job.ID] = entry

	report := m.exportProgressReporter(entry)
	report(1, 3, 8, 23)
	if got := entry.job.Exported; got != 1 {
		t.Fatalf("job.Exported = %d，期望 1", got)
	}
	snap, ok := m.Get(entry.job.ID)
	if !ok || snap.Exported != 1 {
		t.Fatalf("Get().Exported = %d ok=%v，期望 1", snap.Exported, ok)
	}
	report(3, 3, 23, 23)
	snap, _ = m.Get(entry.job.ID)
	if snap.Exported != 3 {
		t.Fatalf("终态 Get().Exported = %d，期望 3（与 result.Files 一致）", snap.Exported)
	}

	// 全量导出分支不写 Exported；finish 会保留终态 1。
	full := &jobEntry{
		job:  Job{ID: "job-full", TaskID: "task", TaskType: config.TaskTypeFull, ExportZip: true, TargetDir: h.root},
		task: config.Task{ID: "task", Type: config.TaskTypeFull},
	}
	m.jobs[full.job.ID] = full
	m.exportProgressReporter(full)(0, 1, 5, 10)
	if full.job.Exported != 0 {
		t.Fatalf("全量导出不应写 job.Exported，实际 %d", full.job.Exported)
	}
}

// TestFinishExportWarningsNotDuplicated 验证导出作业的警告经 OnWarning 流式
// 写入后，finish 以 result.warnings 为准替换：终态列表与流式列表逐条一致、
// 数量不翻倍；非导出作业仍走 append 合并，不受影响。
func TestFinishExportWarningsNotDuplicated(t *testing.T) {
	h := restorejobNewHarness(t)
	m := h.manager(Options{})
	entry := &jobEntry{
		job: Job{
			ID: "job-export", TaskID: "task", TaskType: config.TaskTypeIncremental,
			ExportZip: true, Status: StatusRunning,
			Warnings: []string{},
		},
		task: config.Task{ID: "task", Type: config.TaskTypeIncremental},
		done: make(chan struct{}),
	}
	m.jobs[entry.job.ID] = entry

	streamed := []string{"警告 A", "另有 2 条警告未显示"}
	entry.job.Warnings = append(entry.job.Warnings, streamed...)

	ctx := context.Background()
	result := restoreResult{
		exported: 3,
		warnings: []string{"警告 A", "另有 2 条警告未显示"},
	}
	m.finish(ctx, entry, result, nil)

	done, ok := m.Get(entry.job.ID)
	if !ok || done.Status != StatusDone {
		t.Fatalf("finish 后状态 = %+v ok=%v", done, ok)
	}
	if len(done.Warnings) != len(streamed) {
		t.Fatalf("finish 后 Warnings = %v（%d 条），期望 %d 条（不可翻倍）",
			done.Warnings, len(done.Warnings), len(streamed))
	}
	for i := range streamed {
		if done.Warnings[i] != streamed[i] {
			t.Errorf("第 %d 条警告 = %q，期望 %q", i, done.Warnings[i], streamed[i])
		}
	}
	if done.Exported != 3 {
		t.Errorf("finish 后 Exported = %d，期望 3", done.Exported)
	}

	// 恢复作业同样以 result.warnings 为准替换：流式列表是终态的前缀，
	// finish 不应再次 append 造成翻倍。
	normalStreamed := []string{"警告 A", "警告 B"}
	normal := &jobEntry{
		job:  Job{ID: "job-restore", TaskID: "task", Status: StatusRunning, Warnings: append([]string(nil), normalStreamed...)},
		task: config.Task{ID: "task", Type: config.TaskTypeIncremental},
		done: make(chan struct{}),
	}
	m.jobs[normal.job.ID] = normal
	m.finish(ctx, normal, restoreResult{warnings: normalStreamed}, nil)
	got, _ := m.Get(normal.job.ID)
	if len(got.Warnings) != len(normalStreamed) {
		t.Fatalf("恢复作业 Warnings = %v（%d 条），期望 %d 条（不可翻倍）", got.Warnings, len(got.Warnings), len(normalStreamed))
	}
	for i := range normalStreamed {
		if got.Warnings[i] != normalStreamed[i] {
			t.Errorf("恢复作业第 %d 条警告 = %q，期望 %q", i, got.Warnings[i], normalStreamed[i])
		}
	}
}

// TestRestoreProgressReporterWritesJob 验证恢复进度回调把 Restored/Skipped 实时
// 写入作业，且经 Get() 可见（与读锁互斥）；终态以引擎报告覆盖。
func TestRestoreProgressReporterWritesJob(t *testing.T) {
	h := restorejobNewHarness(t)
	m := h.manager(Options{})
	entry := &jobEntry{job: Job{ID: "job-restore", TaskID: "task", Status: StatusRunning}}
	m.jobs[entry.job.ID] = entry

	report := m.restoreProgressReporter(entry)
	report(1, 0, 10)
	if entry.job.Restored != 1 || entry.job.Skipped != 0 {
		t.Fatalf("回调后 Restored=%d Skipped=%d，期望 1/0", entry.job.Restored, entry.job.Skipped)
	}
	snap, ok := m.Get(entry.job.ID)
	if !ok || snap.Restored != 1 || snap.Skipped != 0 {
		t.Fatalf("Get() 快照 Restored=%d Skipped=%d ok=%v，期望 1/0", snap.Restored, snap.Skipped, ok)
	}
	report(5, 2, 40)
	snap, _ = m.Get(entry.job.ID)
	if snap.Restored != 5 || snap.Skipped != 2 {
		t.Fatalf("终态 Get() Restored=%d Skipped=%d，期望 5/2", snap.Restored, snap.Skipped)
	}
}

// TestRestoreWarningReporterWritesJob 验证恢复告警回调逐条追加到作业，经
// Get() 可见，且顺序与回调顺序一致。
func TestRestoreWarningReporterWritesJob(t *testing.T) {
	h := restorejobNewHarness(t)
	m := h.manager(Options{})
	entry := &jobEntry{job: Job{ID: "job-restore", TaskID: "task", Status: StatusRunning}}
	m.jobs[entry.job.ID] = entry

	warn := m.restoreWarningReporter(entry)
	want := []string{"警告 A", "警告 B"}
	for _, w := range want {
		warn(w)
	}
	snap, ok := m.Get(entry.job.ID)
	if !ok || len(snap.Warnings) != len(want) {
		t.Fatalf("Get() Warnings=%v ok=%v，期望 %v", snap.Warnings, ok, want)
	}
	for i := range want {
		if snap.Warnings[i] != want[i] {
			t.Errorf("第 %d 条警告 = %q，期望 %q", i, snap.Warnings[i], want[i])
		}
	}
}
