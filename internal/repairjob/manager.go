package repairjob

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

	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/orphan"
	"autobackup/internal/backup/incr/rebuild"
	"autobackup/internal/backup/incr/repair"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/scheduler"
	"autobackup/internal/state"
	"autobackup/internal/util"
)

const (
	// maxJobs 是内存中保留的作业数（含排队/运行中的作业）。
	maxJobs = 100
	// backupPollInterval 是等待运行中备份结束的轮询间隔。
	backupPollInterval = time.Second
)

// 提交阶段的错误分类；Web 层用 errors.Is 映射 HTTP 状态码。
var (
	// ErrManagerStopped 表示管理器已停止，无法提交新作业。
	ErrManagerStopped = errors.New("校验/修复管理器已停止")
	// ErrUnsupportedTask 表示任务类型不是 incremental。
	ErrUnsupportedTask = errors.New("仅增量任务支持校验修复")
	// ErrDuplicateJob 表示同一任务已有排队或运行中的作业。
	ErrDuplicateJob = errors.New("该任务已有校验/修复作业在排队或运行中")
	// ErrTaskBusy 表示任务正在备份或已在备份队列中。
	ErrTaskBusy = errors.New("任务正在备份，暂不能校验修复")
	// ErrRestoreJobActive 表示同一任务有恢复/导出作业在排队或运行中。
	ErrRestoreJobActive = errors.New("该任务有恢复/导出作业在排队或运行中，暂不能校验修复")
)

// repairConflictError 是校验修复提交与恢复作业冲突时的错误。Web 层只把
// ErrTaskBusy 映射为 409；这里同时匹配 ErrRestoreJobActive 与 ErrTaskBusy，
// 保留准确文案且不需要扩大 web 层改动。
type repairConflictError struct {
	taskID string
}

func (e *repairConflictError) Error() string {
	return fmt.Sprintf("任务 %s 有恢复/导出作业正在排队或运行，暂不能校验修复", e.taskID)
}

func (e *repairConflictError) Is(target error) bool {
	return target == ErrRestoreJobActive || target == ErrTaskBusy
}

// RunFunc 是校验/修复引擎入口，默认使用 repair.Run；测试可注入替身。
type RunFunc func(context.Context, repair.Options) (repair.Report, error)

// RebuildFunc 是索引重建引擎入口，默认使用 rebuild.Run。
type RebuildFunc func(context.Context, rebuild.Options) (rebuild.Report, error)

// CleanupFunc 是未记录卷清理入口，默认使用 orphan.Cleanup。
type CleanupFunc func(context.Context, orphan.CleanupOptions) (orphan.Result, error)

// Options 是维护作业管理器的构造参数。
type Options struct {
	DataDir string // {data-dir}，用于 index/ 与 locks/
	Store   *config.Store
	Sched   *scheduler.Scheduler
	Log     *logfile.Logger
	Bus     *state.Bus
	Now     func() time.Time
	// Run 可替换校验/修复引擎；为 nil 时使用 repair.Run。
	Run RunFunc
	// RunRebuild 可替换索引重建入口；为 nil 时使用 rebuild.Run。
	RunRebuild RebuildFunc
	// RunCleanup 可替换未记录卷清理入口；为 nil 时使用 orphan.Cleanup。
	RunCleanup CleanupFunc
	// RestoreActive 返回任务是否有排队/运行中的恢复/导出作业；由 app 层
	// 注入 restorejob.Manager.ActiveTask，避免包之间循环依赖。
	RestoreActive func(taskID string) bool
	// Coordinator 是跨管理器的按任务作业登记器；为 nil 时退化为仅依赖
	// RestoreActive 检查（测试或独立使用）。
	Coordinator JobCoordinator
}

// jobEntry 是队列中的作业及其执行所需的私有字段；字段由 Manager.mu 保护。
type jobEntry struct {
	job             Job
	task            config.Task
	names           []string
	others          []string
	cleanupMode     orphan.CleanupMode
	allowDList      bool
	reuseVerifyPlan bool
	cancel          context.CancelFunc
	done            chan struct{}
	// coordHeld 表示该作业已在共享协调器中登记，终态时需要 End；由
	// Manager.mu 保护，避免重复释放。
	coordHeld bool
}

