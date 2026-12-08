package scheduler

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"autobackup/internal/config"
)

// ---------- 测试辅助 ----------

func newTestStore(t *testing.T) *config.Store {
	t.Helper()
	store, err := config.Open(filepath.Join(t.TempDir(), "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("关闭测试数据库失败: %v", err)
		}
	})
	return store
}

func createTestTask(t *testing.T, store *config.Store, id string, enabled bool, schedule string) config.Task {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	task := config.Task{
		ID:               id,
		Name:             id,
		Type:             config.TaskTypeFull,
		Enabled:          enabled,
		SourcePath:       "src/" + id,
		TargetPath:       "dst/" + id,
		Schedule:         schedule,
		ScheduleDays:     "all",
		CompressionLevel: 6,
		Blocksize:        1048576,
		DblockSize:       52428800,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := store.CreateTask(context.Background(), &task); err != nil {
		t.Fatalf("创建测试任务 %s 失败: %v", id, err)
	}
	return task
}

func setTestState(t *testing.T, store *config.Store, state config.TaskState) {
	t.Helper()
	if err := store.SetTaskState(context.Background(), state); err != nil {
		t.Fatalf("写入任务 %s 状态失败: %v", state.TaskID, err)
	}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待超时: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func startScheduler(t *testing.T, scheduler *Scheduler) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := scheduler.Start(ctx); err != nil {
		cancel()
		t.Fatalf("启动调度器失败: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		scheduler.Wait()
	})
	return cancel
}

func receiveTask(t *testing.T, ch <-chan string, timeout time.Duration, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if want != "" && got != want {
			t.Fatalf("收到任务 %q, 期望 %q", got, want)
		}
	case <-time.After(timeout):
		t.Fatalf("等待任务 %q 超时", want)
	}
}

// serialRunner 记录并发度与开始/结束顺序。
type serialRunner struct {
	mu        sync.Mutex
	active    int
	maxActive int
	events    []string
	done      chan string
}

func newSerialRunner() *serialRunner {
	return &serialRunner{done: make(chan string, 16)}
}

func (r *serialRunner) RunTask(ctx context.Context, task config.Task) error {
	r.mu.Lock()
	r.active++
	if r.active > r.maxActive {
		r.maxActive = r.active
	}
	r.events = append(r.events, "start:"+task.ID)
	r.mu.Unlock()

	select {
	case <-time.After(20 * time.Millisecond):
	case <-ctx.Done():
	}

	r.mu.Lock()
	r.events = append(r.events, "end:"+task.ID)
	r.active--
	r.mu.Unlock()
	r.done <- task.ID
	return ctx.Err()
}

func (r *serialRunner) snapshot() ([]string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := append([]string(nil), r.events...)
	return events, r.maxActive
}

// gateRunner 在 release 关闭前阻塞第一个任务，用于构造排队场景。
type gateRunner struct {
	started chan string
	release chan struct{}
}

func newGateRunner() *gateRunner {
	return &gateRunner{started: make(chan string, 16), release: make(chan struct{})}
}

func (r *gateRunner) RunTask(ctx context.Context, task config.Task) error {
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

// ctxRunner 阻塞到 context 取消，用于验证运行中取消。
type ctxRunner struct {
	started chan string
	exited  chan string
}

func newCtxRunner() *ctxRunner {
	return &ctxRunner{started: make(chan string, 16), exited: make(chan string, 16)}
}

func (r *ctxRunner) RunTask(ctx context.Context, task config.Task) error {
	select {
	case r.started <- task.ID:
	case <-ctx.Done():
		return ctx.Err()
	}
	<-ctx.Done()
	select {
	case r.exited <- task.ID:
	default:
	}
	return ctx.Err()
}

// barrierRunner 要求两个任务同时在场才放行，用于验证 parallel。
type barrierRunner struct {
	mu        sync.Mutex
	active    int
	maxActive int
	both      chan struct{}
	once      sync.Once
	done      chan string
}

func newBarrierRunner() *barrierRunner {
	return &barrierRunner{both: make(chan struct{}), done: make(chan string, 16)}
}

func (r *barrierRunner) RunTask(ctx context.Context, task config.Task) error {
	r.mu.Lock()
	r.active++
	if r.active > r.maxActive {
		r.maxActive = r.active
	}
	n := r.active
	r.mu.Unlock()

	if n >= 2 {
		r.once.Do(func() { close(r.both) })
	} else {
		select {
		case <-r.both:
		case <-ctx.Done():
			r.mu.Lock()
			r.active--
			r.mu.Unlock()
			return ctx.Err()
		case <-time.After(2 * time.Second):
			r.mu.Lock()
			r.active--
			r.mu.Unlock()
			return errors.New("并行 barrier 超时")
		}
	}

	r.mu.Lock()
	r.active--
	r.mu.Unlock()
	r.done <- task.ID
	return nil
}

func (r *barrierRunner) max() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxActive
}

