// Package scheduler 实现备份任务的计划解析、全局队列与并发执行。
//
// 调度器只维护 idle/queued/running 状态机与触发逻辑，不实现备份本身：
// 调用方通过 Runner 注入执行器。任务配置与 task_state 持久化在
// config.Store；UI 状态由 app 层同步。可选的 state.Bus（SetBus 注入）
// 仅用于把任务级暂停暴露到 /api/state 的 active[].paused。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
	"autobackup/internal/taskpause"
)

// 调度器内部状态，与 Status 返回值一致。
const (
	statusIdle    = "idle"
	statusQueued  = "queued"
	statusRunning = "running"
)

// task_state.last_status 的取值。
const (
	runStatusDone      = "done"
	runStatusError     = "error"
	runStatusCancelled = "cancelled"
)

const (
	defaultTick   = time.Second
	defaultReload = 30 * time.Second
	// 固定时间任务错过的容差；超过后顺延到下一次，避免启动时补跑过旧的任务。
	catchUpWindow     = 10 * time.Minute
	stateWriteTimeout = 5 * time.Second
)

// Runner 执行一个备份任务；必须响应 ctx 取消。
// 返回 nil 表示完成，错误表示失败。
type Runner interface {
	RunTask(ctx context.Context, task config.Task) error
}

// Options 是调度器的构造参数。
type Options struct {
	Store  *config.Store
	Log    *logfile.Logger // 可为 nil
	Runner Runner
	Now    func() time.Time // 可注入时钟，nil=time.Now
	Tick   time.Duration    // 调度轮询间隔，<=0 用 1s
	Reload time.Duration    // 任务列表重载间隔，<=0 用 30s
}

// taskEntry 是调度器内存中的单个任务记录；字段由 Scheduler.mu 保护。
type taskEntry struct {
	task    config.Task
	status  string
	next    time.Time // 已计算的下次运行时间；零值表示不参与自动触发
	lastRun time.Time // 上次开始运行时间，用于间隔型计划重算
	cancel  context.CancelFunc
	done    chan struct{} // 当前运行结束时关闭；无运行时为 nil
	removed bool          // 运行期间任务被删除，结束后从内存表移除
	// gate 是任务级暂停门闸，懒创建于 PauseTask（含 queued 状态），
	// 在 take 时注入 runCtx；每次运行结束时清空，保证下次运行拿到全新门闸。
	gate *taskpause.Gate
}

// runJob 是队列中取出的一次运行。
type runJob struct {
	entry     *taskEntry
	task      config.Task
	ctx       context.Context
	cancel    context.CancelFunc
	startedAt time.Time
}

// Scheduler 是任务调度器。所有导出方法并发安全。
type Scheduler struct {
	store          *config.Store
	log            *logfile.Logger
	runner         Runner
	now            func() time.Time
	tick           time.Duration
	reloadInterval time.Duration

	startMu sync.Mutex
	// reloadMu 串行化周期重载与 API 触发的 Refresh，避免旧任务列表覆盖新列表。
	reloadMu sync.Mutex
	wg       sync.WaitGroup
	notify   chan struct{}

	mu        sync.Mutex
	tasks     map[string]*taskEntry
	queue     []string // 全局 FIFO，同一任务最多出现一次
	lifecycle context.Context
	started   bool
	closed    bool
	// pauses 记录当前持有暂停引用的 owner；任一 owner 存在即视为暂停。
	// 同一 owner 重复获取只算一次，释放只影响自己的引用。
	pauses  map[string]struct{}
	initErr error

	// bus 用于暴露任务级暂停状态到 /api/state.active[].paused；可为 nil，
	// 由 app 初始化时通过 SetBus 注入，保持 New/Options 签名不变。
	bus *state.Bus

	// idleNotify 在每次运行结束、任务转回 idle 后调用，供 app 层判断是否
	// 进入“全部空闲”并回收内存；可为 nil，由 SetIdleNotify 注入。
	// 回调必须快速返回，不得阻塞运行协程。
	idleNotify func()
}

