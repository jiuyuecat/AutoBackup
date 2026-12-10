package scan

import (
	"time"

	"autobackup/internal/state"
)

// progress 负责把扫描进度写入 state.Bus。
//
// state.Bus.UpdateActive/RemoveActive 在 Bus 的锁内按 TaskID 原地更新，
// 因此这里不再需要 Snapshot → 合并 → SetActive，也不需要包级锁：并发任务的
// 条目各自独立，不会互相覆盖。扫描结束后只移除本任务条目，不影响别人。
// 本包只负责 scanning 阶段；后续阶段由 pipeline 统一维护 active。
const (
	// progressMinEntries 是两次进度上报之间至少间隔的条目数。
	progressMinEntries int64 = 128
	// progressMinInterval 是两次进度上报之间的最短时间间隔。
	progressMinInterval = 100 * time.Millisecond
)

type progress struct {
	bus    *state.Bus
	taskID string

	done      int64
	written   int64
	lastWrite time.Time
	active    bool
}

// newProgress 在 Bus 为 nil 或 TaskID 为空时返回 nil，所有方法对 nil 安全。
func newProgress(bus *state.Bus, taskID string) *progress {
	if bus == nil || taskID == "" {
		return nil
	}
	return &progress{bus: bus, taskID: taskID}
}

// start 写入初始进度（FilesDone=0）。
func (p *progress) start() {
	if p == nil {
		return
	}
	p.active = true
	p.write("", true)
}

// update 更新已完成条目数与当前相对路径；按条目数/时间节流，避免逐文件通知。
func (p *progress) update(current string, done int64) {
	if p == nil {
		return
	}
	p.done = done
	p.write(current, false)
}

// clear 只移除本任务的 active 条目，保留其他任务。
func (p *progress) clear() {
	if p == nil || !p.active {
		return
	}
	p.active = false
	p.bus.RemoveActive(p.taskID)
}

// write 把本任务当前进度写入 Bus；force 为 false 时按节流条件跳过。
func (p *progress) write(current string, force bool) {
	if !force {
		if p.done-p.written < progressMinEntries && time.Since(p.lastWrite) < progressMinInterval {
			return
		}
	}
	p.written = p.done
	p.lastWrite = time.Now()
	p.bus.UpdateActive(state.Active{
		TaskID:      p.taskID,
		Phase:       "scanning",
		FilesTotal:  0, // 扫描阶段总数未知，由调用方在完成后补全
		FilesDone:   p.done,
		CurrentFile: current,
	})
}
