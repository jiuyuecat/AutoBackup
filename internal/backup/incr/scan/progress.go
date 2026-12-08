package scan

import "autobackup/internal/state"

// progress 负责把扫描进度写入 state.Bus。
//
// Bus 只提供整体替换的 SetActive API，而一个进程可能同时存在其他任务的
// active 条目。因此每次更新都先 Snapshot，再原位替换本任务的条目（保留其他
// 任务），扫描结束时只移除本任务条目，不调用 SetActive(nil) 清空别人。
// 本包只负责 scanning 阶段；后续阶段由 pipeline 统一维护 active。
//
// 注意：Snapshot 与 SetActive 是两次独立加锁，若其他 goroutine 恰好同时
// 修改 active，最后写入者会覆盖中间结果。app 当前按队列串行执行任务，
// 这个窗口可以接受。
type progress struct {
	bus    *state.Bus
	taskID string
	done   int64
	active bool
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
	p.write("")
}

// update 更新已完成条目数与当前相对路径。
func (p *progress) update(current string, done int64) {
	if p == nil {
		return
	}
	p.done = done
	p.write(current)
}

// clear 只移除本任务的 active 条目，保留其他任务。
func (p *progress) clear() {
	if p == nil || !p.active {
		return
	}
	p.active = false

	list := p.bus.Snapshot().Active
	out := make([]state.Active, 0, len(list))
	removed := false
	for _, item := range list {
		if item.TaskID == p.taskID {
			removed = true
			continue
		}
		out = append(out, item)
	}
	if !removed {
		return
	}
	p.bus.SetActive(out)
}

// write 用本任务的当前进度替换 active 列表中同 TaskID 的条目。
func (p *progress) write(current string) {
	entry := state.Active{
		TaskID:      p.taskID,
		Phase:       "scanning",
		FilesTotal:  0, // 扫描阶段总数未知，由调用方在完成后补全
		FilesDone:   p.done,
		CurrentFile: current,
	}

	list := p.bus.Snapshot().Active
	out := make([]state.Active, 0, len(list)+1)
	replaced := false
	for _, item := range list {
		if item.TaskID == p.taskID {
			if !replaced {
				out = append(out, entry)
				replaced = true
			}
			continue
		}
		out = append(out, item)
	}
	if !replaced {
		out = append(out, entry)
	}
	p.bus.SetActive(out)
}