// SetBus 注入状态总线，使任务级 Pause/Resume 能同步更新 Active.Paused。
// 可在 Start 前或运行中调用；未注入时暂停功能仍生效，只是不暴露到 /api/state。
func (s *Scheduler) SetBus(bus *state.Bus) {
	s.mu.Lock()
	s.bus = bus
	s.mu.Unlock()
}

// SetIdleNotify 注入“一次运行结束”回调，供 app 层在全部作业空闲时回收内存。
// 回调在运行协程收尾处调用，必须非阻塞；传 nil 取消通知。
func (s *Scheduler) SetIdleNotify(fn func()) {
	s.mu.Lock()
	s.idleNotify = fn
	s.mu.Unlock()
}

// Busy 报告是否有排队或运行中的任务。只读快照，供空闲回收判断使用。
func (s *Scheduler) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.tasks {
		if entry == nil {
			continue
		}
		if entry.status == statusQueued || entry.status == statusRunning {
			return true
		}
	}
	return false
}

// notifyIdle 在运行结束后非阻塞地通知空闲监控；回调由 app 注入。
func (s *Scheduler) notifyIdle() {
	s.mu.Lock()
	fn := s.idleNotify
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// New 构造调度器，不做 IO。opts 非法时错误记录在内部，由 Start 返回。
func New(opts Options) *Scheduler {
	s := &Scheduler{
		store:          opts.Store,
		log:            opts.Log,
		runner:         opts.Runner,
		now:            opts.Now,
		tick:           opts.Tick,
		reloadInterval: opts.Reload,
		notify:         make(chan struct{}, 1),
		tasks:          make(map[string]*taskEntry),
		pauses:         make(map[string]struct{}),
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.tick <= 0 {
		s.tick = defaultTick
	}
	if s.reloadInterval <= 0 {
		s.reloadInterval = defaultReload
	}

	if s.store == nil {
		s.initErr = errors.New("调度器缺少应用数据库")
	} else if s.runner == nil {
		s.initErr = errors.New("调度器缺少任务执行器")
	}
	return s
}

// Start 非阻塞地加载任务、计算调度表并启动调度循环与 worker。
// 加载失败返回 error；重复调用返回 error。
func (s *Scheduler) Start(ctx context.Context) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("调度器已启动，不能重复启动")
	}
	if s.initErr != nil {
		err := s.initErr
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()

	if ctx == nil {
		return errors.New("调度器启动上下文不能为空")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("调度器启动失败: %w", err)
	}

	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		return fmt.Errorf("调度器加载任务失败: %w", err)
	}

	now := s.now()
	paused := s.Paused()
	entries := make(map[string]*taskEntry, len(tasks))
	var due []string
	for _, task := range tasks {
		state, stateErr := s.store.GetTaskState(ctx, task.ID)
		if stateErr != nil && !errors.Is(stateErr, config.ErrNotFound) {
			return fmt.Errorf("调度器读取任务 %s 的状态失败: %w", task.ID, stateErr)
		}

		entry := &taskEntry{task: task, status: statusIdle}
		if stateErr == nil {
			entry.lastRun = parseStoredTime(state.LastRun)
		}

		next, isDue, planErr := planInitial(task, state, now)
		if planErr != nil {
			s.logWarn("任务 %s 的计划 %q 无效，暂不自动运行: %v", task.ID, task.Schedule, planErr)
		}
		entry.next = next
		if isDue {
			switch {
			case !task.Enabled:
				// 禁用任务不触发；保留一个可用的下次时间，重新启用后由调度循环接手。
				if fallback, err := NextRun(task.Schedule, task.ScheduleDays, now, entry.lastRun); err == nil {
					entry.next = fallback
				}
			case paused:
				// 暂停期间启动：保留“已到点”状态，Resume 后立即触发。
				entry.next = now
			default:
				entry.next = time.Time{}
				due = append(due, task.ID)
			}
		}
		entries[task.ID] = entry
	}

	s.mu.Lock()
	s.tasks = entries
	s.lifecycle = ctx
	s.started = true
	for _, taskID := range due {
		if s.pausedLocked() {
			// 读取任务期间被暂停：保留到点状态，Resume 后触发。
			if entry := s.tasks[taskID]; entry != nil {
				entry.next = now
			}
			continue
		}
		s.enqueueLocked(taskID)
	}
	s.mu.Unlock()

	s.wg.Add(1)
	go s.loop(ctx)
	s.signal()
	return nil
}

