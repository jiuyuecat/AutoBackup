package web

import (
	"fmt"
	"net/http"
	"strings"

	"autobackup/internal/backup/incr/orphan"
	"autobackup/internal/repairjob"
)

// orphanBody 是未记录卷分析接口的响应。
type orphanBody struct {
	OK     bool          `json:"ok"`
	Report orphan.Report `json:"report"`
}

type orphanCleanupBody struct {
	Mode  string   `json:"mode"`
	Names []string `json:"names"`
	// Others 是分析结果中 Report.Others 的相对路径，精确匹配；与 Names
	// 都为空时清理全部未记录卷，只带 Others 时只清理这些文件。
	Others []string `json:"others"`
	// AllowDList 表示用户已确认连同未记录的 dlist 一起处理。
	AllowDList bool `json:"allow_dlist"`
}

// taskOrphans 处理 GET /api/tasks/{id}/orphans：列出目标目录中索引库未记录
// 的卷，并给出是否可清理的判断。只读，不修改任何文件。
func (s *Server) taskOrphans(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	if s.repair == nil {
		s.repairUnavailable(w, r)
		return
	}
	report, err := s.repair.AnalyzeOrphans(r.Context(), id)
	if err != nil {
		writeRepairSubmitError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, orphanBody{OK: true, Report: report})
}

// taskRebuild 处理 POST /api/tasks/{id}/rebuild：从目标目录的 dlist/dindex/
// dblock 重建任务索引库。旧索引库会备份为 .bak-时间戳。
func (s *Server) taskRebuild(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.repair == nil {
		s.repairUnavailable(w, r)
		return
	}
	job, err := s.repair.SubmitRequest(repairjob.SubmitRequest{
		TaskID: id,
		Mode:   repairjob.ModeRebuild,
	})
	if err != nil {
		writeRepairSubmitError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, repairJobBody{OK: true, Job: *job})
}

// taskOrphanCleanup 处理 POST /api/tasks/{id}/orphans/cleanup：把未记录的卷
// 移入目标目录下的 orphan-时间戳 目录，或彻底删除。
func (s *Server) taskOrphanCleanup(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.repair == nil {
		s.repairUnavailable(w, r)
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}

	var body orphanCleanupBody
	if !decodeOptionalJSONBody(w, r, &body) {
		return
	}
	mode := orphan.CleanupMode(strings.ToLower(strings.TrimSpace(body.Mode)))
	switch mode {
	case "":
		mode = orphan.ModeQuarantine
	case orphan.ModeQuarantine, orphan.ModeDelete:
	default:
		writeError(w, r, http.StatusBadRequest,
			fmt.Sprintf("清理方式 %q 无效：只支持 quarantine、delete", body.Mode))
		return
	}

	job, err := s.repair.SubmitRequest(repairjob.SubmitRequest{
		TaskID:      id,
		Mode:        repairjob.ModeCleanup,
		Context:     r.Context(),
		Names:       body.Names,
		Others:      body.Others,
		CleanupMode: mode,
		AllowDList:  body.AllowDList,
	})
	if err != nil {
		writeRepairSubmitError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, repairJobBody{OK: true, Job: *job})
}
