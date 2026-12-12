package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"autobackup/internal/backup/incr/orphan"
	"autobackup/internal/config"
	"autobackup/internal/repairjob"
)

// repairJobBody 是校验/修复接口的统一响应。
type repairJobBody struct {
	OK  bool          `json:"ok"`
	Job repairjob.Job `json:"job"`
}

type repairRequestBody struct {
	Mode string `json:"mode"`
	// ReuseLastVerify 表示“校验后直接修复”：repair 会先尝试复用上次 verify
	// 落盘的块级修复计划。字段缺省/为 false 时保持原有全量扫描行为，API 向后兼容。
	ReuseLastVerify bool `json:"reuse_last_verify"`
}

func (s *Server) repairUnavailable(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusServiceUnavailable, "校验/修复管理器未配置")
}

// taskRepair 处理 POST /api/tasks/{id}/repair。请求体可省略，mode 默认 repair。
func (s *Server) taskRepair(w http.ResponseWriter, r *http.Request, id string) {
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

	task, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}
	if task.Type != config.TaskTypeIncremental {
		writeError(w, r, http.StatusBadRequest, repairjob.ErrUnsupportedTask.Error())
		return
	}

	var body repairRequestBody
	if !decodeOptionalJSONBody(w, r, &body) {
		return
	}
	mode := repairjob.Mode(strings.ToLower(strings.TrimSpace(body.Mode)))
	if mode == "" {
		mode = repairjob.ModeRepair
	}
	if mode != repairjob.ModeVerify && mode != repairjob.ModeRepair {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("模式 %q 无效：只支持 verify、repair", body.Mode))
		return
	}

	job, err := s.repair.SubmitRequest(repairjob.SubmitRequest{
		TaskID:          id,
		Mode:            mode,
		ReuseVerifyPlan: body.ReuseLastVerify,
	})
	if err != nil {
		writeRepairSubmitError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, repairJobBody{OK: true, Job: *job})
}

// writeRepairSubmitError 把提交错误映射为 HTTP 状态码。分类逻辑集中在此，
// 写出统一交给 writeError / writeInternalError，避免每个 handler 各自拼状态。
func writeRepairSubmitError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, config.ErrNotFound):
		writeError(w, r, http.StatusNotFound, err.Error())
	case errors.Is(err, repairjob.ErrUnsupportedTask):
		writeError(w, r, http.StatusBadRequest, err.Error())
	case errors.Is(err, repairjob.ErrDuplicateJob):
		writeError(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, repairjob.ErrTaskBusy):
		writeError(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, orphan.ErrProtected), errors.Is(err, orphan.ErrNothingToClean):
		writeError(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, repairjob.ErrManagerStopped):
		writeError(w, r, http.StatusServiceUnavailable, err.Error())
	default:
		if isInternalError(err) {
			writeInternalError(w, r, "提交校验/修复作业失败", err, "校验/修复作业提交失败")
			return
		}
		writeError(w, r, http.StatusBadRequest, err.Error())
	}
}

// handleRepairPath 处理 /api/repair/{jobid} 与 /api/repair/{jobid}/cancel。
func (s *Server) handleRepairPath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/repair/")
	if rest == "" || strings.HasSuffix(rest, "/") {
		writeError(w, r, http.StatusNotFound, "接口不存在")
		return
	}
	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 1:
		s.repairJob(w, r, parts[0])
	case 2:
		if parts[1] != "cancel" {
			writeError(w, r, http.StatusNotFound, "接口不存在")
			return
		}
		s.repairCancel(w, r, parts[0])
	default:
		writeError(w, r, http.StatusNotFound, "接口不存在")
	}
}

// repairJob 处理 GET /api/repair/{jobid}。
func (s *Server) repairJob(w http.ResponseWriter, r *http.Request, jobID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	if s.repair == nil {
		s.repairUnavailable(w, r)
		return
	}
	job, ok := s.repair.Get(jobID)
	if !ok {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("校验/修复作业 %q 不存在", jobID))
		return
	}
	writeJSON(w, r, http.StatusOK, repairJobBody{OK: true, Job: *job})
}

// repairCancel 处理 POST /api/repair/{jobid}/cancel，返回取消后的作业快照。
func (s *Server) repairCancel(w http.ResponseWriter, r *http.Request, jobID string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.repair == nil {
		s.repairUnavailable(w, r)
		return
	}
	if !s.repair.Cancel(jobID) {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("校验/修复作业 %q 不存在", jobID))
		return
	}
	job, ok := s.repair.Get(jobID)
	if !ok {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("校验/修复作业 %q 不存在", jobID))
		return
	}
	writeJSON(w, r, http.StatusOK, repairJobBody{OK: true, Job: *job})
}

// decodeOptionalJSONBody 解析可省略的 JSON 对象请求体；空请求体直接成功。
func decodeOptionalJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, r, http.StatusRequestEntityTooLarge, "请求体过大：上限为 1MB")
			return false
		}
		writeError(w, r, http.StatusBadRequest, "读取请求体失败")
		return false
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return true
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(dst); err != nil {
		writeError(w, r, http.StatusBadRequest, "请求体必须是合法的 JSON 对象")
		return false
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		writeError(w, r, http.StatusBadRequest, "请求体必须是单个 JSON 对象")
		return false
	}
	return true
}
