package restorejob

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"autobackup/internal/backup/full"
	incrrestore "autobackup/internal/backup/incr/restore"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/scheduler"
	"autobackup/internal/state"
	"autobackup/internal/taskpause"
	"autobackup/internal/util"
)

// ErrBackupRunning 表示当前有备份正在运行或排队，不能开始恢复。
var ErrBackupRunning = errors.New("有备份正在运行或排队，暂不能开始恢复")

// ErrRepairJobActive 表示同一任务有校验/修复/重建/清理作业在排队或运行中。
var ErrRepairJobActive = errors.New("该任务有校验/修复作业在排队或运行中，暂不能开始恢复")

const (
	// maxJobs 是内存中保留的作业数（含排队/运行中的作业）。
	maxJobs = 100
	// backupPollInterval 是等待运行中备份结束的轮询间隔。
	backupPollInterval = time.Second
	// progressPollInterval 是把 state.Bus 的进度复制到作业的间隔。
	progressPollInterval = 350 * time.Millisecond
	// exportActiveInterval 是导出作业向 state.Bus 上报进度的最小间隔；导出按
	// 1MB 块读写，不节流会让 SSE 反复序列化整个状态快照。
	exportActiveInterval = 200 * time.Millisecond
	// indexTimeout 限制 Submit 阶段读取索引库的时间。
	indexTimeout = 15 * time.Second
)

// Options 是恢复作业管理器的构造参数。
type Options struct {
	DataDir string // {data-dir}，用于 index/ 与 locks/
	Store   *config.Store
	Sched   *scheduler.Scheduler
	Log     *logfile.Logger
	Bus     *state.Bus
	Now     func() time.Time
	// RepairActive 返回任务是否有排队/运行中的校验/修复/重建/清理作业；
	// 由 app 层注入 repairjob.Manager.ActiveTask，避免包之间循环依赖。
	RepairActive func(taskID string) bool
	// Coordinator 是跨管理器的按任务作业登记器；为 nil 时退化为仅依赖
	// RepairActive 检查（测试或独立使用）。
	Coordinator JobCoordinator
}

// restoreConflictError 是恢复提交与校验/修复作业冲突时的错误。Web 层只把
// ErrBackupRunning 映射为 409；这里同时匹配 ErrRepairJobActive 与
// ErrBackupRunning，既保留准确文案，又不扩大 web 层改动。
type restoreConflictError struct {
	taskID string
}

func (e *restoreConflictError) Error() string {
	return fmt.Sprintf("任务 %s 有校验/修复/重建/清理作业正在排队或运行，暂不能开始恢复", e.taskID)
}

func (e *restoreConflictError) Is(target error) bool {
	return target == ErrRepairJobActive || target == ErrBackupRunning
}

// jobEntry 是队列中的作业及其执行所需的私有字段；字段由 Manager.mu 保护。
type jobEntry struct {
	job              Job
	task             config.Task
	indexDir         string // 索引目录；自定义恢复源指向 restore-cache，空表示 data-dir/index
	versionID        int64
	versionTimestamp string
	paths            []string
	cancel           context.CancelFunc
	done             chan struct{}
	// gate 是任务级暂停门闸，首次暂停时懒创建，终态时由 clearTaskGateLocked 清理。
	// 与调度器一致，恢复/导出与备份共用 task_id，门闸经 take 注入作业上下文。
	gate *taskpause.Gate
	// coordHeld 表示该作业已在共享协调器中登记，终态时需要 End；由
	// Manager.mu 保护，避免重复释放。
	coordHeld bool
	// activeStarted/activeAt 只用于导出作业上报 state.Active：前者是作业
	// 开始运行时刻，后者是上次上报时刻（节流用）。仅由 worker goroutine
	// 读写；activeStarted 非零表示已向 Bus 上报过导出条目。
	activeStarted time.Time
	activeAt      time.Time
}

// exportProgress 是导出作业上报到 state.Active 的进度快照。
type exportProgress struct {
	FilesTotal  int64
	FilesDone   int64
	BytesTotal  int64
	BytesDone   int64
	CurrentFile string
}

