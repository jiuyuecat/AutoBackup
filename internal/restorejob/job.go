// Package restorejob 管理恢复作业：校验请求、把恢复请求串行排队，并在
// 执行前暂停调度器、等待运行中的备份结束，实现“恢复优先于备份”。
//
// 本包只编排已有的恢复引擎（full.Restore 与 incr/restore.Engine），不实现
// 解压、块读取或路径安全；恢复目标目录由引擎保证所有写入都落在目录内。
// 作业状态保存在内存中，不写 run_history（留给后续阶段）。
package restorejob

import (
	"fmt"
	"time"
)

// Status 是恢复作业状态。
type Status string

// 作业状态取值。
const (
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusDone      Status = "done"
	StatusError     Status = "error"
	StatusCancelled Status = "cancelled"
)

// Job 是一个恢复作业的公开视图。所有时间字段按界面风格使用本地时间
// （例如 2026.12.8 3:04）。
type Job struct {
	ID       string `json:"id"`
	TaskID   string `json:"task_id"`
	TaskType string `json:"task_type"`
	// Kind 是备份载体类型：full 任务为 "backup"，增量为 "incremental"。
	Kind string `json:"kind"`
	// Version 是 full 的 zip 文件名或增量的版本时间（展示用）。
	Version     string   `json:"version"`
	TargetDir   string   `json:"target_dir"`
	Conflict    string   `json:"conflict"`
	Status      Status   `json:"status"`
	Phase       string   `json:"phase"`
	FilesTotal  int64    `json:"files_total"`
	FilesDone   int64    `json:"files_done"`
	BytesTotal  int64    `json:"bytes_total"`
	BytesDone   int64    `json:"bytes_done"`
	CurrentFile string   `json:"current_file"`
	Error       string   `json:"error"`
	Warnings    []string `json:"warnings"`
	Restored    int64    `json:"restored"`
	Skipped     int64    `json:"skipped"`
	ExportZip   bool     `json:"export_zip"`
	Exported    int64    `json:"exported"`
	OutputPath  string   `json:"output_path"`
	StartedAt   string   `json:"started_at"`
	FinishedAt  string   `json:"finished_at"`
	CreatedAt   string   `json:"created_at"`
}

// SubmitRequest 是启动一次恢复的请求。
type SubmitRequest struct {
	TaskID string `json:"task_id"` // 由 Web 路由覆盖为 URL 中的任务 ID
	// SourceID 非空时从自定义恢复目录恢复；TaskID 被忽略。
	SourceID  string   `json:"source_id"`
	VersionID int64    `json:"version_id"`
	Version   string   `json:"version"`
	Paths     []string `json:"paths"`
	TargetDir string   `json:"target_dir"`
	Conflict  string   `json:"conflict"`
	ExportZip bool     `json:"export_zip"`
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

// cloneJob 返回 Job 的值拷贝，并复制 Warnings，避免调用方读到内部切片。
func cloneJob(job Job) Job {
	out := job
	out.Warnings = append([]string{}, job.Warnings...)
	return out
}

// formatTime 按 WebUI 的本地时间风格输出：月日与小时不补零、分钟两位补零。
func formatTime(t time.Time) string {
	t = t.Local()
	return fmt.Sprintf("%d.%d.%d %d:%02d", t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute())
}
