package restore

import (
	"sync"

	"autobackup/internal/state"
)

// restoreActiveMu 串行化“读快照 → 合并本任务 → 写回”的进度更新。
//
// state.Bus 只提供整体替换的 SetActive；不同任务（或恢复与备份）并发更新
// 时如果不串行化，后写入者会覆盖别人的条目。与 pipeline 的处理方式一致。
var restoreActiveMu sync.Mutex

// updateActive 更新本任务的 restoring 进度，保留其他任务的条目。
func (r *restoreRun) updateActive(current string) {
	if r.bus == nil {
		return
	}
	entry := state.Active{
		TaskID:      r.taskID,
		Phase:       "restoring",
		FilesTotal:  r.filesTotal,
		FilesDone:   r.filesDone,
		BytesTotal:  r.bytesTotal,
		BytesDone:   r.bytesDone + r.curBytes,
		CurrentFile: current,
		OutputPath:  r.root,
	}

	restoreActiveMu.Lock()
	defer restoreActiveMu.Unlock()

	list := r.bus.Snapshot().Active
	next := make([]state.Active, 0, len(list)+1)
	replaced := false
	for _, item := range list {
		if item.TaskID != r.taskID {
			next = append(next, item)
			continue
		}
		if !replaced {
			next = append(next, entry)
			replaced = true
		}
	}
	if !replaced {
		next = append(next, entry)
	}
	r.bus.SetActive(next)
}

// clearActive 只移除本任务的 active 条目。
func (r *restoreRun) clearActive() {
	if r.bus == nil {
		return
	}

	restoreActiveMu.Lock()
	defer restoreActiveMu.Unlock()

	list := r.bus.Snapshot().Active
	next := make([]state.Active, 0, len(list))
	removed := false
	for _, item := range list {
		if item.TaskID == r.taskID {
			removed = true
			continue
		}
		next = append(next, item)
	}
	if removed {
		r.bus.SetActive(next)
	}
}