// Manager 串行执行恢复作业。所有导出方法并发安全。
type Manager struct {
	dataDir string
	store   *config.Store
	sched   *scheduler.Scheduler
	log     *logfile.Logger
	bus     *state.Bus
	now     func() time.Time
	// repairActive 由 app 注入；nil 表示未接线（测试或独立使用）。
	repairActive func(taskID string) bool
	// coordinator 是跨管理器的按任务作业登记器；nil 表示未接线。
	coordinator JobCoordinator

	startMu sync.Mutex
	wg      sync.WaitGroup

	mu        sync.Mutex
	jobs      map[string]*jobEntry
	order     []string // 按创建顺序排列的作业 ID
	queue     []*jobEntry
	lifecycle context.Context
	started   bool
	closed    bool
	// pausedScheduler 表示本管理器是否持有 "restore" 暂停引用；为 true 时
	// 调度器可能同时被其他 owner 暂停，释放只移除本管理器的引用。
	pausedScheduler bool
	notify          chan struct{}

	// customMu 保护自定义恢复源注册表；扫描可能较慢，不能占用 m.mu。
	customMu      sync.Mutex
	customSources map[string]*CustomSource
	customByPath  map[string]string
	// customScanMu 串行化扫描，避免同一目录被并发重建到同一个缓存路径。
	customScanMu sync.Mutex

	// idleNotify 在作业结束、管理器转回空闲后调用，供 app 层在全部作业
	// 空闲时回收内存；可为 nil，由 SetIdleNotify 注入。必须非阻塞。
	idleNotify func()
}

// New 构造恢复作业管理器，不做 IO。
func New(opts Options) *Manager {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Manager{
		dataDir:       opts.DataDir,
		store:         opts.Store,
		sched:         opts.Sched,
		log:           opts.Log,
		bus:           opts.Bus,
		now:           now,
		repairActive:  opts.RepairActive,
		coordinator:   opts.Coordinator,
		jobs:          make(map[string]*jobEntry),
		notify:        make(chan struct{}, 1),
		customSources: make(map[string]*CustomSource),
		customByPath:  make(map[string]string),
	}
}

// SetIdleNotify 注入“一次作业结束”回调，供 app 层在全部作业空闲时回收内存。
// 回调在作业收尾处调用，必须非阻塞；传 nil 取消通知。
func (m *Manager) SetIdleNotify(fn func()) {
	m.mu.Lock()
	m.idleNotify = fn
	m.mu.Unlock()
}

// Busy 报告是否有排队或运行中的恢复/导出作业。只读快照，供空闲回收判断使用。
func (m *Manager) Busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.jobs {
		if entry == nil {
			continue
		}
		if entry.job.Status == StatusQueued || entry.job.Status == StatusRunning {
			return true
		}
	}
	return false
}

// notifyIdle 在作业结束后非阻塞地通知空闲监控；回调由 app 注入。
func (m *Manager) notifyIdle() {
	m.mu.Lock()
	fn := m.idleNotify
	m.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// Start 非阻塞地启动串行 worker；只能调用一次。
func (m *Manager) Start(ctx context.Context) error {
	m.startMu.Lock()
	defer m.startMu.Unlock()

	if ctx == nil {
		return errors.New("恢复管理器的启动上下文不能为空")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("恢复管理器启动失败: %w", err)
	}
	if m.dataDir == "" {
		return errors.New("恢复管理器缺少数据目录")
	}
	if m.store == nil {
		return errors.New("恢复管理器缺少任务存储")
	}

	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return errors.New("恢复管理器已启动，不能重复启动")
	}
	if m.closed {
		m.mu.Unlock()
		return errors.New("恢复管理器已停止")
	}
	m.started = true
	m.lifecycle = ctx
	m.mu.Unlock()

	// 上次进程的临时索引与内存注册表都已失效，启动时一并清理。必须放在
	// started/closed 检查之后，重复 Start 不能清掉正在使用的缓存。
	m.resetCustomSources()

	m.wg.Add(1)
	go m.worker(ctx)
	return nil
}

// Wait 等待 worker 退出。
func (m *Manager) Wait() {
	m.wg.Wait()
}

// DataDir 返回数据目录。Web 层用它在不重复拼路径的情况下定位
// {data-dir}/index 下的索引库。
func (m *Manager) DataDir() string {
	return m.dataDir
}