// Wait 等待调度循环与所有 worker 退出。
func (s *Scheduler) Wait() {
	s.wg.Wait()
}

// Refresh 立即重新加载任务列表，使 API 层刚增删改的任务即时生效。
// 调度器未启动或已关闭时无操作；并发调用会串行执行。
func (s *Scheduler) Refresh(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	started, closed := s.started, s.closed
	s.mu.Unlock()
	if !started || closed {
		return
	}
	s.reload(ctx)
}

// AcquirePause 以 owner 身份暂停自动触发与新的备份入队；同一 owner 重复
// 获取只算一次，必须由同一 owner 调用 ReleasePause 才会释放。
//
// 已排队的任务不会被清空，调度循环仍会派发；恢复/修复作业管理器在需要
// “作业优先于备份”时先获取暂停引用，再等待运行中的备份结束。
func (s *Scheduler) AcquirePause(owner string) {
	owner = strings.TrimSpace(owner)
	s.mu.Lock()
	if _, ok := s.pauses[owner]; ok {
		s.mu.Unlock()
		return
	}
	s.pauses[owner] = struct{}{}
	first := len(s.pauses) == 1
	s.mu.Unlock()
	if first {
		s.logInfo("调度器已暂停：不再触发或入队新备份")
	}
}

// ReleasePause 释放 owner 持有的暂停引用；其他 owner 仍持有时调度器保持
// 暂停。最后一个引用释放后恢复自动触发，并立即检查一次已到点的任务。
func (s *Scheduler) ReleasePause(owner string) {
	owner = strings.TrimSpace(owner)
	s.mu.Lock()
	if _, ok := s.pauses[owner]; !ok {
		s.mu.Unlock()
		return
	}
	delete(s.pauses, owner)
	last := len(s.pauses) == 0
	s.mu.Unlock()
	if !last {
		return
	}
	s.logInfo("调度器已恢复")
	// 暂停期间可能已经到点；立即检查一次，避免等待下一个 tick。
	s.checkDue()
}

// Paused 返回调度器当前是否被任一 owner 暂停。
func (s *Scheduler) Paused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pausedLocked()
}

// pausedLocked 判断是否有 owner 持有暂停引用；调用方必须持有 s.mu。
func (s *Scheduler) pausedLocked() bool {
	return len(s.pauses) > 0
}

// Enqueue 手动把任务加入队列；已排队/运行中、调度器暂停、任务不存在、
// 调度器未启动或已关闭时返回 false。
func (s *Scheduler) Enqueue(taskID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.closed || s.pausedLocked() || (s.lifecycle != nil && s.lifecycle.Err() != nil) {
		return false
	}
	return s.enqueueLocked(taskID)
}