// channelRunner 立即完成，通过 channel 报告开始/结束。
type channelRunner struct {
	started  chan string
	finished chan string
}

func newChannelRunner() *channelRunner {
	return &channelRunner{
		started:  make(chan string, 32),
		finished: make(chan string, 32),
	}
}

func (r *channelRunner) RunTask(ctx context.Context, task config.Task) error {
	select {
	case r.started <- task.ID:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case r.finished <- task.ID:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

type funcRunner func(ctx context.Context, task config.Task) error

func (f funcRunner) RunTask(ctx context.Context, task config.Task) error {
	return f(ctx, task)
}

func testOptions(store *config.Store, clock *fakeClock, runner Runner) Options {
	return Options{
		Store:  store,
		Runner: runner,
		Now:    clock.Now,
		Tick:   10 * time.Millisecond,
		Reload: time.Hour,
	}
}

func taskState(t *testing.T, store *config.Store, taskID string) config.TaskState {
	t.Helper()
	state, err := store.GetTaskState(context.Background(), taskID)
	if err != nil {
		t.Fatalf("读取任务 %s 状态失败: %v", taskID, err)
	}
	return state
}

// ---------- 串行、防重复、取消 ----------

func TestSerialExecutionOrder(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")
	createTestTask(t, store, "b", true, "1h")

	runner := newSerialRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	for i := 0; i < 2; i++ {
		receiveTask(t, runner.done, 2*time.Second, "")
	}

	events, maxActive := runner.snapshot()
	want := []string{"start:a", "end:a", "start:b", "end:b"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("执行顺序 = %v, 期望 %v", events, want)
	}
	if maxActive != 1 {
		t.Fatalf("串行模式最大并发 = %d, 期望 1", maxActive)
	}
}

func TestDuplicateEnqueuePrevented(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")
	createTestTask(t, store, "b", true, "1h")

	runner := newGateRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	receiveTask(t, runner.started, 2*time.Second, "a")
	if got := scheduler.Status("a"); got != statusRunning {
		t.Fatalf("a 状态 = %q, 期望 running", got)
	}
	waitFor(t, "b 进入队列", time.Second, func() bool {
		return scheduler.Status("b") == statusQueued
	})

	if scheduler.Enqueue("a") {
		t.Fatal("运行中的任务不应重复入队")
	}
	if scheduler.Enqueue("b") {
		t.Fatal("排队中的任务不应重复入队")
	}
	if scheduler.Enqueue("missing") {
		t.Fatal("不存在的任务不应入队")
	}

	close(runner.release)
	waitFor(t, "两个任务完成", 2*time.Second, func() bool {
		return scheduler.Status("a") == statusIdle && scheduler.Status("b") == statusIdle
	})

	if !scheduler.Enqueue("a") {
		t.Fatal("空闲任务应能手动入队")
	}
	if scheduler.Enqueue("a") {
		t.Fatal("已入队任务不应再次入队")
	}
	if !scheduler.Cancel("a") {
		t.Fatal("取消排队任务应返回 true")
	}
	if got := scheduler.Status("a"); got != statusIdle {
		t.Fatalf("取消排队后 a 状态 = %q, 期望 idle", got)
	}
}

func TestCancelQueuedTask(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")
	createTestTask(t, store, "b", true, "1h")

	runner := newGateRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	receiveTask(t, runner.started, 2*time.Second, "a")
	if !scheduler.Cancel("b") {
		t.Fatal("取消排队任务应返回 true")
	}
	if got := scheduler.Status("b"); got != statusIdle {
		t.Fatalf("b 状态 = %q, 期望 idle", got)
	}

	close(runner.release)
	waitFor(t, "a 完成", 2*time.Second, func() bool {
		return scheduler.Status("a") == statusIdle
	})

	// 等待若干调度轮询，确认 b 不会再执行。
	for i := 0; i < 20; i++ {
		select {
		case id := <-runner.started:
			t.Fatalf("任务 %s 不应再执行", id)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state := taskState(t, store, "b"); state.LastStatus != "" {
		t.Fatalf("b 的 last_status = %q, 期望为空", state.LastStatus)
	}
}

func TestCancelRunningTask(t *testing.T) {
	now := at(2026, 12, 8, 10, 0)
	clock := newFakeClock(now)
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	runner := newCtxRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	receiveTask(t, runner.started, 2*time.Second, "a")

	done := make(chan bool, 1)
	go func() { done <- scheduler.Cancel("a") }()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("取消运行中任务应返回 true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Cancel 未等待 Runner 返回")
	}

	if got := scheduler.Status("a"); got != statusIdle {
		t.Fatalf("取消后 a 状态 = %q, 期望 idle", got)
	}
	state := taskState(t, store, "a")
	if state.LastStatus != runStatusCancelled {
		t.Fatalf("last_status = %q, 期望 cancelled", state.LastStatus)
	}
	if state.LastError != "" {
		t.Fatalf("last_error = %q, 期望为空", state.LastError)
	}
	if state.LastRun == "" {
		t.Fatal("last_run 不应为空")
	}
	lastRun, err := time.Parse(time.RFC3339, state.LastRun)
	if err != nil {
		t.Fatalf("解析 last_run 失败: %v", err)
	}
	if !lastRun.Equal(now.UTC()) {
		t.Fatalf("last_run = %v, 期望 %v", lastRun, now.UTC())
	}

	next, ok := scheduler.NextRun("a")
	if !ok {
		t.Fatal("取消后的间隔任务应保留下次运行时间")
	}
	if want := now.Add(time.Hour); !next.Equal(want) {
		t.Fatalf("下次运行时间 = %v, 期望 %v", next, want)
	}
}

// ---------- 并行 ----------

func TestParallelExecution(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")
	createTestTask(t, store, "b", true, "1h")

	runner := newBarrierRunner()
	opts := testOptions(store, clock, runner)
	opts.Mode = "parallel"
	opts.MaxParallel = 2
	scheduler := New(opts)
	startScheduler(t, scheduler)

	for i := 0; i < 2; i++ {
		receiveTask(t, runner.done, 3*time.Second, "")
	}
	if got := runner.max(); got != 2 {
		t.Fatalf("并行模式最大并发 = %d, 期望 2", got)
	}
}

// ---------- 固定时间补跑 ----------

func TestFixedScheduleCatchUp(t *testing.T) {
	now := at(2026, 12, 8, 10, 0)
	clock := newFakeClock(now)
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "12:00")
	setTestState(t, store, config.TaskState{
		TaskID:  "a",
		NextRun: now.Add(-3 * time.Minute).UTC().Format(time.RFC3339),
	})

	runner := newChannelRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	receiveTask(t, runner.started, 2*time.Second, "a")
	waitFor(t, "任务完成", 2*time.Second, func() bool {
		state, err := store.GetTaskState(context.Background(), "a")
		return err == nil && state.LastStatus == runStatusDone
	})

	state := taskState(t, store, "a")
	wantNext, err := NextRun("12:00", "all", now, time.Time{})
	if err != nil {
		t.Fatalf("计算期望时间失败: %v", err)
	}
	gotNext, err := time.Parse(time.RFC3339, state.NextRun)
	if err != nil {
		t.Fatalf("解析 next_run 失败: %v", err)
	}
	if !gotNext.Equal(wantNext) {
		t.Fatalf("next_run = %v, 期望 %v", gotNext, wantNext)
	}
}

func TestFixedScheduleStaleNextRunNotCaughtUp(t *testing.T) {
	now := at(2026, 12, 8, 10, 0)
	clock := newFakeClock(now)
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "12:00")
	setTestState(t, store, config.TaskState{
		TaskID:  "a",
		NextRun: now.Add(-30 * time.Minute).UTC().Format(time.RFC3339),
	})

	runner := newChannelRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	next, ok := scheduler.NextRun("a")
	if !ok {
		t.Fatal("应计算出顺延后的下次运行时间")
	}
	if want := at(2026, 12, 8, 12, 0); !next.Equal(want) {
		t.Fatalf("下次运行时间 = %v, 期望 %v", next, want)
	}

	select {
	case id := <-runner.started:
		t.Fatalf("超过 10 分钟的任务不应补跑，实际执行 %s", id)
	case <-time.After(150 * time.Millisecond):
	}
}

// ---------- 间隔任务 ----------

func TestIntervalFirstRunImmediateThenSchedule(t *testing.T) {
	now := at(2026, 12, 8, 10, 0)
	clock := newFakeClock(now)
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	runner := newChannelRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	receiveTask(t, runner.started, 2*time.Second, "a")
	waitFor(t, "首次运行完成", 2*time.Second, func() bool {
		state, err := store.GetTaskState(context.Background(), "a")
		return err == nil && state.LastStatus == runStatusDone
	})

	state := taskState(t, store, "a")
	lastRun, err := time.Parse(time.RFC3339, state.LastRun)
	if err != nil {
		t.Fatalf("解析 last_run 失败: %v", err)
	}
	if !lastRun.Equal(now.UTC()) {
		t.Fatalf("last_run = %v, 期望 %v", lastRun, now.UTC())
	}
	nextRun, err := time.Parse(time.RFC3339, state.NextRun)
	if err != nil {
		t.Fatalf("解析 next_run 失败: %v", err)
	}
	if want := now.Add(time.Hour); !nextRun.Equal(want) {
		t.Fatalf("next_run = %v, 期望 %v", nextRun, want)
	}

	// 把时钟推进到 next_run，验证会按间隔再次运行。
	clock.Advance(time.Hour)
	receiveTask(t, runner.started, 2*time.Second, "a")
	wantLastRun := now.Add(time.Hour).UTC().Format(time.RFC3339)
	waitFor(t, "第二次运行写入状态", 2*time.Second, func() bool {
		state, err := store.GetTaskState(context.Background(), "a")
		return err == nil && state.LastRun == wantLastRun
	})
}

// ---------- 失败路径 ----------

func TestRunErrorUpdatesState(t *testing.T) {
	now := at(2026, 12, 8, 10, 0)
	clock := newFakeClock(now)
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	runner := funcRunner(func(ctx context.Context, task config.Task) error {
		return errors.New("模拟失败")
	})
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	waitFor(t, "失败状态写入", 2*time.Second, func() bool {
		state, err := store.GetTaskState(context.Background(), "a")
		return err == nil && state.LastStatus == runStatusError
	})
	state := taskState(t, store, "a")
	if state.LastError != "模拟失败" {
		t.Fatalf("last_error = %q, 期望 %q", state.LastError, "模拟失败")
	}
	if got := scheduler.Status("a"); got != statusIdle {
		t.Fatalf("失败后状态 = %q, 期望 idle", got)
	}
	next, ok := scheduler.NextRun("a")
	if !ok || !next.Equal(now.Add(time.Hour)) {
		t.Fatalf("失败后的下次运行时间 = %v (%v), 期望 %v", next, ok, now.Add(time.Hour))
	}
}

// ---------- 重载 ----------

func TestReloadAddsUpdatesAndRemovesTasks(t *testing.T) {
	now := at(2026, 12, 8, 10, 0)
	clock := newFakeClock(now)
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	runner := newChannelRunner()
	opts := testOptions(store, clock, runner)
	opts.Reload = 20 * time.Millisecond
	scheduler := New(opts)
	startScheduler(t, scheduler)

	receiveTask(t, runner.started, 2*time.Second, "a")
	waitFor(t, "a 首次完成", 2*time.Second, func() bool {
		state, err := store.GetTaskState(context.Background(), "a")
		return err == nil && state.LastStatus == runStatusDone
	})

	// 修改计划：1h -> 2h，空闲任务应重算 next。
	task, err := store.GetTask(context.Background(), "a")
	if err != nil {
		t.Fatalf("读取任务 a 失败: %v", err)
	}
	task.Schedule = "2h"
	task.UpdatedAt = now.UTC().Format(time.RFC3339)
	if err := store.UpdateTask(context.Background(), &task); err != nil {
		t.Fatalf("更新任务 a 失败: %v", err)
	}
	wantNext := now.Add(2 * time.Hour)
	waitFor(t, "a 计划重算", 2*time.Second, func() bool {
		next, ok := scheduler.NextRun("a")
		return ok && next.Equal(wantNext)
	})

	// 新增任务参与调度。
	createTestTask(t, store, "b", true, "1h")
	waitFor(t, "b 被重载并运行", 2*time.Second, func() bool {
		select {
		case id := <-runner.started:
			return id == "b"
		default:
			return false
		}
	})
	waitFor(t, "b 完成", 2*time.Second, func() bool {
		state, err := store.GetTaskState(context.Background(), "b")
		return err == nil && state.LastStatus == runStatusDone
	})

	// 删除任务后从调度表移除。
	if err := store.DeleteTask(context.Background(), "a"); err != nil {
		t.Fatalf("删除任务 a 失败: %v", err)
	}
	waitFor(t, "a 被移除", 2*time.Second, func() bool {
		_, ok := scheduler.NextRun("a")
		return !ok
	})
	if scheduler.Enqueue("a") {
		t.Fatal("已删除任务不应能入队")
	}
	if got := scheduler.Status("a"); got != statusIdle {
		t.Fatalf("已删除任务状态 = %q, 期望 idle", got)
	}
}

func TestDisabledTaskNotTriggeredUntilEnabled(t *testing.T) {
	clock := newFakeClock(at(2026, 12, 8, 10, 0))
	store := newTestStore(t)
	createTestTask(t, store, "a", false, "1h")

	runner := newChannelRunner()
	opts := testOptions(store, clock, runner)
	opts.Reload = 20 * time.Millisecond
	scheduler := New(opts)
	startScheduler(t, scheduler)

	select {
	case id := <-runner.started:
		t.Fatalf("禁用任务不应自动执行，实际执行 %s", id)
	case <-time.After(150 * time.Millisecond):
	}

	task, err := store.GetTask(context.Background(), "a")
	if err != nil {
		t.Fatalf("读取任务 a 失败: %v", err)
	}
	task.Enabled = true
	task.UpdatedAt = clock.Now().UTC().Format(time.RFC3339)
	if err := store.UpdateTask(context.Background(), &task); err != nil {
		t.Fatalf("启用任务 a 失败: %v", err)
	}

	receiveTask(t, runner.started, 2*time.Second, "a")
}

// ---------- 关闭与参数校验 ----------

func TestShutdownCancelsRunningAndWaitReturns(t *testing.T) {
	now := at(2026, 12, 8, 10, 0)
	clock := newFakeClock(now)
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "1h")

	runner := newCtxRunner()
	scheduler := New(testOptions(store, clock, runner))

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		scheduler.Wait()
	}()
	if err := scheduler.Start(ctx); err != nil {
		t.Fatalf("启动调度器失败: %v", err)
	}

	receiveTask(t, runner.started, 2*time.Second, "a")
	cancel()

	if scheduler.Enqueue("a") {
		t.Fatal("取消后 Enqueue 应立即返回 false")
	}

	waited := make(chan struct{})
	go func() {
		scheduler.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(2 * time.Second):
		t.Fatal("Wait 未在取消后及时返回")
	}

	if scheduler.Enqueue("a") {
		t.Fatal("关闭后 Enqueue 应返回 false")
	}
	if got := scheduler.Status("a"); got != statusIdle {
		t.Fatalf("关闭后 a 状态 = %q, 期望 idle", got)
	}
	if state := taskState(t, store, "a"); state.LastStatus != runStatusCancelled {
		t.Fatalf("last_status = %q, 期望 cancelled", state.LastStatus)
	}
}