// Submit 校验请求并加入恢复队列。返回作业、用户可读的错误消息与 error；
// 成功时消息为空。第一个作业入队时会暂停调度器。
func (m *Manager) Submit(req SubmitRequest) (*Job, string, error) {
	// 在业务边界先检查管理器依赖，用类型标记表达“内部配置故障”，避免 Web 层
	// 靠“缺少数据目录”等中文文案判断 500。buildEntry 内的同类检查仍保留，
	// 便于其他入口直接复用。
	if strings.TrimSpace(m.dataDir) == "" {
		err := util.MarkInternal(errors.New("恢复管理器缺少数据目录"))
		return nil, err.Error(), err
	}
	if m.store == nil {
		err := util.MarkInternal(errors.New("任务存储未配置"))
		return nil, err.Error(), err
	}
	entry, err := m.buildEntry(req)
	if err != nil {
		return nil, err.Error(), err
	}
	if m.repairActive != nil && m.repairActive(entry.job.TaskID) {
		conflict := &restoreConflictError{taskID: entry.job.TaskID}
		return nil, conflict.Error(), conflict
	}
	if m.sched != nil {
		busy, busyErr := m.backupsBusy(context.Background())
		if busyErr != nil {
			return nil, "检查备份状态失败", util.MarkInternal(busyErr)
		}
		if busy {
			return nil, ErrBackupRunning.Error(), fmt.Errorf("%w：任务 %s", ErrBackupRunning, entry.job.TaskID)
		}
	}

	m.mu.Lock()
	if m.closed || (m.lifecycle != nil && m.lifecycle.Err() != nil) {
		m.mu.Unlock()
		return nil, "恢复管理器已停止", util.MarkInternal(errors.New("恢复管理器已停止"))
	}
	// 共享协调器是跨管理器的最终互斥点：即使修复作业在 repairActive
	// 预检之后才登记，这里也会拒绝，避免两者同时运行。
	if m.coordinator != nil {
		if !m.coordinator.TryBegin(entry.job.TaskID, coordinatorKindRestore) {
			m.mu.Unlock()
			conflict := &restoreConflictError{taskID: entry.job.TaskID}
			return nil, conflict.Error(), conflict
		}
		entry.coordHeld = true
	}
	m.jobs[entry.job.ID] = entry
	m.order = append(m.order, entry.job.ID)
	m.queue = append(m.queue, entry)
	m.trimLocked()
	m.pauseSchedulerLocked()
	// worker 可能在解锁后立刻修改作业状态，快照必须在锁内完成。
	job := cloneJob(entry.job)
	m.mu.Unlock()

	m.signal()
	m.logInfo("[恢复] 作业 %s 已提交：任务 %s，类型 %s，版本 %s，目标 %s",
		job.ID, job.TaskID, job.TaskType, job.Version, job.TargetDir)

	return &job, "", nil
}

// Get 返回作业快照。
func (m *Manager) Get(jobID string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.jobs[jobID]
	if entry == nil {
		return Job{}, false
	}
	return cloneJob(entry.job), true
}

// Cancel 取消作业：排队中的直接标记取消并移出队列；运行中的取消执行上下文
// 并等待其结束。返回作业是否存在。
func (m *Manager) Cancel(jobID string) bool {
	m.mu.Lock()
	entry := m.jobs[jobID]
	if entry == nil {
		m.mu.Unlock()
		return false
	}

	switch entry.job.Status {
	case StatusQueued:
		m.removeQueuedLocked(entry)
		entry.job.Status = StatusCancelled
		entry.job.Phase = string(StatusCancelled)
		entry.job.Error = ""
		entry.job.FinishedAt = formatTime(m.now())
		close(entry.done)
		m.clearTaskGateLocked(entry)
		m.releaseCoordLocked(entry)
		m.resumeIfIdleLocked()
		m.mu.Unlock()
		m.logWarn("[恢复] 作业 %s 已从队列取消", jobID)
		m.notifyIdle()
		return true
	case StatusRunning:
		cancel := entry.cancel
		done := entry.done
		m.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
		return true
	default:
		m.mu.Unlock()
		return true
	}
}

// PauseTask 暂停指定恢复/导出作业：作业必须存在且处于 running 或 queued 状态。
// 门闸在首次暂停时懒创建；queued 作业暂停后，一旦被 take 派发注入门闸即冻结。
// 同时把 bus 中该任务的 Active.Paused 置为 true。返回是否成功暂停。
func (m *Manager) PauseTask(jobID string) bool {
	m.mu.Lock()
	entry := m.jobs[jobID]
	if entry == nil || (entry.job.Status != StatusRunning && entry.job.Status != StatusQueued) {
		m.mu.Unlock()
		return false
	}
	if entry.gate == nil {
		entry.gate = taskpause.New()
	}
	entry.gate.Pause()
	// 必须在持有 m.mu 时更新 bus：finish 结束时会持同一把锁清门闸并写
	// paused=false，若这里解锁后再写 true，会把已结束作业的暂停态永久写回，
	// 而门闸已为 nil，ResumeTask 再也无法清除。
	if m.bus != nil {
		m.bus.SetActivePaused(entry.job.TaskID, true)
	}
	m.mu.Unlock()

	m.logInfo("[恢复] 作业 %s 已暂停", jobID)
	return true
}

