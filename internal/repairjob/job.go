// Package repairjob 管理校验/坏卷修复作业：把请求串行排队，在执行前暂停
// 调度器、等待运行中的备份结束并获取任务锁，然后调用 repair 引擎。
//
// 本包不实现校验与修复逻辑；作业状态只保存在内存中，不写 run_history。
package repairjob

import (
	"fmt"
	"time"

	"autobackup/internal/backup/incr/repair"
)

// Status 是校验/修复作业状态。
type Status string

// 作业状态取值。
const (
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusDone      Status = "done"
	StatusError     Status = "error"
	StatusCancelled Status = "cancelled"
)

// Job 是一个校验/修复作业的公开视图。所有时间字段按界面风格使用本地时间
// （例如 2026.12.8 3:04）。
type Job struct {
	ID     string      `json:"id"`
	TaskID string      `json:"task_id"`
	Mode   repair.Mode `json:"mode"`
	Status Status      `json:"status"`
	Phase  string      `json:"phase"`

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

// cloneJob 返回 Job 的值拷贝，并复制切片字段，避免调用方读到内部状态。
func cloneJob(job Job) Job {
	out := job
	out.Warnings = append([]string{}, job.Warnings...)
	if job.Report != nil {
		report := cloneReport(*job.Report)
		out.Report = &report
	}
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