// Cancel 取消任务：运行中取消 context 并等待 Runner 返回；排队中从队列移除。
// 返回任务是否存在于调度表。
func (s *Scheduler) Cancel(taskID string) bool {
	s.mu.Lock()
	entry, ok := s.tasks[taskID]
	if !ok {
		s.mu.Unlock()
		return false
	}

	switch entry.status {
	case statusQueued:
		s.removeQueuedLocked(taskID)
		entry.status = statusIdle
		s.clearTaskGateLocked(entry)
		// 入队时 next 已被清零；取消排队必须按当前计划重算，否则 checkDue
		// 会永远跳过零值，任务直到重启/改计划都不会再自动运行。
		next, nextErr := nextRunAfterCancel(entry.task, entry.lastRun, s.now())
		if nextErr != nil {
			entry.next = time.Time{}
		} else {
			entry.next = next
		}
		s.mu.Unlock()
		if nextErr != nil {
			s.logWarn("任务 %s 取消后重算下次运行时间失败: %v", taskID, nextErr)
		}
		s.logWarn("任务 %s 已从队列移除（取消）", taskID)
		// 排队的任务同样计入 Busy；取消后可能已整体空闲，需通知检查。
		s.notifyIdle()
		return true
	case statusRunning:
		cancel := entry.cancel
		done := entry.done
		s.mu.Unlock()
		s.logWarn("任务 %s 正在取消", taskID)
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
		return true
	default:
		s.mu.Unlock()
		return true
	}
}

// PauseTask 暂停指定任务：任务必须存在且处于 running 或 queued 状态。
// 门闸在首次暂停时懒创建；queued 任务暂停后，一旦被 dispatch 注入门闸即冻结。
// 同时把 bus 中该任务的 Active.Paused 置为 true。返回是否成功暂停。
func (s *Scheduler) PauseTask(taskID string) bool {
	s.mu.Lock()
	entry := s.tasks[taskID]
	if entry == nil || (entry.status != statusRunning && entry.status != statusQueued) {
		s.mu.Unlock()
		return false
	}
	if entry.gate == nil {
		entry.gate = taskpause.New()
	}
	entry.gate.Pause()
	// 必须在持有 s.mu 时更新 bus：run() 结束时会持同一把锁清门闸并写
	// paused=false，若这里解锁后再写 true，会把已结束任务的暂停态永久写回，
	// 而门闸已为 nil，ResumeTask 再也无法清除。
	if s.bus != nil {
		s.bus.SetActivePaused(taskID, true)
	}
	s.mu.Unlock()

	s.logInfo("任务 %s 已暂停", taskID)
	return true
}

// ResumeTask 恢复指定任务：取消其门闸的暂停状态，并清除 Active.Paused。
// 任务不存在或没有暂停门闸时返回 false。
func (s *Scheduler) ResumeTask(taskID string) bool {
	s.mu.Lock()
	entry := s.tasks[taskID]
	if entry == nil || entry.gate == nil || !entry.gate.IsPaused() {
		s.mu.Unlock()
		return false
	}
	entry.gate.Resume()
	// 与 PauseTask 相同，bus 更新必须在 s.mu 内完成，保持与门闸状态的顺序一致。
	if s.bus != nil {
		s.bus.SetActivePaused(taskID, false)
	}
	s.mu.Unlock()

	s.logInfo("任务 %s 已继续", taskID)
	return true
}

// IsPaused 返回指定任务当前是否处于任务级暂停状态。
func (s *Scheduler) IsPaused(taskID string) bool {
	s.mu.Lock()
	entry := s.tasks[taskID]
	var gate *taskpause.Gate
	if entry != nil {
		gate = entry.gate
	}
	s.mu.Unlock()
	return gate != nil && gate.IsPaused()
}

// clearTaskGateLocked 清除任务的暂停门闸并同步 Active.Paused；调用方必须持有 s.mu。
// 在任务结束、取消或从队列移除时调用，保证下次运行拿到全新门闸，不继承暂停态。
// bus 更新同样必须在锁内完成，避免与 PauseTask 的写回顺序错乱。
// ClearActivePaused 会移除从未有过真实进度的占位 active 条目：排队任务暂停后
// 取消/删除时引擎从未启动，只有这里能清理，否则会残留空记录。
func (s *Scheduler) clearTaskGateLocked(entry *taskEntry) {
	if entry.gate == nil {
		return
	}
	entry.gate.Resume() // 唤醒可能阻塞在 Wait 的 goroutine，避免泄漏
	entry.gate = nil
	if s.bus != nil {
		s.bus.ClearActivePaused(entry.task.ID)
	}
}

