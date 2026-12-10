// Package repairjob 管理索引维护作业：校验、坏卷修复、从目标卷重建索引
// 与清理未记录卷。所有请求串行排队，在执行前暂停调度器、等待运行中的备份
// 结束并获取任务锁，然后调用对应引擎。
//
// 本包不实现校验、修复、重建与清理逻辑；作业状态只保存在内存中，不写
// run_history。
package repairjob

import (
	"fmt"
	"time"

	"autobackup/internal/backup/incr/orphan"
	"autobackup/internal/backup/incr/repair"
)

// Status 是维护作业状态。
type Status string

// 作业状态取值。
const (
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusDone      Status = "done"
	StatusError     Status = "error"
	StatusCancelled Status = "cancelled"
)

// Mode 是维护作业模式。它与 repair.Mode 分离，因为重建索引与清理未记录卷
// 不经过 repair 引擎；repair.Report.Mode 仍使用 repair.Mode。
type Mode string

// 维护作业模式取值。
const (
	ModeVerify  Mode = "verify"
	ModeRepair  Mode = "repair"
	ModeRebuild Mode = "rebuild"
	ModeCleanup Mode = "cleanup"
)

// RebuildReport 是一次索引重建作业的结果。
type RebuildReport struct {
	Versions    int      `json:"versions"`
	Files       int64    `json:"files"`
	Blocks      int64    `json:"blocks"`
	BlockSets   int64    `json:"block_sets"`
	IndexBackup string   `json:"index_backup"`
	Warnings    []string `json:"warnings"`
}

// Job 是一个维护作业的公开视图。所有时间字段按界面风格使用本地时间
// （例如 2026.12.8 3:04）。
type Job struct {
	ID     string `json:"id"`
	TaskID string `json:"task_id"`
	Mode   Mode   `json:"mode"`
	Status Status `json:"status"`
	Phase  string `json:"phase"`

	VolumesTotal    int    `json:"volumes_total"`
	VolumesChecked  int    `json:"volumes_checked"`
	BadVolumes      int    `json:"bad_volumes"`
	BlocksTotal     int    `json:"blocks_total"`
	BlocksChecked   int    `json:"blocks_checked"`
	BlocksRecovered int    `json:"blocks_recovered"`
	CurrentVolume   string `json:"current_volume"`

	Error      string         `json:"error"`
	Warnings   []string       `json:"warnings"`
	Report     *repair.Report `json:"report,omitempty"`
	Rebuild    *RebuildReport `json:"rebuild,omitempty"`
	Cleanup    *orphan.Result `json:"cleanup,omitempty"`
	CreatedAt  string         `json:"created_at"`
	StartedAt  string         `json:"started_at"`
	FinishedAt string         `json:"finished_at"`
}

// terminal 判断状态是否已结束。
func terminal(status Status) bool {
	switch status {
	case StatusDone, StatusError, StatusCancelled:
		return true
	default:
		return false
	}
}

// cloneJob 返回 Job 的值拷贝，并复制切片/指针字段，避免调用方读到内部状态。
func cloneJob(job Job) Job {
	out := job
	out.Warnings = append([]string{}, job.Warnings...)
	if job.Report != nil {
		report := cloneReport(*job.Report)
		out.Report = &report
	}
	if job.Rebuild != nil {
		rebuild := cloneRebuildReport(*job.Rebuild)
		out.Rebuild = &rebuild
	}
	if job.Cleanup != nil {
		cleanup := cloneCleanupResult(*job.Cleanup)
		out.Cleanup = &cleanup
	}
	return out
}

// cloneRebuildReport 深拷贝重建报告中的切片。
func cloneRebuildReport(report RebuildReport) RebuildReport {
	out := report
	out.Warnings = append([]string{}, report.Warnings...)
	return out
}

// cloneCleanupResult 深拷贝清理结果中的切片。
func cloneCleanupResult(result orphan.Result) orphan.Result {
	out := result
	out.Skipped = append([]string{}, result.Skipped...)
	return out
}

// cloneReport 深拷贝修复报告中的切片，防止引擎与调用方共享底层数组。
func cloneReport(report repair.Report) repair.Report {
	out := report
	out.BadVolumes = append([]repair.BadVolume{}, report.BadVolumes...)
	out.AffectedFiles = append([]string{}, report.AffectedFiles...)
	out.AffectedVersions = append([]string{}, report.AffectedVersions...)
	out.RepairedMetadata = append([]string{}, report.RepairedMetadata...)
	out.UnrecoverableFiles = append([]string{}, report.UnrecoverableFiles...)
	out.Warnings = append([]string{}, report.Warnings...)
	out.Errors = append([]string{}, report.Errors...)
	return out
}

// formatTime 按 WebUI 的本地时间风格输出：月日与小时不补零、分钟两位补零。
func formatTime(t time.Time) string {
	t = t.Local()
	return fmt.Sprintf("%d.%d.%d %d:%02d", t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute())
}
