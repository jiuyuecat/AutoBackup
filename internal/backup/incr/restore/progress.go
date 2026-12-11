package restore

import (
	"autobackup/internal/state"
)

// updateActive 更新本任务的 restoring 进度；state.Bus 在单锁内按 TaskID
// 原位合并，不会覆盖其他任务（或并发备份）的条目。
func (r *restoreRun) updateActive(current string) {
	if r.bus == nil {
		return
	}
	r.bus.UpdateActive(state.Active{
		TaskID:      r.taskID,
		Phase:       "restoring",
		FilesTotal:  r.filesTotal,
		FilesDone:   r.filesDone,
		BytesTotal:  r.bytesTotal,
		BytesDone:   r.bytesDone + r.curBytes,
		CurrentFile: current,
		OutputPath:  r.root,
		// 恢复时读取备份与写入目标大致同量，写速率直接用已恢复字节数。
		BytesWritten: r.bytesDone + r.curBytes,
	})
}

// clearActive 只移除本任务的 active 条目。
func (r *restoreRun) clearActive() {
	if r.bus == nil {
		return
	}
	r.bus.RemoveActive(r.taskID)
}