// ResumeTask 恢复指定恢复/导出作业：取消其门闸的暂停状态，并清除 Active.Paused。
// 作业不存在或没有暂停门闸时返回 false。
func (m *Manager) ResumeTask(jobID string) bool {
	m.mu.Lock()
	entry := m.jobs[jobID]
	if entry == nil || entry.gate == nil || !entry.gate.IsPaused() {
		m.mu.Unlock()
		return false
	}
	entry.gate.Resume()
	// 与 PauseTask 相同，bus 更新必须在 m.mu 内完成，保持与门闸状态的顺序一致。
	if m.bus != nil {
		m.bus.SetActivePaused(entry.job.TaskID, false)
	}
	m.mu.Unlock()

	m.logInfo("[恢复] 作业 %s 已继续", jobID)
	return true
}

// IsPaused 返回指定恢复/导出作业当前是否处于任务级暂停状态。
func (m *Manager) IsPaused(jobID string) bool {
	m.mu.Lock()
	entry := m.jobs[jobID]
	var gate *taskpause.Gate
	if entry != nil {
		gate = entry.gate
	}
	m.mu.Unlock()
	return gate != nil && gate.IsPaused()
}

// clearTaskGateLocked 清除作业的暂停门闸并同步 Active.Paused；调用方必须持有 m.mu。
// 在作业结束、取消或从队列移除时调用，保证下次运行拿到全新门闸，不继承暂停态。
// bus 更新同样必须在锁内完成，避免与 PauseTask 的写回顺序错乱。
// ClearActivePaused 会移除从未有过真实进度的占位 active 条目：排队作业暂停后
// 取消时引擎从未启动，只有这里能清理，否则会残留空记录。
//
// 注意：Active 暂停标志按 TaskID 键控，恢复/导出与备份共用 task_id；但恢复
// 期间调度器全局暂停，不会有备份活跃条目，因此这里按作业 TaskID 清理即可。
func (m *Manager) clearTaskGateLocked(entry *jobEntry) {
	if entry.gate == nil {
		return
	}
	entry.gate.Resume() // 唤醒可能阻塞在 Wait 的 goroutine，避免泄漏
	entry.gate = nil
	if m.bus != nil {
		m.bus.ClearActivePaused(entry.job.TaskID)
	}
}

// worker 串行取出并执行作业，直到生命周期上下文结束。
func (m *Manager) worker(ctx context.Context) {
	defer m.wg.Done()
	for {
		entry, jobCtx, ok := m.take(ctx)
		if !ok {
			break
		}
		m.run(jobCtx, entry)
	}
	m.shutdown()
}

// take 取出队首作业并置为 running；队列为空时等待通知。
func (m *Manager) take(ctx context.Context) (*jobEntry, context.Context, bool) {
	for {
		m.mu.Lock()
		if m.closed || ctx.Err() != nil {
			m.mu.Unlock()
			return nil, nil, false
		}
		if len(m.queue) > 0 {
			entry := m.queue[0]
			m.queue = m.queue[1:]
			if entry == nil || entry.job.Status != StatusQueued {
				m.mu.Unlock()
				continue
			}
			jobCtx, cancel := context.WithCancel(ctx)
			// 每次运行都创建新门闸（结束后清空），因此运行中 PauseTask 总能找到
			// 已注入 context 的门闸；queued 期间若已被暂停则沿用那个门闸，
			// 一旦派发即冻结，直到 ResumeTask 或 ctx 取消（取消优先）。
			if entry.gate == nil {
				entry.gate = taskpause.New()
			}
			jobCtx = taskpause.WithGate(jobCtx, entry.gate)
			entry.cancel = cancel
			entry.job.Status = StatusRunning
			entry.job.Phase = "waiting"
			entry.job.StartedAt = formatTime(m.now())
			m.mu.Unlock()
			return entry, jobCtx, true
		}
		m.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, nil, false
		case <-m.notify:
		}
	}
}

// run 执行一个恢复作业：等待运行中的备份 → 获取任务锁 → 调用恢复引擎。
func (m *Manager) run(ctx context.Context, entry *jobEntry) {
	if err := m.waitForBackups(ctx, entry.job.TaskID); err != nil {
		m.finish(ctx, entry, restoreResult{}, err)
		return
	}
	if err := ctx.Err(); err != nil {
		m.finish(ctx, entry, restoreResult{}, err)
		return
	}

	lock, err := m.lockTask(entry.job.TaskID)
	if err != nil {
		m.finish(ctx, entry, restoreResult{}, err)
		return
	}

	phase := "restoring"
	if entry.job.ExportZip {
		phase = "exporting"
	}
	m.setPhase(entry, phase)
	if entry.job.ExportZip {
		// 导出引擎不写 state.Active，这里补一条入口记录，让系统状态页立刻
		// 看到“导出中”；结束时由 finish 移除。
		entry.activeStarted = m.now()
		entry.activeAt = time.Time{}
		m.reportExportActive(entry, exportProgress{}, true)
		m.logInfo("[导出] 作业 %s 开始导出任务 %s（版本 %s）到 %s", entry.job.ID, entry.job.TaskID, entry.job.Version, entry.job.TargetDir)
	} else {
		m.logInfo("[恢复] 作业 %s 开始恢复任务 %s（版本 %s）", entry.job.ID, entry.job.TaskID, entry.job.Version)
	}

	pollCtx, stopPoll := context.WithCancel(ctx)
	pollDone := make(chan struct{})
	go m.pollProgress(pollCtx, entry, pollDone)

	result, restoreErr := m.execute(ctx, entry)

	stopPoll()
	<-pollDone
	m.unlockTask(lock)
	m.finish(ctx, entry, result, restoreErr)
}