// Manager 串行执行维护作业。所有导出方法并发安全。
type Manager struct {
	dataDir    string
	store      *config.Store
	sched      *scheduler.Scheduler
	log        *logfile.Logger
	bus        *state.Bus
	now        func() time.Time
	run        RunFunc
	runRebuild RebuildFunc
	runCleanup CleanupFunc
	// restoreActive 由 app 注入；nil 表示未接线。
	restoreActive func(taskID string) bool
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
	// pausedScheduler 表示本管理器是否持有 "repair" 暂停引用；为 true 时
	// 调度器可能同时被其他 owner 暂停，释放只移除本管理器的引用。
	pausedScheduler bool
	notify          chan struct{}

	// idleNotify 在作业结束、管理器转回空闲后调用，供 app 层在全部作业
	// 空闲时回收内存；可为 nil，由 SetIdleNotify 注入。必须非阻塞。
	idleNotify func()
}

// New 构造维护作业管理器，不做 IO。
func New(opts Options) *Manager {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	run := opts.Run
	if run == nil {
		run = repair.Run
	}
	runRebuild := opts.RunRebuild
	if runRebuild == nil {
		runRebuild = rebuild.Run
	}
	runCleanup := opts.RunCleanup
	if runCleanup == nil {
		runCleanup = orphan.Cleanup
	}
	return &Manager{
		dataDir:       opts.DataDir,
		store:         opts.Store,
		sched:         opts.Sched,
		log:           opts.Log,
		bus:           opts.Bus,
		now:           now,
		run:           run,
		runRebuild:    runRebuild,
		runCleanup:    runCleanup,
		restoreActive: opts.RestoreActive,
		coordinator:   opts.Coordinator,
		jobs:          make(map[string]*jobEntry),
		notify:        make(chan struct{}, 1),
	}
}

// SetIdleNotify 注入“一次作业结束”回调，供 app 层在全部作业空闲时回收内存。
// 回调在作业收尾处调用，必须非阻塞；传 nil 取消通知。
func (m *Manager) SetIdleNotify(fn func()) {
	m.mu.Lock()
	m.idleNotify = fn
	m.mu.Unlock()
}

// Busy 报告是否有排队或运行中的校验/修复/重建/清理作业。只读快照。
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
		return errors.New("校验/修复管理器的启动上下文不能为空")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("校验/修复管理器启动失败: %w", err)
	}
	if strings.TrimSpace(m.dataDir) == "" {
		return errors.New("校验/修复管理器缺少数据目录")
	}
	if m.store == nil {
		return errors.New("校验/修复管理器缺少任务存储")
	}

	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return errors.New("校验/修复管理器已启动，不能重复启动")
	}
	if m.closed {
		m.mu.Unlock()
		return errors.New("校验/修复管理器已停止")
	}
	m.started = true
	m.lifecycle = ctx
	m.mu.Unlock()

	m.wg.Add(1)
	go m.worker(ctx)
	return nil
}

// Wait 等待 worker 退出。
func (m *Manager) Wait() {
	m.wg.Wait()
}

// SubmitRequest 是一次维护作业提交请求。
type SubmitRequest struct {
	TaskID string
	Mode   Mode
	// Context 用于提交阶段的耗时操作（如 cleanup 的未记录卷分析）；
	// 为 nil 时使用 context.Background()。作业执行本身使用管理器生命周期
	// 派生的上下文，不受该字段影响。
	Context context.Context
	// Names 是待处理的未记录卷文件名；为空且 Others 也为空时处理全部。
	Names []string
	// Others 是未记录卷分析结果中 Report.Others 的相对路径，精确匹配；
	// 与 Names 的选择语义见 orphan.CleanupOptions。
	Others      []string
	CleanupMode orphan.CleanupMode
	// AllowDList 表示用户已确认可以把未记录的 dlist 一起隔离或删除；
	// 为 false 时存在未记录 dlist 直接拒绝清理。
	AllowDList bool
	// ReuseVerifyPlan 表示 repair 作业应优先复用上次 verify 落盘的块级修复
	// 计划（签名/TTL/磁盘一致性校验通过才命中，否则回退完整 inspect）。
	// 仅对 ModeRepair 生效；不传时保持原有全量扫描行为。
	ReuseVerifyPlan bool
}