// Status 返回任务状态："idle" | "queued" | "running"；未知任务按 idle 处理。
func (s *Scheduler) Status(taskID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.tasks[taskID]; entry != nil {
		return entry.status
	}
	return statusIdle
}

// NextRun 返回已计算的下次运行时间（本地时区）；未知或尚未计算时返回 false。
func (s *Scheduler) NextRun(taskID string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.tasks[taskID]
	if entry == nil || entry.next.IsZero() {
		return time.Time{}, false
	}
	return entry.next.In(time.Local), true
}

// loop 是调度循环：到点触发与周期重载。
func (s *Scheduler) loop(ctx context.Context) {
	defer s.wg.Done()

	ticker := time.NewTicker(s.tick)
	defer ticker.Stop()
	reloadTicker := time.NewTicker(s.reloadInterval)
	defer reloadTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.shutdown()
			return
		case <-ticker.C:
			s.checkDue()
			s.dispatch(ctx)
		case <-reloadTicker.C:
			s.reload(ctx)
		case <-s.notify:
			s.dispatch(ctx)
		}
	}
}

// checkDue 触发所有到点的启用任务。按任务 ID 排序保证顺序稳定。
func (s *Scheduler) checkDue() {
	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.pausedLocked() {
		return
	}

	ids := make([]string, 0, len(s.tasks))
	for id := range s.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		entry := s.tasks[id]
		if entry == nil || entry.status != statusIdle || !entry.task.Enabled || entry.next.IsZero() {
			continue
		}
		if entry.next.After(now) {
			continue
		}
		s.enqueueLocked(id)
	}
}

// reload 重载任务列表：新增任务参与调度，删除任务移除，已空闲任务的计划变化后重算。
func (s *Scheduler) reload(ctx context.Context) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		s.logWarn("重新加载任务列表失败: %v", err)
		return
	}

	s.mu.Lock()
	known := make(map[string]bool, len(s.tasks))
	for id := range s.tasks {
		known[id] = true
	}
	s.mu.Unlock()

	// 只对新增任务读取状态；避免与正在写 task_state 的 worker 争抢数据库连接时持锁。
	states := make(map[string]config.TaskState)
	for _, task := range tasks {
		if known[task.ID] {
			continue
		}
		state, stateErr := s.store.GetTaskState(ctx, task.ID)
		if stateErr != nil {
			if !errors.Is(stateErr, config.ErrNotFound) {
				s.logWarn("读取任务 %s 的状态失败: %v", task.ID, stateErr)
			}
			continue
		}
		states[task.ID] = state
	}

	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}

	seen := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		seen[task.ID] = true
		entry, ok := s.tasks[task.ID]
		if !ok {
			state := states[task.ID]
			entry = &taskEntry{task: task, status: statusIdle, lastRun: parseStoredTime(state.LastRun)}
			next, isDue, planErr := planInitial(task, state, now)
			if planErr != nil {
				s.logWarn("任务 %s 的计划 %q 无效，暂不自动运行: %v", task.ID, task.Schedule, planErr)
			}
			entry.next = next
			if isDue {
				switch {
				case !task.Enabled:
					if fallback, err := NextRun(task.Schedule, task.ScheduleDays, now, entry.lastRun); err == nil {
						entry.next = fallback
					}
				case s.pausedLocked():
					// 暂停期间不自动入队；保留已到点状态，Resume 后触发。
					entry.next = now
				default:
					entry.next = time.Time{}
					s.tasks[task.ID] = entry
					s.enqueueLocked(task.ID)
					continue
				}
			}
			s.tasks[task.ID] = entry
			continue
		}

		entry.removed = false
		scheduleChanged := entry.task.Schedule != task.Schedule || entry.task.ScheduleDays != task.ScheduleDays
		entry.task = task
		if !scheduleChanged || entry.status != statusIdle {
			continue
		}

		next, err := NextRun(task.Schedule, task.ScheduleDays, now, entry.lastRun)
		if err != nil {
			s.logWarn("任务 %s 的计划 %q 无效，暂不自动运行: %v", task.ID, task.Schedule, err)
			entry.next = time.Time{}
			continue
		}
		entry.next = next
		if task.Enabled && !next.After(now) {
			if s.pausedLocked() {
				entry.next = now
			} else {
				s.enqueueLocked(task.ID)
			}
		}
	}

	for id, entry := range s.tasks {
		if seen[id] {
			continue
		}
		switch entry.status {
		case statusRunning:
			// 不打断正在运行的任务，等它结束后从内存表移除。
			entry.removed = true
			s.logInfo("任务 %s 已被删除，等待当前运行结束", id)
		case statusQueued:
			s.removeQueuedLocked(id)
			entry.status = statusIdle
			s.clearTaskGateLocked(entry)
			delete(s.tasks, id)
			s.logInfo("任务 %s 已被删除，已从队列移除", id)
		default:
			delete(s.tasks, id)
			s.logInfo("任务 %s 已被删除", id)
		}
	}
}

