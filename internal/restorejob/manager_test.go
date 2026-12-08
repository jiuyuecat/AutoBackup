package restorejob

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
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
		Mode:   "serial",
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

// TestRestorePausesSchedulerAndWaitsBackup 验证恢复作业暂停调度器、等待运行中的
// 备份结束后才执行，并在没有恢复作业时恢复调度。
func TestRestorePausesSchedulerAndWaitsBackup(t *testing.T) {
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
	if err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}
	if !sched.Paused() {
		t.Fatal("提交恢复作业后调度器应处于暂停状态")
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), restorejobTestTimeout)
	defer cancel()
	for {
		current, ok := m.Get(job.ID)
		if !ok {
			t.Fatal("作业不存在")
		}
		if current.Status == StatusRunning && current.Phase == "waiting" {
			break
		}
		if terminal(current.Status) {
			t.Fatalf("备份尚未结束，恢复作业已进入 %s: %s", current.Status, current.Error)
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("等待作业进入 waiting 超时: %+v", current)
		case <-time.After(5 * time.Millisecond):
		}
	}

	close(release)
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("恢复作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	deadline := time.Now().Add(restorejobTestTimeout)
	for sched.Paused() {
		if time.Now().After(deadline) {
			t.Fatalf("恢复结束后调度器仍处于暂停状态")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := restorejobReadFile(t, filepath.Join(restoreDir, "a.txt")); !bytes.Equal(got, []byte("alpha")) {
		t.Fatalf("a.txt 内容 = %q", got)
	}
}

// TestCancelRunningRestoreWhileWaiting 验证等待备份阶段的运行中作业可取消。
func TestCancelRunningRestoreWhileWaiting(t *testing.T) {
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
	<-runner.started

	m := h.manager(Options{Sched: sched})
	restorejobStartManager(t, m)

	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore")})
	if err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}
	deadline := time.Now().Add(restorejobTestTimeout)
	for {
		current, _ := m.Get(job.ID)
		if current.Status == StatusRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待作业进入 running 超时: %+v", current)
		}
		time.Sleep(5 * time.Millisecond)
	}

	if !m.Cancel(job.ID) {
		t.Fatal("取消运行中作业应返回 true")
	}
	current, ok := m.Get(job.ID)
	if !ok {
		t.Fatal("取消后作业应仍可查询")
	}
	if current.Status != StatusCancelled {
		t.Fatalf("取消后状态 = %s，期望 cancelled", current.Status)
	}
	close(release)
}

// TestCancelQueuedRestore 验证排队中的恢复作业可以直接取消且不会执行。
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