func TestStartValidation(t *testing.T) {
	store := newTestStore(t)
	clock := newFakeClock(at(2026, 12, 8, 10, 0))

	if err := New(Options{}).Start(context.Background()); err == nil {
		t.Fatal("缺少 Store 时 Start 应报错")
	}
	if err := New(Options{Store: store, Now: clock.Now}).Start(context.Background()); err == nil {
		t.Fatal("缺少 Runner 时 Start 应报错")
	}
	badMode := New(Options{
		Store: store, Runner: newChannelRunner(), Mode: "bogus", Now: clock.Now,
	})
	if err := badMode.Start(context.Background()); err == nil {
		t.Fatal("非法模式时 Start 应报错")
	}

	scheduler := New(Options{
		Store: store, Runner: newChannelRunner(), Now: clock.Now,
		Tick: 10 * time.Millisecond, Reload: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		scheduler.Wait()
	}()
	if err := scheduler.Start(ctx); err != nil {
		t.Fatalf("首次 Start 失败: %v", err)
	}
	if err := scheduler.Start(ctx); err == nil {
		t.Fatal("重复 Start 应报错")
	}
}

func TestUnknownTaskAndIdleCancel(t *testing.T) {
	now := at(2026, 12, 8, 10, 0)
	clock := newFakeClock(now)
	store := newTestStore(t)
	createTestTask(t, store, "a", true, "12:00")

	runner := newChannelRunner()
	scheduler := New(testOptions(store, clock, runner))
	startScheduler(t, scheduler)

	if got := scheduler.Status("missing"); got != statusIdle {
		t.Fatalf("未知任务状态 = %q, 期望 idle", got)
	}
	if _, ok := scheduler.NextRun("missing"); ok {
		t.Fatal("未知任务不应有下次运行时间")
	}
	if scheduler.Enqueue("missing") {
		t.Fatal("未知任务不应能入队")
	}
	if scheduler.Cancel("missing") {
		t.Fatal("取消未知任务应返回 false")
	}

	next, ok := scheduler.NextRun("a")
	if !ok {
		t.Fatal("固定任务应有下次运行时间")
	}
	if want := at(2026, 12, 8, 12, 0); !next.Equal(want) {
		t.Fatalf("下次运行时间 = %v, 期望 %v", next, want)
	}
	if !scheduler.Cancel("a") {
		t.Fatal("取消空闲任务应返回 true（任务存在）")
	}
	if got := scheduler.Status("a"); got != statusIdle {
		t.Fatalf("空闲取消后状态 = %q, 期望 idle", got)
	}
}

func TestRefreshPicksUpNewTask(t *testing.T) {
	store := newTestStore(t)
	clock := newFakeClock(at(2026, 12, 8, 3, 0))
	scheduler := New(testOptions(store, clock, newChannelRunner()))
	startScheduler(t, scheduler)

	if _, ok := scheduler.NextRun("late"); ok {
		t.Fatal("刷新前不应认识新任务")
	}

	createTestTask(t, store, "late", true, "03:00")
	scheduler.Refresh(context.Background())

	next, ok := scheduler.NextRun("late")
	if !ok {
		t.Fatal("刷新后应认识新任务")
	}
	if want := at(2026, 12, 9, 3, 0); !next.Equal(want) {
		t.Fatalf("下次运行时间 = %v, 期望 %v", next, want)
	}
}