// dispatch 把队列中的任务全部派发为独立 goroutine；任务之间不设并发上限。
func (s *Scheduler) dispatch(ctx context.Context) {
	for {
		job, ok := s.take(ctx)
		if !ok {
			return
		}
		s.wg.Add(1)
		go func(job *runJob) {
			defer s.wg.Done()
			s.run(job)
		}(job)
	}
}

// take 原子地出队并把任务置为 running；队列为空时立即返回。
func (s *Scheduler) take(ctx context.Context) (*runJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || ctx.Err() != nil {
		return nil, false
	}

	for len(s.queue) > 0 {
		taskID := s.queue[0]
		s.queue = s.queue[1:]
		entry := s.tasks[taskID]
		if entry == nil || entry.status != statusQueued {
			continue
		}

		runCtx, cancel := context.WithCancel(ctx)
		// 每次运行都创建新门闸（结束后清空），因此运行中 PauseTask 总能找到
		// 已注入 context 的门闸；queued 期间若已被暂停则沿用那个门闸，
		// 一旦 dispatch 即冻结，直到 ResumeTask 或 ctx 取消（取消优先）。
		if entry.gate == nil {
			entry.gate = taskpause.New()
		}
		runCtx = taskpause.WithGate(runCtx, entry.gate)
		entry.status = statusRunning
		entry.next = time.Time{}
		entry.cancel = cancel
		entry.done = make(chan struct{})
		return &runJob{
			entry:     entry,
			task:      entry.task,
			ctx:       runCtx,
			cancel:    cancel,
			startedAt: s.now().UTC(),
		}, true
	}
	return nil, false
}

// run 执行任务并持久化结果。状态在写库期间保持 running，Cancel 会等到写库完成。
func (s *Scheduler) run(job *runJob) {
	task := job.task
	s.logInfo("任务 %s 开始运行", task.ID)

	err := s.runner.RunTask(job.ctx, task)
	cancelled := job.ctx.Err() != nil
	job.cancel()

	finishedAt := s.now()
	elapsed := finishedAt.Sub(job.startedAt)
	if elapsed < 0 {
		elapsed = 0
	}

	status := runStatusDone
	lastError := ""
	switch {
	case cancelled:
		status = runStatusCancelled
	case err != nil:
		status = runStatusError
		lastError = err.Error()
	}

	s.mu.Lock()
	removed := job.entry.removed
	currentTask := job.entry.task
	s.mu.Unlock()

	// 运行期间计划可能被修改；下次运行时间按最新配置计算。
	next := s.nextAfterRun(currentTask, job.startedAt, finishedAt, status)
	if !removed {
		s.writeState(task.ID, job.startedAt, elapsed, status, lastError, next)
	}

	s.mu.Lock()
	entry := job.entry
	entry.status = statusIdle
	entry.cancel = nil
	entry.lastRun = job.startedAt
	entry.next = next
	s.clearTaskGateLocked(entry)
	if entry.removed {
		delete(s.tasks, task.ID)
	}
	if entry.done != nil {
		close(entry.done)
		entry.done = nil
	}
	s.mu.Unlock()

	switch status {
	case runStatusDone:
		s.logInfo("任务 %s 运行完成，用时 %s", task.ID, elapsed)
	case runStatusCancelled:
		s.logWarn("任务 %s 运行已取消", task.ID)
	default:
		s.logError("任务 %s 运行失败: %v", task.ID, err)
	}
	// 状态已转回 idle，通知 app 层检查是否整体空闲；回调非阻塞。
	s.notifyIdle()
}

