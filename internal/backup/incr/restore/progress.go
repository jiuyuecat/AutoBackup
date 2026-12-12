package restore

import (
	"time"

	"autobackup/internal/state"
)

// 块级进度上报节流：每个块都写一次 state.Bus 会让 SSE 反复序列化整个状态
// 快照；大文件的块数可能上万。策略与 incr 备份 processing 阶段一致：字节
// 增量足够大或距上次上报超过 100ms 才推送，阶段/文件边界强制推送终态。
const (
	activeMinBytes    int64 = 1 << 20
	activeMinInterval       = 100 * time.Millisecond
)

// updateActive 更新本任务的 restoring 进度；state.Bus 在单锁内按 TaskID
// 原位合并，不会覆盖其他任务（或并发备份）的条目。force=false 时按字节/
// 时间节流，用于逐块更新；force=true 用于阶段与文件边界。
func (r *restoreRun) updateActive(current string, force bool) {
	if r.bus == nil {
		return
	}
	done := r.bytesDone + r.curBytes
	if !force && done-r.activeBytes < activeMinBytes && time.Since(r.activeAt) < activeMinInterval {
		return
	}
	r.activeAt = time.Now()
	r.activeBytes = done
	kind := r.kind
	if kind == "" {
		kind = "restore"
	}
	r.bus.UpdateActive(state.Active{
		TaskID:      r.taskID,
		Kind:        kind,
		JobID:       r.jobID,
		Phase:       "restoring",
		FilesTotal:  r.filesTotal,
		FilesDone:   r.filesDone,
		BytesTotal:  r.bytesTotal,
		BytesDone:   done,
		CurrentFile: current,
		OutputPath:  r.root,
		// 恢复时读取备份与写入目标大致同量，写速率直接用已恢复字节数。
		BytesWritten: done,
	})
}

// clearActive 只移除本任务的 active 条目。
func (r *restoreRun) clearActive() {
	if r.bus == nil {
		return
	}
	r.bus.RemoveActive(r.taskID)
}