// reportExportActive 把导出作业的进度写入 state.Active（Kind="export"），
// 供系统状态页展示。force=false 时按 exportActiveInterval 节流；只在 worker
// goroutine 内调用，无需 m.mu。
func (m *Manager) reportExportActive(entry *jobEntry, progress exportProgress, force bool) {
	if m.bus == nil {
		return
	}
	now := m.now()
	if !force && !entry.activeAt.IsZero() && now.Sub(entry.activeAt) < exportActiveInterval {
		return
	}
	entry.activeAt = now
	if entry.activeStarted.IsZero() {
		entry.activeStarted = now
	}
	m.bus.UpdateActive(state.Active{
		TaskID:      entry.job.TaskID,
		Kind:        "export",
		JobID:       entry.job.ID,
		Phase:       "exporting",
		FilesTotal:  progress.FilesTotal,
		FilesDone:   progress.FilesDone,
		BytesTotal:  progress.BytesTotal,
		BytesDone:   progress.BytesDone,
		CurrentFile: progress.CurrentFile,
		OutputPath:  entry.job.TargetDir,
		StartedAt:   entry.activeStarted.UTC().Format(time.RFC3339),
		// 导出只写目标 zip，写速率与已导出字节数一致。
		BytesWritten: progress.BytesDone,
	})
}

// restoreProgressReporter 返回一个把恢复引擎进度回调写入作业的闭包。
// 回调值直接取引擎报告计数，单调不减；对 entry.job 的写都在 m.mu 内，与
// Get()/copyProgress 的读取互斥。finish 最终以引擎报告覆盖，天然幂等。
func (m *Manager) restoreProgressReporter(entry *jobEntry) func(restored, skipped, bytes int64) {
	return func(restored, skipped, bytes int64) {
		m.mu.Lock()
		entry.job.Restored = restored
		entry.job.Skipped = skipped
		m.mu.Unlock()
	}
}

// restoreWarningReporter 返回一个把恢复引擎告警实时追加到作业的闭包。
// 追加在 m.mu 内完成；finish 以引擎报告整体替换 job.Warnings，避免重复追加。
func (m *Manager) restoreWarningReporter(entry *jobEntry) func(msg string) {
	return func(msg string) {
		m.mu.Lock()
		entry.job.Warnings = append(entry.job.Warnings, msg)
		m.mu.Unlock()
	}
}

// execute 调用全量或增量恢复引擎。
func (m *Manager) execute(ctx context.Context, entry *jobEntry) (restoreResult, error) {
	task := entry.task
	if entry.job.ExportZip {
		return m.exportVersion(ctx, entry)
	}
	// 恢复引擎的进度/告警回调把结果实时写入作业，供 UI 的“已恢复/已跳过/
	// 警告”卡片在长任务中持续更新；终态仍由 finish 以引擎报告覆盖。
	onProgress := m.restoreProgressReporter(entry)
	onWarning := m.restoreWarningReporter(entry)

	switch task.Type {
	case config.TaskTypeFull:
		report, err := full.Restore(ctx, full.RestoreOptions{
			ZipPath:    filepath.Join(task.TargetPath, entry.job.Version),
			TargetDir:  entry.job.TargetDir,
			Conflict:   entry.job.Conflict,
			TaskID:     task.ID,
			Kind:       "restore",
			JobID:      entry.job.ID,
			Log:        m.log,
			Bus:        m.bus,
			OnProgress: onProgress,
			OnWarning:  onWarning,
		})
		return restoreResult{
			restored: report.Files,
			skipped:  report.Skipped,
			bytes:    report.Bytes,
			warnings: report.Warnings,
		}, err
	case config.TaskTypeIncremental:
		engine := incrrestore.New(incrrestore.Options{
			IndexDir:   entry.indexDirOr(m.dataDir),
			TaskID:     task.ID,
			TargetDir:  entry.job.TargetDir,
			Conflict:   entry.job.Conflict,
			Kind:       "restore",
			JobID:      entry.job.ID,
			Log:        m.log,
			Bus:        m.bus,
			OnProgress: onProgress,
			OnWarning:  onWarning,
		})
		report, err := engine.Restore(ctx, incrrestore.Request{
			VersionID: entry.versionID,
			Paths:     entry.paths,
		}, task)
		return restoreResult{
			restored: report.Restored,
			skipped:  report.Skipped,
			bytes:    report.Bytes,
			warnings: report.Warnings,
			errs:     report.Errors,
		}, err
	default:
		return restoreResult{}, fmt.Errorf("任务 %s 的类型 %q 不受支持", task.ID, task.Type)
	}
}