// nextAfterRun 按规则计算运行结束后的下次运行时间。
// 取消的任务不保留已经到点的时间，避免 Cancel 后立刻自动重跑；间隔任务
// 已超时时从当前时间起算下一个间隔，而不是永久置零。
func (s *Scheduler) nextAfterRun(task config.Task, startedAt, now time.Time, status string) time.Time {
	if status == runStatusCancelled {
		next, err := nextRunAfterCancel(task, startedAt, now)
		if err != nil {
			s.logWarn("任务 %s 取消后无法计算下次运行时间: %v", task.ID, err)
			return time.Time{}
		}
		return next
	}
	next, err := NextRun(task.Schedule, task.ScheduleDays, now, startedAt)
	if err != nil {
		s.logWarn("任务 %s 的计划 %q 无效，无法计算下次运行时间: %v", task.ID, task.Schedule, err)
		return time.Time{}
	}
	return next
}

// nextRunAfterCancel 计算取消后的下次运行时间。固定时间任务取当前时间之后
// 的下一个有效时刻；间隔任务若 lastRun+interval 已过，则从 now 起算一个
// 完整间隔，避免取消后立即被 checkDue 重新入队，也不会永久停止调度。
func nextRunAfterCancel(task config.Task, lastRun, now time.Time) (time.Time, error) {
	spec, err := parseSchedule(task.Schedule)
	if err != nil {
		return time.Time{}, err
	}
	if spec.kind == scheduleInterval {
		if !lastRun.IsZero() {
			if candidate := lastRun.Add(spec.interval); candidate.After(now) {
				return candidate, nil
			}
		}
		return now.Add(spec.interval), nil
	}
	next, err := NextRun(task.Schedule, task.ScheduleDays, now, lastRun)
	if err != nil {
		return time.Time{}, err
	}
	if !next.After(now) {
		return time.Time{}, errors.New("无法计算取消后的下次固定时间")
	}
	return next, nil
}

// writeState 写入 task_state；失败只记日志。
func (s *Scheduler) writeState(taskID string, startedAt time.Time, elapsed time.Duration, status, lastError string, next time.Time) {
	state := config.TaskState{
		TaskID:        taskID,
		LastRun:       startedAt.UTC().Format(time.RFC3339),
		LastStatus:    status,
		LastElapsedMS: elapsed.Milliseconds(),
		LastError:     lastError,
	}
	if !next.IsZero() {
		state.NextRun = next.UTC().Format(time.RFC3339)
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateWriteTimeout)
	defer cancel()
	if err := s.store.SetTaskState(ctx, state); err != nil {
		s.logError("写入任务 %s 状态失败: %v", taskID, err)
	}
}

// enqueueLocked 在持有 s.mu 时入队；同一任务永不重复入队。
func (s *Scheduler) enqueueLocked(taskID string) bool {
	entry := s.tasks[taskID]
	if entry == nil || entry.status != statusIdle || s.closed {
		return false
	}
	entry.status = statusQueued
	entry.next = time.Time{}
	s.queue = append(s.queue, taskID)
	s.logInfo("任务 %s 已加入运行队列", taskID)
	s.signal()
	return true
}

