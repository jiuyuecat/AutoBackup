package web

import (
	"fmt"
	"net/http"

	"autobackup/internal/config"
)

// taskRuns 返回单个任务的运行历史，limit 默认 50、最大 500。
func (s *Server) taskRuns(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if _, err := s.store.GetTask(r.Context(), id); err != nil {
		s.writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}
	limit, err := parseLimit(r, defaultRunsLimit)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "limit 参数必须是 1-500 的正整数")
		return
	}
	runs, err := s.store.ListRuns(r.Context(), id, limit)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "读取运行历史失败")
		return
	}
	writeJSON(w, r, http.StatusOK, runsBody{OK: true, Runs: runDTOs(runs)})
}

// handleLogs 在 P1 阶段用运行历史生成日志摘要；P5 再实现真正的历史日志筛选。
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	taskID := r.URL.Query().Get("task")
	limit, err := parseLimit(r, defaultLogsLimit)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "limit 参数必须是 1-500 的正整数")
		return
	}
	runs, err := s.store.ListRuns(r.Context(), taskID, limit)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "读取运行历史失败")
		return
	}
	logs := make([]logEntry, 0, len(runs))
	for _, run := range runs {
		level := "info"
		if run.Status == "error" {
			level = "error"
		}
		msg := run.Output
		if msg == "" {
			msg = run.Error
		}
		if msg == "" {
			msg = fmt.Sprintf("[%s] 运行结束 (%s)", run.TaskID, run.Status)
		}
		logs = append(logs, logEntry{Time: run.StartedAt, Level: level, Msg: msg})
	}
	writeJSON(w, r, http.StatusOK, logsBody{OK: true, Logs: logs})
}

func runDTOs(runs []config.RunHistory) []runDTO {
	out := make([]runDTO, 0, len(runs))
	for _, run := range runs {
		out = append(out, runDTO{
			ID:         run.ID,
			TaskID:     run.TaskID,
			Kind:       run.Kind,
			StartedAt:  run.StartedAt,
			FinishedAt: run.FinishedAt,
			Status:     run.Status,
			FilesTotal: run.FilesTotal,
			FilesDone:  run.FilesDone,
			BytesTotal: run.BytesTotal,
			BytesDone:  run.BytesDone,
			Output:     run.Output,
			Error:      run.Error,
		})
	}
	return out
}
