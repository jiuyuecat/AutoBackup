// Package state 维护进程共享的运行时状态：任务视图、运行中进度、
// 内存日志环形缓冲、分级通知（info/warn/error）与计数，并向 SSE 订阅者广播变更信号。
//
// 纯内存、并发安全，不依赖 config/logfile；logfile.Logger 通过 logfile.Sink
// 接口把日志送入 Bus.AddLog。空切片一律初始化为非 nil，保证 /api/state
// 的 JSON 输出稳定为 [] 而不是 null。
package state

import (
	"strings"
	"sync"
	"time"
)

// LogEntry 是内存环形缓冲中的一条日志，时间格式为 HH:MM:SS。
type LogEntry struct {
	Time  string `json:"time"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

// Active 是一个正在运行的任务进度。
type Active struct {
	TaskID string `json:"task_id"`
	// Kind 标识作业类型："backup"（默认，空字符串按 backup 处理）、"restore"
	// 或 "export"；前端据此区分备份/恢复/导出。备份引擎不设置该字段，恢复与
	// 导出作业由各自的引擎/管理器填入。
	Kind string `json:"kind"`
	// JobID 是恢复/导出作业的 ID；备份任务为空。
	JobID       string  `json:"job_id"`
	Phase       string  `json:"phase"`
	FilesTotal  int64   `json:"files_total"`
	FilesDone   int64   `json:"files_done"`
	BytesTotal  int64   `json:"bytes_total"`
	BytesDone   int64   `json:"bytes_done"`
	CurrentFile string  `json:"current_file"`
	ReadSpeed   float64 `json:"read_speed"`
	WriteSpeed  float64 `json:"write_speed"`
	OutputPath  string  `json:"output_path"`
	// StartedAt 是本次任务开始运行的时刻（UTC RFC3339），前端据此计算累积平均速率与 ETA；
	// 与“下次运行”无关，任务重启后由引擎重新填入当前开始时刻。
	StartedAt string `json:"started_at"`

	// Paused 标记任务级暂停；由调度器通过 SetActivePaused 独占维护。
	// UpdateActive 会保留已有值，避免引擎高频进度更新把暂停态冲掉。
	Paused bool `json:"paused"`

	// BytesWritten 是已写入目标（压缩后的卷/zip）的字节数，仅用于在
	// UpdateActive 内计算 WriteSpeed，不进入 JSON。
	BytesWritten int64 `json:"-"`
}

// speedMinInterval 是两次速率采样之间的最小间隔；进度回调可能按文件高频
// 触发，间隔太短时沿用上次速度，避免数值剧烈抖动。
const speedMinInterval = 200 * time.Millisecond

// activeSpeedSample 记录一个任务的速率采样。
type activeSpeedSample struct {
	at           time.Time
	phase        string
	bytesDone    int64
	bytesWritten int64
	readSpeed    float64
	writeSpeed   float64
}

// TaskView 是任务列表中的一行。
type TaskView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Schedule    string `json:"schedule"`
	Source      string `json:"source"`
	NextRun     string `json:"next_run"`
	Status      string `json:"status"`
	LastRun     string `json:"last_run"`
	LastElapsed string `json:"last_elapsed"`
}

// Notice 是通知面板中的一条通知，Level 为 info、warn 或 error。
//
// notices 是完整的通知列表（含正常结束摘要）；warnings 仅保留真正的警告文本，
// 供旧客户端与既有逻辑兼容。warning_count 统计 notices 中 warn/error 条数。
type Notice struct {
	Text  string `json:"text"`
	Level string `json:"level"`
}

// Snapshot 是 /api/state 的完整载荷。
type Snapshot struct {
	Tasks        []TaskView `json:"tasks"`
	Active       []Active   `json:"active"`
	Logs         []LogEntry `json:"logs"`
	Warnings     []string   `json:"warnings"`
	Notices      []Notice   `json:"notices"`
	Message      string     `json:"message"`
	ErrorCount   int        `json:"error_count"`
	WarningCount int        `json:"warning_count"`
}

const (
	defaultMaxLogs = 500
	maxWarnings    = 200
)

// Bus 是共享状态容器与变更广播器。
//
// 所有写操作在同一把锁内完成“改数据 + 递增版本 + 非阻塞通知”，
// 因此订阅者看到的是完整状态；快照在锁内拷贝，调用方无法反向影响内部。
type Bus struct {
	mu sync.Mutex

	maxLogs  int
	logs     []LogEntry
	tasks    []TaskView
	active   []Active
	warnings []string
	notices  []Notice

	message      string
	errorCount   int
	warningCount int

	// version 每次变更自增，用于测试与排查（不进入 JSON）。
	version uint64

	// subs 的每个 channel 缓冲 1；发送在锁内非阻塞，慢消费者只会丢通知，
	// 不会阻塞写侧。取消订阅在锁内移出并关闭，避免向已关闭 channel 发送。
	subs map[chan struct{}]struct{}

	// now 可注入时钟；speedSamples 按任务保存上一次速率采样。
	now          func() time.Time
	speedSamples map[string]activeSpeedSample
}

// New 创建 Bus；maxLogs<=0 时使用 500。
func New(maxLogs int) *Bus {
	if maxLogs <= 0 {
		maxLogs = defaultMaxLogs
	}
	return &Bus{
		maxLogs:      maxLogs,
		logs:         []LogEntry{},
		tasks:        []TaskView{},
		active:       []Active{},
		warnings:     []string{},
		notices:      []Notice{},
		subs:         make(map[chan struct{}]struct{}),
		now:          time.Now,
		speedSamples: make(map[string]activeSpeedSample),
	}
}

// AddLog 追加一条日志；超出 maxLogs 时丢弃最旧的一条。
func (b *Bus) AddLog(timeStr, level, msg string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	entry := LogEntry{Time: timeStr, Level: level, Msg: msg}
	if len(b.logs) < b.maxLogs {
		b.logs = append(b.logs, entry)
	} else {
		copy(b.logs, b.logs[1:])
		b.logs[len(b.logs)-1] = entry
	}
	b.notifyLocked()
}

// SetTasks 整体替换任务视图。
func (b *Bus) SetTasks(tasks []TaskView) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tasks = cloneTasks(tasks)
	b.notifyLocked()
}

// UpdateActive 按 TaskID 原位替换 active 中的条目；不存在时追加到末尾。
//
// Kind/JobID 由调用方填入，本方法不做归一化：空 Kind 视为 "backup" 由前端
// 处理，恢复/导出引擎显式填 "restore"/"export" 与作业 ID。
//
// 整个操作在 b.mu 内完成，其他任务的条目保持不变且顺序不变。调用方只需
// 构造本任务的快照，因此也不会深拷贝日志、任务列表与警告。Active 全是
// 值字段，写入后调用方无法再影响内部状态。
//
// 读/写速度在这里按 BytesDone/BytesWritten 的增量计算（带指数平滑）；
// 阶段变化或间隔不足 speedMinInterval 时沿用上次值或重置为 0。
func (b *Bus) UpdateActive(active Active) {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.now()
	prev, ok := b.speedSamples[active.TaskID]
	switch {
	case !ok || prev.phase != active.Phase:
		active.ReadSpeed = 0
		active.WriteSpeed = 0
		b.speedSamples[active.TaskID] = activeSpeedSample{
			at:           now,
			phase:        active.Phase,
			bytesDone:    active.BytesDone,
			bytesWritten: active.BytesWritten,
		}
	default:
		elapsed := now.Sub(prev.at)
		if elapsed >= speedMinInterval {
			read := float64(active.BytesDone-prev.bytesDone) / elapsed.Seconds()
			write := float64(active.BytesWritten-prev.bytesWritten) / elapsed.Seconds()
			if read < 0 {
				read = 0
			}
			if write < 0 {
				write = 0
			}
			active.ReadSpeed = smoothSpeed(prev.readSpeed, read)
			active.WriteSpeed = smoothSpeed(prev.writeSpeed, write)
			b.speedSamples[active.TaskID] = activeSpeedSample{
				at:           now,
				phase:        active.Phase,
				bytesDone:    active.BytesDone,
				bytesWritten: active.BytesWritten,
				readSpeed:    active.ReadSpeed,
				writeSpeed:   active.WriteSpeed,
			}
		} else {
			// 间隔太短，沿用上次速度并保留原采样时间，让下次覆盖更长窗口。
			active.ReadSpeed = prev.readSpeed
			active.WriteSpeed = prev.writeSpeed
		}
	}

	for i := range b.active {
		if b.active[i].TaskID == active.TaskID {
			// Paused 由调度器独占维护，引擎每次上报进度都会构造全新的 Active；
			// 这里沿用已有值，避免高频进度更新把暂停态冲掉。
			active.Paused = b.active[i].Paused
			b.active[i] = active
			b.notifyLocked()
			return
		}
	}
	b.active = append(b.active, active)
	b.notifyLocked()
}

// SetActivePaused 在 Bus 的锁内更新指定任务的暂停标记，其余字段保持不变。
// 供调度器在任务级 Pause/Resume 时调用，使 /api/state 的 active 条目带上
// paused 字段。任务尚无 active 条目时：置 true 会追加一个仅含 TaskID 的条目
// （等待引擎后续进度填充），置 false 为 no-op，避免留下空记录。
func (b *Bus) SetActivePaused(taskID string, paused bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.active {
		if b.active[i].TaskID == taskID {
			if b.active[i].Paused != paused {
				b.active[i].Paused = paused
				b.notifyLocked()
			}
			return
		}
	}
	if paused {
		b.active = append(b.active, Active{TaskID: taskID, Paused: true})
		b.notifyLocked()
	}
}

// ClearActivePaused 清除任务的暂停标记，供调度器在任务结束、取消或从队列
// 移除时调用。若命中的条目只是 SetActivePaused(true) 追加的占位记录
// （无 StartedAt、无 Phase，从未有过真实进度），则直接移除，避免排队任务
// 被暂停后取消/删除时残留一条永不清除的空 Active。
//
// 注意不能只用 StartedAt 判空：增量扫描阶段首次上报进度时写入 Phase 但不写
// StartedAt，那种条目是真实进度，必须保留并只清 Paused。
func (b *Bus) ClearActivePaused(taskID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.active {
		if b.active[i].TaskID != taskID {
			continue
		}
		if isPlaceholderActive(b.active[i]) {
			b.removeActiveLocked(taskID)
			return
		}
		if b.active[i].Paused {
			b.active[i].Paused = false
			b.notifyLocked()
		}
		return
	}
}

// isPlaceholderActive 判断条目是否只是 SetActivePaused(true) 追加的占位记录：
// 没有 StartedAt 也没有 Phase。真实进度至少会写入其中一个字段。
func isPlaceholderActive(a Active) bool {
	return a.StartedAt == "" && a.Phase == ""
}

// smoothSpeed 对新旧速率做指数平滑；首次有值时直接采用新值。
func smoothSpeed(prev, next float64) float64 {
	if prev <= 0 {
		return next
	}
	return prev*0.6 + next*0.4
}

// ActiveByTask 返回指定任务当前的 active 进度副本；不存在时返回 false。
//
// 只读访问器供按任务轮询进度的作业管理器使用，避免为一条记录深拷贝整个
// Snapshot（日志环形缓冲、任务列表与警告）。
func (b *Bus) ActiveByTask(taskID string) (Active, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.active {
		if b.active[i].TaskID == taskID {
			return b.active[i], true
		}
	}
	return Active{}, false
}

// RemoveActive 删除指定任务的 active 条目；不存在时 no-op。
//
// 只影响目标 TaskID，其他任务的条目保持不变。
func (b *Bus) RemoveActive(taskID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.removeActiveLocked(taskID)
}

// removeActiveLocked 删除指定任务的 active 条目与速率采样；调用方必须持有
// b.mu。与 RemoveActive 的区别是不再重复加锁，可在其他持锁方法内复用。
func (b *Bus) removeActiveLocked(taskID string) {
	delete(b.speedSamples, taskID)
	for i := range b.active {
		if b.active[i].TaskID != taskID {
			continue
		}
		// 用 copy 保持其余条目的顺序，并清空尾部槽位避免继续持有字符串。
		copy(b.active[i:], b.active[i+1:])
		b.active[len(b.active)-1] = Active{}
		b.active = b.active[:len(b.active)-1]
		b.notifyLocked()
		return
	}
}

// appendWarningLocked 追加一条警告；调用方必须持有 b.mu。
func (b *Bus) appendWarningLocked(msg string) {
	if len(b.warnings) < maxWarnings {
		b.warnings = append(b.warnings, msg)
		return
	}
	copy(b.warnings, b.warnings[1:])
	b.warnings[len(b.warnings)-1] = msg
}

// hasWarningLocked 判断警告列表中是否已有完全相同的条目；调用方必须持有 b.mu。
func (b *Bus) hasWarningLocked(msg string) bool {
	for _, existing := range b.warnings {
		if existing == msg {
			return true
		}
	}
	return false
}

// appendNoticeLocked 追加一条通知；调用方必须持有 b.mu。
// 与 warnings 一样使用固定容量环形窗口：满 200 条时淘汰最旧一条。
func (b *Bus) appendNoticeLocked(notice Notice) {
	if len(b.notices) < maxWarnings {
		b.notices = append(b.notices, notice)
		return
	}
	copy(b.notices, b.notices[1:])
	b.notices[len(b.notices)-1] = notice
}

// hasNoticeLocked 判断通知列表中是否已有相同文本（不区分级别）；调用方必须持有 b.mu。
// 通知身份由文本唯一确定，因此同一文本只保留先到达的那条（可能是 info 或 warn）。
func (b *Bus) hasNoticeLocked(text string) bool {
	for _, existing := range b.notices {
		if existing.Text == text {
			return true
		}
	}
	return false
}

// countWarningsLocked 统计通知列表中真正的警告数（warn + error，info 不计）；
// 调用方必须持有 b.mu。
func (b *Bus) countWarningsLocked() int {
	count := 0
	for _, notice := range b.notices {
		if notice.Level == "warn" || notice.Level == "error" {
			count++
		}
	}
	return count
}

// AddWarning 立即把一条警告推送到通知面板，并同步唤醒所有 SSE 订阅者。
//
// 与 PublishResult 的区别：AddWarning 不改写 message/error_count，且不等待任务
// 结束。这让“文件被占用/无权限”等跳过警告在产生时就能显示。warning_count 递增，
// 表示当前通知中真正的警告数（warn/error）；完全相同的文本只会保留一条，避免
// 全量/扫描两遍遍历或任务结束摘要重复推送造成刷屏。
func (b *Bus) AddWarning(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// warnings 与 notices 的环形窗口各自独立淘汰，可能不同步；分别判重，
	// 保证任何一个列表缺失该文本时都能补上，而不是整体跳过。
	added := false
	if !b.hasWarningLocked(msg) {
		b.appendWarningLocked(msg)
		added = true
	}
	if !b.hasNoticeLocked(msg) {
		b.appendNoticeLocked(Notice{Text: msg, Level: "warn"})
		added = true
	}
	if !added {
		return
	}
	b.warningCount = b.countWarningsLocked()
	b.notifyLocked()
}

// ClearWarnings 清空全部通知（警告列表、通知列表、计数与提示消息），并通知前端刷新。
// 已读水位、逐条关闭等纯前端状态由 NotificationCenter 自行处理。
func (b *Bus) ClearWarnings() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.warnings = []string{}
	b.notices = []Notice{}
	b.warningCount = 0
	b.errorCount = 0
	b.message = ""
	b.notifyLocked()
}

// PublishResult 记录一次备份/恢复/维护作业结束的界面摘要。
//
// message 覆盖当前提示消息（toast 仍然只由该字段驱动），同时作为一条 info（本次
// 有错误时为 error）通知追加进 notices 列表，使通知面板可回看；与列表已有条目按
// 文本去重。warnings 中非空、且与 Bus 中已有条目不重复的才追加为 warn 通知
// （流式警告已入 Bus 时不会重复弹通知）。warning_count 统计 notices 中 warn/error
// 条数，正常完成摘要不再计入；error_count 由调用方根据本次结果给出。生产路径应在
// 任务/作业结束时调用一次。
func (b *Bus) PublishResult(message string, warnings []string, errorCount int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if errorCount < 0 {
		errorCount = 0
	}
	seen := make(map[string]struct{}, len(warnings))
	for _, warning := range warnings {
		warning = strings.TrimSpace(warning)
		if warning == "" {
			continue
		}
		if _, ok := seen[warning]; ok {
			continue
		}
		seen[warning] = struct{}{}
		// 流式警告已经在 Bus 中（全量/增量运行时的 addWarning/AddWarning），
		// 这里只跳过重复条目；首次出现的警告仍然追加。两个列表的环形窗口
		// 可能不同步，因此分别判重，避免向某一侧重复追加。
		if !b.hasWarningLocked(warning) {
			b.appendWarningLocked(warning)
		}
		if !b.hasNoticeLocked(warning) {
			b.appendNoticeLocked(Notice{Text: warning, Level: "warn"})
		}
	}
	// 结束摘要进入通知列表：按文本去重；有错误时标记为 error，否则 info。
	// 摘要仍写入 message 字段供 toast 使用，互不影响。
	if summary := strings.TrimSpace(message); summary != "" {
		if !b.hasNoticeLocked(summary) {
			level := "info"
			if errorCount > 0 {
				level = "error"
			}
			b.appendNoticeLocked(Notice{Text: summary, Level: level})
		}
	}
	b.message = message
	b.errorCount = errorCount
	// warningCount 统计 notices 中真正的警告（warn/error），正常完成摘要不计入；
	// 同时避免流式警告在任务结束时被清零。
	b.warningCount = b.countWarningsLocked()
	b.notifyLocked()
}

// Version 返回当前状态版本号。每次状态变更（notifyLocked）自增，供只读
// 调用方判断是否需要重新序列化快照；版本号不进入 JSON。
func (b *Bus) Version() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.version
}

// Snapshot 返回当前状态的深拷贝。
func (b *Bus) Snapshot() Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Snapshot{
		Tasks:        cloneTasks(b.tasks),
		Active:       cloneActive(b.active),
		Logs:         cloneLogs(b.logs),
		Warnings:     cloneStrings(b.warnings),
		Notices:      cloneNotices(b.notices),
		Message:      b.message,
		ErrorCount:   b.errorCount,
		WarningCount: b.warningCount,
	}
}

// Subscribe 注册一个变更通知 channel。
//
// 每次状态变更会向 channel 非阻塞发送一次信号（channel 缓冲 1，合并多次变更）。
// cancel 幂等、线程安全：取消后 channel 被关闭，不会再收到信号。
// 调用方负责消费 channel；不消费也不会阻塞写侧。
func (b *Bus) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, ch)
			close(ch)
			b.mu.Unlock()
		})
	}
	return ch, cancel
}

// notifyLocked 递增版本并通知所有订阅者；调用方必须持有 b.mu。
func (b *Bus) notifyLocked() {
	b.version++
	for ch := range b.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func cloneTasks(in []TaskView) []TaskView {
	out := make([]TaskView, len(in))
	copy(out, in)
	return out
}

func cloneActive(in []Active) []Active {
	out := make([]Active, len(in))
	copy(out, in)
	return out
}

func cloneLogs(in []LogEntry) []LogEntry {
	out := make([]LogEntry, len(in))
	copy(out, in)
	return out
}

func cloneStrings(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneNotices(in []Notice) []Notice {
	out := make([]Notice, len(in))
	copy(out, in)
	return out
}