// indexDirOr 返回作业使用的索引目录；自定义恢复源使用临时重建目录。
func (e *jobEntry) indexDirOr(dataDir string) string {
	if e.indexDir != "" {
		return e.indexDir
	}
	return filepath.Join(dataDir, "index")
}

// restoreResult 是引擎报告在作业层的统一表示。
type restoreResult struct {
	restored   int64
	skipped    int64
	bytes      int64
	exported   int64
	outputPath string
	warnings   []string
	errs       []string
}

// finish 写入最终状态、关闭完成信号，并在没有其他恢复作业时恢复调度器。
func (m *Manager) finish(ctx context.Context, entry *jobEntry, result restoreResult, restoreErr error) {
	status := StatusDone
	errText := ""
	switch {
	case ctx.Err() != nil:
		status = StatusCancelled
	case restoreErr != nil:
		status = StatusError
		errText = restoreErr.Error()
	case len(result.errs) > 0:
		status = StatusError
		errText = result.errs[0]
	}

	m.mu.Lock()
	job := &entry.job
	if job.Status != StatusRunning {
		// 运行中作业不会在别处被改为终态；这里只做防御。
		m.mu.Unlock()
		return
	}
	job.Restored = result.restored
	job.Skipped = result.skipped
	job.Exported = result.exported
	job.OutputPath = result.outputPath
	job.BytesDone = result.bytes
	if job.ExportZip {
		job.FilesDone = result.exported
	} else {
		job.FilesDone = result.restored + result.skipped
	}
	if job.FilesTotal < job.FilesDone {
		job.FilesTotal = job.FilesDone
	}
	if job.BytesTotal < job.BytesDone {
		job.BytesTotal = job.BytesDone
	}
	if len(result.warnings) > 0 {
		// 恢复与导出作业的每条警告都已由 OnWarning 实时流式写入 job.Warnings，
		// 且 result.warnings 就是引擎按同一顺序收集的终态列表（含末尾的截断
		// 汇总行）。这两类作业没有其他警告来源，因此以终态为准整体替换，
		// 避免再次 append 造成翻倍；内容与条数与改动前完全一致。
		// 未走流式回调的路径（result.warnings 非空但 job.Warnings 为空）仍由
		// 这里的替换写入，终态与逐条累积一致。
		job.Warnings = append([]string(nil), result.warnings...)
	}
	job.Status = status
	job.Phase = string(status)
	job.Error = errText
	job.FinishedAt = formatTime(m.now())
	snapshot := cloneJob(*job)
	close(entry.done)
	entry.cancel = nil
	m.clearTaskGateLocked(entry)
	m.releaseCoordLocked(entry)
	m.resumeIfIdleLocked()
	m.trimLocked()
	m.mu.Unlock()

	// 导出条目由本管理器上报，必须在这里移除；恢复引擎在自己的 defer 中
	// 已通过 clearActive 清理。放在锁外调用，避免与 ActiveByTask 轮询交叉。
	// 只在条目确实属于本作业时才删除，避免误删同任务的暂停占位记录。
	if entry.job.ExportZip && m.bus != nil {
		if active, ok := m.bus.ActiveByTask(entry.job.TaskID); ok && active.JobID == entry.job.ID {
			m.bus.RemoveActive(entry.job.TaskID)
		}
	}

	m.publishOutcome(snapshot, status, result, errText)
	switch status {
	case StatusDone:
		m.logInfo("[恢复] 作业 %s 完成 — 恢复 %d 个文件，跳过 %d，%d 字节",
			snapshot.ID, result.restored, result.skipped, result.bytes)
	case StatusCancelled:
		m.logWarn("[恢复] 作业 %s 已取消", snapshot.ID)
	default:
		m.logError("[恢复] 作业 %s 失败: %s", snapshot.ID, errText)
	}
	// 状态已落终态，通知 app 层检查是否整体空闲；回调非阻塞。
	m.notifyIdle()
}

