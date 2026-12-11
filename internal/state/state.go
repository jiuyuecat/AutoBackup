// Package state 维护进程共享的运行时状态：任务视图、运行中进度、
// 内存日志环形缓冲、警告与计数，并向 SSE 订阅者广播变更信号。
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
	TaskID      string  `json:"task_id"`
	Phase       string  `json:"phase"`
	FilesTotal  int64   `json:"files_total"`
	FilesDone   int64   `json:"files_done"`
	BytesTotal  int64   `json:"bytes_total"`
	BytesDone   int64   `json:"bytes_done"`
	CurrentFile string  `json:"current_file"`
	ReadSpeed   float64 `json:"read_speed"`
	WriteSpeed  float64 `json:"write_speed"`
	OutputPath  string  `json:"output_path"`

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

// Snapshot 是 /api/state 的完整载荷。
type Snapshot struct {
	Tasks        []TaskView `json:"tasks"`
	Active       []Active   `json:"active"`
	Logs         []LogEntry `json:"logs"`
	Warnings     []string   `json:"warnings"`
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
			b.active[i] = active
			b.notifyLocked()
			return
		}
	}
	b.active = append(b.active, active)
	b.notifyLocked()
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

// PublishResult 记录一次备份/恢复/维护作业结束的界面摘要。
//
// message 覆盖当前提示消息；warnings 中非空且本次调用内重复的条目只追加
// 一次；warning_count 是本调用写入的去重后警告数；error_count 由调用方
// 根据本次结果给出。生产路径应在任务/作业结束时调用一次，避免重复写。
func (b *Bus) PublishResult(message string, warnings []string, errorCount int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	seen := make(map[string]struct{}, len(warnings))
	written := 0
	for _, warning := range warnings {
		warning = strings.TrimSpace(warning)
		if warning == "" {
			continue
		}
		if _, ok := seen[warning]; ok {
			continue
		}
		seen[warning] = struct{}{}
		b.appendWarningLocked(warning)
		written++
	}
	if errorCount < 0 {
		errorCount = 0
	}
	b.message = message
	b.errorCount = errorCount
	b.warningCount = written
	b.notifyLocked()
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