// removeQueuedLocked 从队列中移除指定任务；不存在时无操作。
func (s *Scheduler) removeQueuedLocked(taskID string) {
	for i, id := range s.queue {
		if id == taskID {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			return
		}
	}
}

// shutdown 停止接收任务、清空队列并取消所有运行中的任务。
func (s *Scheduler) shutdown() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	for _, taskID := range s.queue {
		if entry := s.tasks[taskID]; entry != nil && entry.status == statusQueued {
			entry.status = statusIdle
			s.clearTaskGateLocked(entry)
		}
	}
	s.queue = nil
	for _, entry := range s.tasks {
		if entry.status == statusRunning && entry.cancel != nil {
			entry.cancel()
		}
	}
	s.mu.Unlock()

	s.signal()
	s.logInfo("调度器已停止")
}

// signal 非阻塞唤醒调度循环，立即派发队列。
func (s *Scheduler) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *Scheduler) logInfo(format string, args ...any) {
	if s.log != nil {
		s.log.Info(format, args...)
	}
}

func (s *Scheduler) logWarn(format string, args ...any) {
	if s.log != nil {
		s.log.Warn(format, args...)
	}
}

func (s *Scheduler) logError(format string, args ...any) {
	if s.log != nil {
		s.log.Error(format, args...)
	}
}

// planInitial 计算启动/新增任务时的首次调度。
// 返回的 next 为零值时表示应立即入队（due 为 true）。
func planInitial(task config.Task, state config.TaskState, now time.Time) (time.Time, bool, error) {
	spec, err := parseSchedule(task.Schedule)
	if err != nil {
		return time.Time{}, false, err
	}

	lastRun := parseStoredTime(state.LastRun)

	if spec.kind == scheduleInterval {
		if lastRun.IsZero() {
			return time.Time{}, true, nil
		}
		next := lastRun.Add(spec.interval)
		if !next.After(now) {
			return time.Time{}, true, nil
		}
		return next, false, nil
	}

	// 固定时间：先校验 days，即使使用数据库中的 next_run 也不放过非法配置。
	allowed, err := parseDays(task.ScheduleDays)
	if err != nil {
		return time.Time{}, false, err
	}
	// 只信任仍符合当前 schedule/days 的存储值；修改计划后重启时，旧
	// next_run 不能让任务按旧时刻运行，也不能错误触发补跑。
	if next, ok := parseStoredTimeOK(state.NextRun); ok && matchesFixedSchedule(spec, allowed, next) {
		if next.After(now) {
			return next, false, nil
		}
		if now.Sub(next) <= catchUpWindow {
			return time.Time{}, true, nil
		}
	}

	next, err := NextRun(task.Schedule, task.ScheduleDays, now, time.Time{})
	if err != nil {
		return time.Time{}, false, err
	}
	return next, false, nil
}

// matchesFixedSchedule 判断已存储的 next_run 是否正好是当前固定计划允许的
// 时刻之一（同一天、同 HH:MM、星期被 schedule_days 允许）。
func matchesFixedSchedule(spec scheduleSpec, allowed [7]bool, next time.Time) bool {
	if spec.kind != scheduleFixed || !allowed[next.In(time.Local).Weekday()] {
		return false
	}
	local := next.In(time.Local)
	for _, t := range spec.times {
		candidate := time.Date(local.Year(), local.Month(), local.Day(),
			t.hour, t.minute, 0, 0, time.Local)
		if local.Equal(candidate) {
			return true
		}
	}
	return false
}

// parseStoredTime 解析数据库中的 RFC3339 时间；空值或非法值返回零值。
func parseStoredTime(value string) time.Time {
	t, ok := parseStoredTimeOK(value)
	if !ok {
		return time.Time{}
	}
	return t
}

func parseStoredTimeOK(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}