// publishOutcome 把恢复/导出作业的结束摘要、警告与计数写入共享状态。
// finish 只在作业首次进入终态时调用，因此这里只发布一次。
func (m *Manager) publishOutcome(job Job, status Status, result restoreResult, errText string) {
	if m.bus == nil {
		return
	}
	label := "恢复"
	if job.ExportZip {
		label = "导出"
	}
	prefixed := make([]string, 0, len(job.Warnings))
	for _, warning := range job.Warnings {
		if strings.TrimSpace(warning) == "" {
			continue
		}
		prefixed = append(prefixed, fmt.Sprintf("[%s %s] %s", label, job.TaskID, warning))
	}

	message := fmt.Sprintf("[恢复] 作业 %s 完成 — 恢复 %d 个文件，跳过 %d，%d 字节",
		job.ID, result.restored, result.skipped, result.bytes)
	if job.ExportZip {
		message = fmt.Sprintf("[导出] 作业 %s 完成 — 导出 %d 个文件，%d 字节", job.ID, result.exported, result.bytes)
	}
	switch status {
	case StatusCancelled:
		message = fmt.Sprintf("[恢复] 作业 %s 已取消", job.ID)
	case StatusError:
		message = fmt.Sprintf("[恢复] 作业 %s 失败: %s", job.ID, errText)
	}

	errorCount := 0
	if status == StatusError {
		errorCount = len(result.errs)
		if errorCount == 0 {
			errorCount = 1
		}
	}
	m.bus.PublishResult(message, prefixed, errorCount)
}

// setPhase 更新运行中作业的阶段。
func (m *Manager) setPhase(entry *jobEntry, phase string) {
	m.mu.Lock()
	if entry.job.Status == StatusRunning {
		entry.job.Phase = phase
	}
	m.mu.Unlock()
}

// pollProgress 周期把 state.Bus 中本任务的恢复进度复制到作业。
func (m *Manager) pollProgress(ctx context.Context, entry *jobEntry, done chan<- struct{}) {
	defer close(done)
	m.copyProgress(entry)

	ticker := time.NewTicker(progressPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.copyProgress(entry)
		}
	}
}