// Submit 以任务 ID 与模式提交作业；等价于只填 TaskID/Mode 的 SubmitRequest。
// Web 的校验/修复接口使用该入口；清理/重建走 SubmitRequest。
func (m *Manager) Submit(taskID string, mode Mode) (*Job, error) {
	return m.SubmitRequest(SubmitRequest{TaskID: taskID, Mode: mode})
}

// SubmitRequest 提交维护请求并加入队列。同一任务已有排队或运行中的作业时
// 返回 ErrDuplicateJob。第一个作业入队时会暂停调度器。
//
// cleanup 模式在入队前同步分析未记录卷：存在未记录 dlist 时返回包装
// orphan.ErrProtected 的错误，没有可清理项时返回 orphan.ErrNothingToClean。
func (m *Manager) SubmitRequest(req SubmitRequest) (*Job, error) {
	taskID := strings.TrimSpace(req.TaskID)
	mode, err := normalizeMode(req.Mode)
	if err != nil {
		return nil, err
	}

	cleanupMode := orphan.CleanupMode("")
	if mode == ModeCleanup {
		cleanupMode, err = normalizeCleanupMode(req.CleanupMode)
		if err != nil {
			return nil, err
		}
	}

	entry, err := m.buildEntry(taskID, mode, req.Names, req.Others, cleanupMode)
	if err != nil {
		return nil, err
	}
	entry.allowDList = req.AllowDList
	entry.reuseVerifyPlan = req.ReuseVerifyPlan && mode == ModeRepair
	if m.restoreActive != nil && m.restoreActive(entry.job.TaskID) {
		return nil, &repairConflictError{taskID: entry.job.TaskID}
	}

	if mode == ModeCleanup {
		// 分析可能扫描大量卷，使用请求上下文以支持客户端断开时取消。
		submitCtx := req.Context
		if submitCtx == nil {
			submitCtx = context.Background()
		}
		report, err := m.AnalyzeOrphans(submitCtx, taskID)
		if err != nil {
			return nil, err
		}
		// 先用本次分析结果过滤客户端的 Names/Others，避免先接受作业、执行时
		// 才发现全部无效。两种选择都为空时仍按原语义处理全部 Items。
		selectAll := len(req.Names) == 0 && len(req.Others) == 0
		names, others := filterCleanupSelection(report, req.Names, req.Others)
		if selectAll {
			if len(report.Items) == 0 {
				return nil, orphan.ErrNothingToClean
			}
		} else if len(names) == 0 && len(others) == 0 {
			return nil, orphan.ErrNothingToClean
		}
		// 与 orphan.Cleanup 的选择语义保持一致：只有本次会处理 Items 才受
		// dlist 保护约束；只处理 Others 时不受影响。
		processItems := selectAll || len(names) > 0
		if processItems && report.Recoverable > 0 && !req.AllowDList {
			// BlockedReason 与 ErrProtected 语义一致，避免把两句近似文案拼接
			// 成重复的错误消息。用户显式允许后可以连同 dlist 一起处理。
			return nil, fmt.Errorf("%w", orphan.ErrProtected)
		}
		entry.names = names
		entry.others = others
	} else if err := m.ensureTaskIdle(taskID); err != nil {
		return nil, err
	}

	m.mu.Lock()
	if m.closed || (m.lifecycle != nil && m.lifecycle.Err() != nil) {
		m.mu.Unlock()
		return nil, ErrManagerStopped
	}
	if m.hasActiveTaskLocked(entry.job.TaskID) {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w：任务 %s", ErrDuplicateJob, entry.job.TaskID)
	}
	// 共享协调器是跨管理器的最终互斥点：即使恢复作业在 restoreActive
	// 预检之后才登记，这里也会拒绝，避免两者同时运行。
	if m.coordinator != nil {
		if !m.coordinator.TryBegin(entry.job.TaskID, coordinatorKindRepair) {
			m.mu.Unlock()
			return nil, &repairConflictError{taskID: entry.job.TaskID}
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
	m.logInfo("[修复] 作业 %s 已提交：任务 %s，模式 %s", job.ID, job.TaskID, job.Mode)

	return &job, nil
}

// Get 返回作业快照。
func (m *Manager) Get(jobID string) (*Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.jobs[jobID]
	if entry == nil {
		return nil, false
	}
	job := cloneJob(entry.job)
	return &job, true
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
		m.releaseCoordLocked(entry)
		m.resumeIfIdleLocked()
		m.mu.Unlock()
		m.logWarn("[修复] 作业 %s 已从队列取消", jobID)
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

// buildEntry 读取并校验任务，构造待入队作业。管理器配置/存储故障用
// util.MarkInternal 打标，Web 层据此返回 500 而不是依赖错误文案。
func (m *Manager) buildEntry(taskID string, mode Mode, names, others []string, cleanupMode orphan.CleanupMode) (*jobEntry, error) {
	if strings.TrimSpace(m.dataDir) == "" {
		return nil, util.MarkInternal(errors.New("校验/修复管理器缺少数据目录"))
	}
	if m.store == nil {
		return nil, util.MarkInternal(errors.New("任务存储未配置"))
	}

	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, errors.New("任务 ID 不能为空")
	}

	task, err := m.store.GetTask(context.Background(), taskID)
	if err != nil {
		if errors.Is(err, config.ErrNotFound) {
			return nil, fmt.Errorf("任务 %q 不存在: %w", taskID, config.ErrNotFound)
		}
		return nil, util.MarkInternal(fmt.Errorf("读取任务 %q 失败: %w", taskID, err))
	}
	if task.Type != config.TaskTypeIncremental {
		return nil, fmt.Errorf("%w：任务 %s 的类型为 %s", ErrUnsupportedTask, task.ID, task.Type)
	}

	return &jobEntry{
		task:        task,
		names:       append([]string{}, names...),
		others:      append([]string{}, others...),
		cleanupMode: cleanupMode,
		done:        make(chan struct{}),
		job: Job{
			ID:        newJobID(),
			TaskID:    task.ID,
			Mode:      mode,
			Status:    StatusQueued,
			Phase:     string(StatusQueued),
			Warnings:  []string{},
			CreatedAt: formatTime(m.now()),
		},
	}, nil
}

// filterCleanupSelection 用本次 Analyze 结果过滤清理选择：只保留真实存在于
// Report.Items 的卷名和 Report.Others 的相对路径，并保持请求顺序、去重。
// 客户端传入的未知名称/路径不会进入作业，避免执行阶段才发现全部跳过。
func filterCleanupSelection(report orphan.Report, names, others []string) ([]string, []string) {
	itemNames := make(map[string]struct{}, len(report.Items))
	for _, item := range report.Items {
		itemNames[item.Name] = struct{}{}
	}
	otherRels := make(map[string]struct{}, len(report.Others))
	for _, item := range report.Others {
		otherRels[item.Rel] = struct{}{}
	}

	validNames := make([]string, 0, len(names))
	seenNames := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, ok := itemNames[name]; !ok {
			continue
		}
		if _, ok := seenNames[name]; ok {
			continue
		}
		seenNames[name] = struct{}{}
		validNames = append(validNames, name)
	}

	validOthers := make([]string, 0, len(others))
	seenOthers := make(map[string]struct{}, len(others))
	for _, rel := range others {
		if _, ok := otherRels[rel]; !ok {
			continue
		}
		if _, ok := seenOthers[rel]; ok {
			continue
		}
		seenOthers[rel] = struct{}{}
		validOthers = append(validOthers, rel)
	}
	return validNames, validOthers
}

// normalizeMode 校验请求模式；空值按 repair 处理。
func normalizeMode(mode Mode) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(string(mode)))) {
	case "":
		return ModeRepair, nil
	case ModeVerify:
		return ModeVerify, nil
	case ModeRepair:
		return ModeRepair, nil
	case ModeRebuild:
		return ModeRebuild, nil
	case ModeCleanup:
		return ModeCleanup, nil
	default:
		return "", fmt.Errorf("模式 %q 无效：只支持 verify、repair、rebuild、cleanup", mode)
	}
}

