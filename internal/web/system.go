package web

import (
	"net/http"
	"runtime"
	"time"
)

// systemBody 是 /api/system 的响应结构，供前端 System status 页展示只读运行信息。
type systemBody struct {
	OK            bool   `json:"ok"`
	Version       string `json:"version"`
	StartedAt     string `json:"started_at"`
	UptimeSeconds int64  `json:"uptime_seconds"`
	DataDir       string `json:"data_dir"`
	Listen        string `json:"listen"`
	GoVersion     string `json:"go_version"`
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	NumCPU        int    `json:"num_cpu"`
	Goroutines    int    `json:"goroutines"`
	HeapAlloc     uint64 `json:"heap_alloc"`
	HeapSys       uint64 `json:"heap_sys"`
	Sys           uint64 `json:"sys"`
	TasksTotal    int    `json:"tasks_total"`
	ActiveTasks   int    `json:"active_tasks"`
	Warnings      int    `json:"warnings"`
	Errors        int    `json:"errors"`
}

// handleSystem 输出进程与运行时概况。数据全部来自只读查询，不触发任何作业。
func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	snap := s.bus.Snapshot()

	// 零值表示启动时间未知：started_at 仍输出合法的零时刻，uptime 归零，
	// 避免 time.Since 对零时刻溢出成无意义的大数。
	var uptime int64
	if !s.startedAt.IsZero() {
		uptime = int64(time.Since(s.startedAt) / time.Second)
		if uptime < 0 {
			uptime = 0
		}
	}

	writeJSON(w, r, http.StatusOK, systemBody{
		OK:            true,
		Version:       s.version,
		StartedAt:     s.startedAt.UTC().Format(time.RFC3339),
		UptimeSeconds: uptime,
		DataDir:       s.dataDir,
		Listen:        s.listen,
		GoVersion:     runtime.Version(),
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		NumCPU:        runtime.NumCPU(),
		Goroutines:    runtime.NumGoroutine(),
		HeapAlloc:     mem.HeapAlloc,
		HeapSys:       mem.HeapSys,
		Sys:           mem.Sys,
		TasksTotal:    len(snap.Tasks),
		ActiveTasks:   len(snap.Active),
		Warnings:      snap.WarningCount,
		Errors:        snap.ErrorCount,
	})
}