// copyProgress 只取本任务且 phase=restoring/exporting 的活动条目，避免把
// 备份进度混入。恢复引擎与导出上报都写 Kind/JobID，但这里仍按 TaskID+phase
// 过滤，保持原有轮询语义不变。
func (m *Manager) copyProgress(entry *jobEntry) {
	if m.bus == nil {
		return
	}
	active, ok := m.bus.ActiveByTask(entry.job.TaskID)
	if !ok || (active.Phase != "restoring" && active.Phase != "exporting") {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if entry.job.Status != StatusRunning {
		return
	}
	entry.job.Phase = active.Phase
	entry.job.FilesTotal = active.FilesTotal
	entry.job.FilesDone = active.FilesDone
	entry.job.BytesTotal = active.BytesTotal
	entry.job.BytesDone = active.BytesDone
	entry.job.CurrentFile = active.CurrentFile
}

// waitForBackups 暂停调度器后等待运行中的备份结束。
//
// 等待范围：所有任务中状态为 running 或 queued 的备份，避免恢复与备份争抢
// 任务锁。轮询间隔 200ms，通过生命周期/作业上下文支持取消。
func (m *Manager) waitForBackups(ctx context.Context, taskID string) error {
	if m.sched == nil {
		return nil
	}

	ticker := time.NewTicker(backupPollInterval)
	defer ticker.Stop()
	logged := false
	for {
		busy, err := m.backupsBusy(ctx)
		if err != nil {
			return err
		}
		if !busy {
			return nil
		}
		if !logged {
			m.logInfo("[恢复] 等待任务 %s 的运行中备份结束", taskID)
			logged = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// backupsBusy 检查是否有任意 running/queued 备份；有则阻止恢复。
func (m *Manager) backupsBusy(ctx context.Context) (bool, error) {
	tasks, err := m.store.ListTasks(ctx)
	if err != nil {
		return false, fmt.Errorf("读取任务列表失败: %w", err)
	}
	for _, task := range tasks {
		status := m.sched.Status(task.ID)
		if status == "running" || status == "queued" {
			return true, nil
		}
	}
	return false, nil
}

// lockTask 获取任务运行锁；被其他备份/恢复占用时返回中文错误。
func (m *Manager) lockTask(taskID string) (fsutil.Lock, error) {
	lock, err := fsutil.NewLock(filepath.Join(m.dataDir, "locks", taskID+".lock"))
	if err != nil {
		return nil, fmt.Errorf("准备任务锁失败: %w", err)
	}
	if err := lock.Lock(); err != nil {
		_ = lock.Close()
		if errors.Is(err, fsutil.ErrLocked) {
			return nil, fmt.Errorf("任务 %s 正在运行，无法开始恢复（任务锁被占用）", taskID)
		}
		return nil, fmt.Errorf("获取任务锁失败: %w", err)
	}
	return lock, nil
}

// unlockTask 释放任务锁；失败只记日志，不影响恢复结果。
func (m *Manager) unlockTask(lock fsutil.Lock) {
	if lock == nil {
		return
	}
	if err := lock.Unlock(); err != nil {
		m.logWarn("释放任务锁失败: %v", err)
	}
	if err := lock.Close(); err != nil {
		m.logWarn("关闭任务锁失败: %v", err)
	}
}

// pauseSchedulerLocked 以 "restore" owner 暂停调度器；调用方必须持有 m.mu。
func (m *Manager) pauseSchedulerLocked() {
	if m.sched == nil || m.pausedScheduler {
		return
	}
	m.sched.AcquirePause("restore")
	m.pausedScheduler = true
}

// resumeIfIdleLocked 在没有排队/运行中的恢复作业时释放 "restore" 暂停引用；
// 其他 owner（如修复作业）仍持有时调度器保持暂停。
func (m *Manager) resumeIfIdleLocked() {
	if m.sched == nil || !m.pausedScheduler {
		return
	}
	for _, entry := range m.jobs {
		if entry.job.Status == StatusQueued || entry.job.Status == StatusRunning {
			return
		}
	}
	m.sched.ReleasePause("restore")
	m.pausedScheduler = false
}

// removeQueuedLocked 从队列移除指定作业指针。
func (m *Manager) removeQueuedLocked(entry *jobEntry) {
	for i, item := range m.queue {
		if item == entry {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			return
		}
	}
}

// releaseCoordLocked 释放作业在共享协调器中的登记；调用方必须持有 m.mu。
// 只有首次进入终态时才会真正释放，重复调用是安全的。
func (m *Manager) releaseCoordLocked(entry *jobEntry) {
	if entry == nil || !entry.coordHeld || m.coordinator == nil {
		return
	}
	m.coordinator.End(entry.job.TaskID)
	entry.coordHeld = false
}

// trimLocked 把内存中的作业裁剪到最近 maxJobs 个；只淘汰已结束的作业。
func (m *Manager) trimLocked() {
	for len(m.order) > maxJobs {
		removed := false
		for i, id := range m.order {
			entry := m.jobs[id]
			if entry == nil || terminal(entry.job.Status) {
				delete(m.jobs, id)
				m.order = append(m.order[:i], m.order[i+1:]...)
				removed = true
				break
			}
		}
		if !removed {
			return
		}
	}
}

// customIndexDirInUse 判断索引目录是否仍被排队或运行中的恢复作业使用。
// 用于重扫自定义目录/删除任务数据时保护作业正在读取的缓存。
func (m *Manager) customIndexDirInUse(dir string) bool {
	if dir == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.jobs {
		if entry == nil {
			continue
		}
		if entry.job.Status != StatusQueued && entry.job.Status != StatusRunning {
			continue
		}
		if entry.indexDir == dir {
			return true
		}
	}
	return false
}

// shutdown 在生命周期结束时取消剩余排队作业并标记管理器关闭。
func (m *Manager) shutdown() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	for _, entry := range m.queue {
		if entry == nil || entry.job.Status != StatusQueued {
			continue
		}
		entry.job.Status = StatusCancelled
		entry.job.Phase = string(StatusCancelled)
		entry.job.Error = "恢复管理器已停止"
		entry.job.FinishedAt = formatTime(m.now())
		close(entry.done)
		m.clearTaskGateLocked(entry)
		m.releaseCoordLocked(entry)
	}
	m.queue = nil
	m.resumeIfIdleLocked()
	m.mu.Unlock()
	m.signal()
	m.logInfo("恢复管理器已停止")
}

// signal 非阻塞唤醒等待队列的 worker。
func (m *Manager) signal() {
	select {
	case m.notify <- struct{}{}:
	default:
	}
}

// newJobID 生成作业 ID：8 字节随机数的十六进制；随机源失败时退回时间戳。
func newJobID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("job-%d", time.Now().UnixNano())
}

func (m *Manager) logInfo(format string, args ...any) {
	if m.log != nil {
		m.log.Info(format, args...)
	}
}

func (m *Manager) logWarn(format string, args ...any) {
	if m.log != nil {
		m.log.Warn(format, args...)
	}
}

func (m *Manager) logError(format string, args ...any) {
	if m.log != nil {
		m.log.Error(format, args...)
	}
}
