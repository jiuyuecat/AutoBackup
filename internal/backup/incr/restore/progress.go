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

	// 进度回调节流：与 Active 上报独立，避免几万文件的恢复每次都写 job 锁。
	// 终态强制上报，保证收敛到最终报告。
	progressMinInterval = activeMinInterval
	progressMinBytes    = activeMinBytes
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
		StartedAt:   r.started.UTC().Format(time.RFC3339),
		// 恢复时读取备份与写入目标大致同量，写速率直接用已恢复字节数。
		BytesWritten: done,
	})
}

// emitProgress 按需把当前报告计数回调给作业层。按字节/时间节流，避免几万
// 文件每文件写一次 job 锁；force=true 用于终态，保证收敛到最终值。
// done 值直接取 report，天然单调不减。
func (r *restoreRun) emitProgress(force bool) {
	if r.onProgress == nil {
		return
	}
	done := r.report.Bytes + r.curBytes
	now := time.Now()
	if !force && r.progressSent &&
		done-r.progressBytes < progressMinBytes &&
		now.Sub(r.progressAt) < progressMinInterval {
		return
	}
	r.progressAt = now
	r.progressBytes = done
	r.progressSent = true
	r.onProgress(r.report.Restored, r.report.Skipped, r.report.Bytes)
}

// clearActive 只移除本任务的 active 条目。
func (r *restoreRun) clearActive() {
	if r.bus == nil {
		return
	}
	r.bus.RemoveActive(r.taskID)
}