// ensureTaskIdle 检查调度器中任务是否正在备份或排队等待备份。
func (m *Manager) ensureTaskIdle(taskID string) error {
	if m.sched == nil {
		return nil
	}
	status := m.sched.Status(taskID)
	if status == "running" || status == "queued" {
		return fmt.Errorf("%w：任务 %s", ErrTaskBusy, taskID)
	}
	return nil
}

// hasActiveTaskLocked 判断任务是否已有排队或运行中的作业；调用方必须持有 m.mu。
func (m *Manager) hasActiveTaskLocked(taskID string) bool {
	for _, entry := range m.jobs {
		if entry.job.TaskID != taskID {
			continue
		}
		if entry.job.Status == StatusQueued || entry.job.Status == StatusRunning {
			return true
		}
	}
	return false
}

// worker 串行取出并执行作业，直到生命周期上下文结束。
func (m *Manager) worker(ctx context.Context) {
	defer m.wg.Done()
	for {
		entry, jobCtx, ok := m.take(ctx)
		if !ok {
			break
		}
		m.runJob(jobCtx, entry)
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

// jobOutcome 汇总一次作业执行的结果；按 Mode 只使用其中的相关字段。
type jobOutcome struct {
	report   repair.Report
	warnings []string
	rebuild  *RebuildReport
	cleanup  *orphan.Result
	err      error
}

// runJob 执行一个作业：等待运行中的备份 → 获取任务锁 → 按模式调用对应引擎。
func (m *Manager) runJob(ctx context.Context, entry *jobEntry) {
	if err := m.waitForBackups(ctx, entry.job.TaskID); err != nil {
		m.finish(ctx, entry, jobOutcome{err: err})
		return
	}
	if err := ctx.Err(); err != nil {
		m.finish(ctx, entry, jobOutcome{err: err})
		return
	}

	lock, err := m.lockTask(entry.job.TaskID)
	if err != nil {
		m.finish(ctx, entry, jobOutcome{err: err})
		return
	}

	// 引擎会通过 Progress 覆盖阶段；这里先给出可读的初始阶段。
	m.setPhase(entry, string(entry.job.Mode))
	m.logInfo("[修复] 作业 %s 开始%s任务 %s", entry.job.ID, modeLabel(entry.job.Mode), entry.job.TaskID)

	var outcome jobOutcome
	switch entry.job.Mode {
	case ModeRebuild:
		outcome = m.executeRebuild(ctx, entry)
	case ModeCleanup:
		outcome = m.executeCleanup(ctx, entry)
	default:
		outcome = m.executeVerifyRepair(ctx, entry)
	}

	m.unlockTask(lock)
	m.finish(ctx, entry, outcome)
}

// executeVerifyRepair 调用现有 repair 引擎，保持 verify/repair 的原有行为。
func (m *Manager) executeVerifyRepair(ctx context.Context, entry *jobEntry) jobOutcome {
	report, runErr := m.run(ctx, repair.Options{
		Task:            entry.task,
		IndexPath:       filepath.Join(m.dataDir, "index", entry.job.TaskID+".db"),
		Log:             m.log,
		Now:             m.now,
		VerifyOnly:      entry.job.Mode == ModeVerify,
		ReuseVerifyPlan: entry.reuseVerifyPlan,
		Progress: func(progress repair.Progress) {
			m.applyProgress(entry, progress)
		},
	})
	return jobOutcome{report: report, err: runErr}
}

// applyProgress 把引擎进度复制到运行中的作业。
func (m *Manager) applyProgress(entry *jobEntry, progress repair.Progress) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry.job.Status != StatusRunning {
		return
	}
	if progress.Phase != "" {
		entry.job.Phase = progress.Phase
	}
	entry.job.VolumesTotal = progress.VolumesTotal
	entry.job.VolumesChecked = progress.VolumesChecked
	entry.job.BadVolumes = progress.BadVolumes
	entry.job.BlocksTotal = progress.BlocksTotal
	entry.job.BlocksChecked = progress.BlocksChecked
	entry.job.BlocksRecovered = progress.BlocksRecovered
	entry.job.CurrentVolume = progress.CurrentVolume
}

// finish 写入最终状态、关闭完成信号，并在没有其他作业时恢复调度器。
func (m *Manager) finish(ctx context.Context, entry *jobEntry, outcome jobOutcome) {
	status := StatusDone
	errText := ""
	repairMode := entry.job.Mode == ModeVerify || entry.job.Mode == ModeRepair
	switch {
	case ctx.Err() != nil:
		status = StatusCancelled
	case outcome.err != nil:
		status = StatusError
		errText = outcome.err.Error()
	case repairMode && len(outcome.report.Errors) > 0:
		status = StatusError
		errText = outcome.report.Errors[0]
	}

	m.mu.Lock()
	job := &entry.job
	if job.Status != StatusRunning {
		// 运行中作业不会在别处被改为终态；这里只做防御。
		m.mu.Unlock()
		return
	}
	if repairMode {
		report := outcome.report
		if report.VolumesChecked > job.VolumesChecked {
			job.VolumesChecked = report.VolumesChecked
		}
		if report.RecoveredBlocks > job.BlocksRecovered {
			job.BlocksRecovered = report.RecoveredBlocks
		}
		if len(report.BadVolumes) > job.BadVolumes {
			job.BadVolumes = len(report.BadVolumes)
		}
		if len(report.Warnings) > 0 {
			job.Warnings = append(job.Warnings, report.Warnings...)
		}
		copied := cloneReport(report)
		job.Report = &copied
	} else {
		if len(outcome.warnings) > 0 {
			job.Warnings = append(job.Warnings, outcome.warnings...)
		}
		if outcome.rebuild != nil {
			copied := cloneRebuildReport(*outcome.rebuild)
			job.Rebuild = &copied
		}
		if outcome.cleanup != nil {
			copied := cloneCleanupResult(*outcome.cleanup)
			job.Cleanup = &copied
		}
	}
	job.Status = status
	job.Phase = string(status)
	job.Error = errText
	job.FinishedAt = formatTime(m.now())
	snapshot := cloneJob(*job)
	close(entry.done)
	entry.cancel = nil
	m.releaseCoordLocked(entry)
	m.resumeIfIdleLocked()
	m.trimLocked()
	m.mu.Unlock()

	errorCount := 0
	if status == StatusError {
		errorCount = len(outcome.report.Errors)
		if errorCount == 0 {
			errorCount = 1
		}
	}
	m.publishOutcome(snapshot, status, errText, errorCount)
	switch status {
	case StatusDone:
		switch snapshot.Mode {
		case ModeRebuild:
			versions := 0
			if snapshot.Rebuild != nil {
				versions = snapshot.Rebuild.Versions
			}
			m.logInfo("[修复] 作业 %s 完成 — 重建 %d 个版本", snapshot.ID, versions)
		case ModeCleanup:
			quarantined, deleted := 0, 0
			if snapshot.Cleanup != nil {
				quarantined = snapshot.Cleanup.Quarantined
				deleted = snapshot.Cleanup.Deleted
			}
			m.logInfo("[修复] 作业 %s 完成 — 隔离 %d 个、删除 %d 个未记录卷",
				snapshot.ID, quarantined, deleted)
		default:
			m.logInfo("[修复] 作业 %s 完成 — 校验 %d 个卷，恢复 %d 个块",
				snapshot.ID, snapshot.VolumesChecked, snapshot.BlocksRecovered)
		}
	case StatusCancelled:
		m.logWarn("[修复] 作业 %s 已取消", snapshot.ID)
	default:
		m.logError("[修复] 作业 %s 失败: %s", snapshot.ID, errText)
	}
	// 状态已落终态，通知 app 层检查是否整体空闲；回调非阻塞。
	m.notifyIdle()
}

// publishOutcome 把维护作业的结束摘要、警告与计数写入共享状态；finish 只在
// 作业首次进入终态时调用，因此这里只发布一次。
func (m *Manager) publishOutcome(job Job, status Status, errText string, errorCount int) {
	if m.bus == nil {
		return
	}
	prefixed := make([]string, 0, len(job.Warnings))
	for _, warning := range job.Warnings {
		if strings.TrimSpace(warning) == "" {
			continue
		}
		// IO 类警告（例如“读取源文件 x 失败: read ABS: 英文原文”）统一简化
		// 为“跳过 <文件名>：<中文短因>”，与备份/扫描通知保持一致；业务类
		// 警告（块序列校验失败等）由 WarningText 保留原文。报告里已简化过
		// 的文案再次调用是幂等的，不会误伤。
		prefixed = append(prefixed, "[修复] "+incr.SimplifyRepairWarningText(warning))
	}

	message := fmt.Sprintf("[修复] 作业 %s 完成", job.ID)
	switch status {
	case StatusDone:
		switch job.Mode {
		case ModeRebuild:
			versions := 0
			if job.Rebuild != nil {
				versions = job.Rebuild.Versions
			}
			message = fmt.Sprintf("[修复] 作业 %s 完成 — 重建 %d 个版本", job.ID, versions)
		case ModeCleanup:
			quarantined, deleted := 0, 0
			if job.Cleanup != nil {
				quarantined = job.Cleanup.Quarantined
				deleted = job.Cleanup.Deleted
			}
			message = fmt.Sprintf("[修复] 作业 %s 完成 — 隔离 %d 个、删除 %d 个未记录卷",
				job.ID, quarantined, deleted)
		default:
			message = fmt.Sprintf("[修复] 作业 %s 完成 — 校验 %d 个卷，恢复 %d 个块",
				job.ID, job.VolumesChecked, job.BlocksRecovered)
		}
	case StatusCancelled:
		message = fmt.Sprintf("[修复] 作业 %s 已取消", job.ID)
	case StatusError:
		message = fmt.Sprintf("[修复] 作业 %s 失败: %s", job.ID, errText)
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

// waitForBackups 暂停调度器后等待运行中的备份结束。
//
// 等待范围：所有任务中状态为 running 的备份，以及同一任务中已排队但尚未
// 开始的备份（避免校验/修复与随后启动的备份争抢任务锁）。轮询间隔 200ms，
// 通过生命周期/作业上下文支持取消。
func (m *Manager) waitForBackups(ctx context.Context, taskID string) error {
	if m.sched == nil {
		return nil
	}

	ticker := time.NewTicker(backupPollInterval)
	defer ticker.Stop()
	logged := false
	for {
		busy, err := m.backupsBusy(ctx, taskID)
		if err != nil {
			return err
		}
		if !busy {
			return nil
		}
		if !logged {
			m.logInfo("[修复] 等待任务 %s 的运行中备份结束", taskID)
			logged = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// backupsBusy 检查是否有运行中的备份，或目标任务尚有排队中的备份。
func (m *Manager) backupsBusy(ctx context.Context, taskID string) (bool, error) {
	tasks, err := m.store.ListTasks(ctx)
	if err != nil {
		return false, fmt.Errorf("读取任务列表失败: %w", err)
	}
	for _, task := range tasks {
		status := m.sched.Status(task.ID)
		if status == "running" {
			return true, nil
		}
		if task.ID == taskID && status == "queued" {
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
			return nil, fmt.Errorf("任务 %s 正在运行，无法开始校验修复（任务锁被占用）", taskID)
		}
		return nil, fmt.Errorf("获取任务锁失败: %w", err)
	}
	return lock, nil
}

// unlockTask 释放任务锁；失败只记日志，不影响修复结果。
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

// pauseSchedulerLocked 以 "repair" owner 暂停调度器；调用方必须持有 m.mu。
func (m *Manager) pauseSchedulerLocked() {
	if m.sched == nil || m.pausedScheduler {
		return
	}
	m.sched.AcquirePause("repair")
	m.pausedScheduler = true
}

// resumeIfIdleLocked 在没有排队/运行中的校验修复作业时释放 "repair" 暂停
// 引用；其他 owner 仍持有时调度器保持暂停。
func (m *Manager) resumeIfIdleLocked() {
	if m.sched == nil || !m.pausedScheduler {
		return
	}
	for _, entry := range m.jobs {
		if entry.job.Status == StatusQueued || entry.job.Status == StatusRunning {
			return
		}
	}
	m.sched.ReleasePause("repair")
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
		entry.job.Error = ErrManagerStopped.Error()
		entry.job.FinishedAt = formatTime(m.now())
		close(entry.done)
		m.releaseCoordLocked(entry)
	}
	m.queue = nil
	m.resumeIfIdleLocked()
	m.mu.Unlock()
	m.signal()
	m.logInfo("校验/修复管理器已停止")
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

// modeLabel 返回日志用的模式名称。
func modeLabel(mode Mode) string {
	switch mode {
	case ModeVerify:
		return "校验"
	case ModeRebuild:
		return "重建索引"
	case ModeCleanup:
		return "清理未记录卷"
	default:
		return "修复"
	}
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
