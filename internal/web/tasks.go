package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/scheduler"
)

const (
	// sqliteConstraintPrimaryKey / sqliteConstraintUnique 是 modernc.org/sqlite
	// 的扩展结果码（SQLITE_CONSTRAINT_PRIMARYKEY=1555、SQLITE_CONSTRAINT_UNIQUE=2067）。
	// 不 import 驱动包，避免 web 层依赖数据库实现；这里只按接口取 Code()。
	sqliteConstraintPrimaryKey = 1555
	sqliteConstraintUnique     = 2067
)

const (
	// maxBodyBytes 是写接口请求体上限，避免异常客户端占用内存。
	maxBodyBytes = 1 << 20
	// 日志查询的默认/最大条数。
	defaultLogsLimit = 500
	maxLogsLimit     = 1000
	// maxBatchIDs 限制批量运行/取消的 ID 数，避免一次请求放大成大量串行查询。
	maxBatchIDs = 1000

	// 任务默认值；与 docs/DEVELOPMENT.md 第 5 节 tasks 表的 DEFAULT 一致。
	defaultTaskCompressionLevel = 6
	defaultTaskBlocksize        = 1 << 20
	defaultTaskDblockSize       = 50 << 20
	defaultTaskScheduleDays     = "all"
)

// taskDTO 是任务的 API 表示；字段名与 docs/DEVELOPMENT.md 第 14 节一致。
// Enabled 使用指针以区分“未提供”（默认 true）与显式 false。
type taskDTO struct {
	ID               string      `json:"id"`
	Name             string      `json:"name"`
	Type             string      `json:"type"`
	Enabled          *bool       `json:"enabled"`
	SourcePath       string      `json:"source_path"`
	TargetPath       string      `json:"target_path"`
	Depth            int         `json:"depth"`
	Schedule         string      `json:"schedule"`
	ScheduleDays     string      `json:"schedule_days"`
	CompressionLevel int         `json:"compression_level"`
	AutoDelete       bool        `json:"auto_delete"`
	KeepCount        int         `json:"keep_count"`
	KeepVersions     int         `json:"keep_versions"`
	KeepTime         string      `json:"keep_time"`
	Blocksize        int64       `json:"blocksize"`
	DblockSize       int64       `json:"dblock_size"`
	Filters          []filterDTO `json:"filters"`
	CreatedAt        string      `json:"created_at"`
	UpdatedAt        string      `json:"updated_at"`
	SortOrder        int         `json:"sort_order"`

	// 以下字段由服务端根据调度器与 task_state 填充，写入时忽略。
	Status      string `json:"status"`
	NextRun     string `json:"next_run"`
	LastRun     string `json:"last_run"`
	LastElapsed string `json:"last_elapsed"`
}

// filterDTO 是任务过滤器的 API 表示；ord 由服务端按数组顺序维护。
type filterDTO struct {
	Kind    string `json:"kind"`
	Pattern string `json:"pattern"`
}

type okBody struct {
	OK bool `json:"ok"`
}

type taskBody struct {
	OK   bool    `json:"ok"`
	Task taskDTO `json:"task"`
}

type tasksBody struct {
	OK    bool      `json:"ok"`
	Tasks []taskDTO `json:"tasks"`
}

// logEntry 是 /api/logs 的单条记录，沿用 /api/state 的字段名；date 是
// 日志文件名的日期（YYYY-MM-DD），实时日志没有该字段时不输出。
type logEntry struct {
	Time  string `json:"time"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
	Date  string `json:"date,omitempty"`
}

type logsBody struct {
	OK      bool       `json:"ok"`
	Logs    []logEntry `json:"logs"`
	Total   int        `json:"total"`
	HasMore bool       `json:"has_more"`
}

type batchRequest struct {
	IDs []string `json:"ids"`
}

type batchResult struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type batchBody struct {
	OK      bool          `json:"ok"`
	Results []batchResult `json:"results"`
}

// handleTasks 处理 /api/tasks 的列表与新建。
func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.listTasks(w, r)
	case http.MethodPost:
		s.createTask(w, r)
	default:
		methodNotAllowed(w, r, "GET, HEAD, POST")
	}
}

// handleTaskPath 处理 /api/tasks/ 下的全部路由。路径按段严格拆分，不依赖
// net/http 的 mux 通配；/api/tasks/run 与 /api/tasks/cancel 仅在 POST 时
// 表示批量操作，其余方法仍可访问同名任务。
func (s *Server) handleTaskPath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
	if rest == "" || strings.HasSuffix(rest, "/") {
		writeError(w, r, http.StatusNotFound, "接口不存在")
		return
	}
	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 1:
		id := parts[0]
		switch {
		case id == "run" && r.Method == http.MethodPost:
			s.batchRun(w, r)
		case id == "cancel" && r.Method == http.MethodPost:
			s.batchCancel(w, r)
		case id == "order" && r.Method == http.MethodPut:
			s.reorderTasks(w, r)
		default:
			s.handleTaskItem(w, r, id)
		}
	case 2:
		id, action := parts[0], parts[1]
		if id == "" || action == "" {
			writeError(w, r, http.StatusNotFound, "接口不存在")
			return
		}
		switch action {
		case "run":
			s.taskRun(w, r, id)
		case "cancel":
			s.taskCancel(w, r, id)
		case "pause":
			s.taskPause(w, r, id)
		case "resume":
			s.taskResume(w, r, id)
		case "versions":
			s.taskVersions(w, r, id)
		case "files":
			s.taskFiles(w, r, id)
		case "restore":
			s.taskRestore(w, r, id)
		case "repair":
			s.taskRepair(w, r, id)
		case "rebuild":
			s.taskRebuild(w, r, id)
		case "orphans":
			s.taskOrphans(w, r, id)
		case "export":
			s.taskExport(w, r, id)
		default:
			writeError(w, r, http.StatusNotFound, "接口不存在")
		}
	case 3:
		id, collection, action := parts[0], parts[1], parts[2]
		if id == "" || collection == "" || action == "" {
			writeError(w, r, http.StatusNotFound, "接口不存在")
			return
		}
		if collection == "orphans" && action == "cleanup" {
			s.taskOrphanCleanup(w, r, id)
			return
		}
		writeError(w, r, http.StatusNotFound, "接口不存在")
	case 4:
		id, collection, vid, action := parts[0], parts[1], parts[2], parts[3]
		if id == "" || vid == "" || collection != "versions" || action != "delete" {
			writeError(w, r, http.StatusNotFound, "接口不存在")
			return
		}
		s.taskVersionDelete(w, r, id, vid)
	default:
		writeError(w, r, http.StatusNotFound, "接口不存在")
	}
}

// handleTaskItem 处理单个任务的读取、更新与删除。
func (s *Server) handleTaskItem(w http.ResponseWriter, r *http.Request, id string) {
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.getTask(w, r, id)
	case http.MethodPut:
		s.updateTask(w, r, id)
	case http.MethodDelete:
		s.deleteTask(w, r, id)
	default:
		methodNotAllowed(w, r, "GET, HEAD, PUT, DELETE")
	}
}

func (s *Server) storeUnavailable(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusServiceUnavailable, "任务存储未配置")
}

func (s *Server) schedulerUnavailable(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusServiceUnavailable, "调度器未配置")
}

// refreshScheduler 让调度器立即感知任务的增删改，避免等待默认重载周期后
// 才能手动运行新任务。
func (s *Server) refreshScheduler(ctx context.Context) {
	if s.sched != nil {
		s.sched.Refresh(ctx)
	}
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.store.ListTasks(r.Context())
	if err != nil {
		writeInternalError(w, r, "读取任务列表失败", err, "读取任务列表失败")
		return
	}
	states, err := s.store.ListTaskStates(r.Context())
	if err != nil {
		writeInternalError(w, r, "读取任务状态失败", err, "读取任务状态失败")
		return
	}
	out := make([]taskDTO, 0, len(tasks))
	for _, task := range tasks {
		var taskState *config.TaskState
		if state, ok := states[task.ID]; ok {
			copied := state
			taskState = &copied
		}
		out = append(out, s.taskDTOWithState(task, taskState))
	}
	writeJSON(w, r, http.StatusOK, tasksBody{OK: true, Tasks: out})
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request, id string) {
	task, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}
	dto, err := s.taskDTO(r.Context(), task)
	if err != nil {
		writeInternalError(w, r, "读取任务状态失败", err, "读取任务状态失败")
		return
	}
	writeJSON(w, r, http.StatusOK, taskBody{OK: true, Task: dto})
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	var body taskDTO
	if !decodeJSONBody(w, r, &body) {
		return
	}
	task := taskFromDTO(body)
	now := time.Now().UTC()
	createdAt, err := normalizeTimestamp(task.CreatedAt, now)
	if err != nil {
		writeValidationError(w, r, &validationError{Field: "created_at", Step: 1, Msg: "创建时间必须是 RFC3339 格式"})
		return
	}
	updatedAt, err := normalizeTimestamp(task.UpdatedAt, now)
	if err != nil {
		writeValidationError(w, r, &validationError{Field: "updated_at", Step: 1, Msg: "更新时间必须是 RFC3339 格式"})
		return
	}
	task.CreatedAt = createdAt
	task.UpdatedAt = updatedAt

	if verr := validateTaskInput(task); verr != nil {
		writeValidationError(w, r, verr)
		return
	}
	if verr := normalizeScheduleForWrite(&task); verr != nil {
		writeValidationError(w, r, verr)
		return
	}

	ctx := r.Context()
	_, err = s.store.GetTask(ctx, task.ID)
	switch {
	case err == nil:
		writeValidationError(w, r, &validationError{
			Field: "id",
			Step:  1,
			Msg:   fmt.Sprintf("任务 ID %q 已存在", task.ID),
		})
		return
	case !errors.Is(err, config.ErrNotFound):
		writeInternalError(w, r, "检查任务 ID 失败", err, "检查任务 ID 失败")
		return
	}

	if err := s.store.CreateTask(ctx, &task); err != nil {
		if isUniqueConstraint(err) {
			writeValidationError(w, r, &validationError{
				Field: "id",
				Step:  1,
				Msg:   fmt.Sprintf("任务 ID %q 已存在", task.ID),
			})
			return
		}
		writeInternalError(w, r, "创建任务失败", err, "创建任务失败")
		return
	}
	s.refreshScheduler(ctx)

	saved, err := s.store.GetTask(ctx, task.ID)
	if err != nil {
		writeInternalError(w, r, "读取新建任务失败", err, "读取新建任务失败")
		return
	}
	dto, err := s.taskDTO(ctx, saved)
	if err != nil {
		writeInternalError(w, r, "读取任务状态失败", err, "读取任务状态失败")
		return
	}
	writeJSON(w, r, http.StatusCreated, taskBody{OK: true, Task: dto})
}

func (s *Server) updateTask(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	existing, err := s.store.GetTask(ctx, id)
	if err != nil {
		writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}

	var body taskDTO
	if !decodeJSONBody(w, r, &body) {
		return
	}
	task := taskFromDTO(body)
	task.ID = id
	task.CreatedAt = existing.CreatedAt
	updatedAt, err := normalizeTimestamp(task.UpdatedAt, time.Now().UTC())
	if err != nil {
		writeValidationError(w, r, &validationError{Field: "updated_at", Step: 1, Msg: "更新时间必须是 RFC3339 格式"})
		return
	}
	task.UpdatedAt = updatedAt

	if verr := validateTaskInput(task); verr != nil {
		writeValidationError(w, r, verr)
		return
	}
	if verr := normalizeScheduleForWrite(&task); verr != nil {
		writeValidationError(w, r, verr)
		return
	}

	if err := s.store.UpdateTask(ctx, &task); err != nil {
		if errors.Is(err, config.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, fmt.Sprintf("任务 %q 不存在", id))
			return
		}
		writeInternalError(w, r, "更新任务失败", err, "更新任务失败")
		return
	}
	s.filesCache.invalidateTask(id)
	s.refreshScheduler(ctx)

	saved, err := s.store.GetTask(ctx, id)
	if err != nil {
		writeInternalError(w, r, "读取更新后的任务失败", err, "读取更新后的任务失败")
		return
	}
	dto, err := s.taskDTO(ctx, saved)
	if err != nil {
		writeInternalError(w, r, "读取任务状态失败", err, "读取任务状态失败")
		return
	}
	writeJSON(w, r, http.StatusOK, taskBody{OK: true, Task: dto})
}

func (s *Server) deleteTask(w http.ResponseWriter, r *http.Request, id string) {
	if s.runningOrQueued(id) {
		writeError(w, r, http.StatusConflict, "任务正在运行或排队中，无法删除")
		return
	}
	task, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}

	// 删除任务行会破坏运行中作业依赖的配置与索引，必须先取得任务锁并确认
	// 校验/修复、恢复/导出管理器没有该任务的排队或运行中作业。
	lock, err := s.lockTaskForActivity(id)
	if err != nil {
		// 任务锁被占用或无法准备锁文件时都视为冲突，避免在无法串行化的情况下删除。
		writeError(w, r, http.StatusConflict, err.Error())
		return
	}
	if lock != nil {
		defer s.unlockTaskForActivity(lock)
	}
	if s.repair != nil && s.repair.ActiveTask(id) {
		writeError(w, r, http.StatusConflict, fmt.Sprintf("任务 %s 有校验/修复作业在排队或运行中，无法删除", id))
		return
	}
	if s.restore != nil && s.restore.ActiveTask(id) {
		writeError(w, r, http.StatusConflict, fmt.Sprintf("任务 %s 有恢复/导出作业在排队或运行中，无法删除", id))
		return
	}

	removeData := queryBool(r, "delete_data")
	resolvedTarget := ""
	if removeData {
		tasks, err := s.store.ListTasks(r.Context())
		if err != nil {
			writeInternalError(w, r, "读取任务列表失败", err, "读取任务列表失败")
			return
		}
		resolvedTarget, err = validateTaskDataRemoval(task, s.dataDir, tasks)
		if err != nil {
			writeError(w, r, http.StatusConflict, err.Error())
			return
		}
	}
	if err := s.store.DeleteTask(r.Context(), id); err != nil {
		writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}
	s.filesCache.invalidateTask(id)
	s.refreshScheduler(r.Context())
	var warnings []string
	if removeData {
		target := task.TargetPath
		if resolvedTarget != "" {
			// 删除使用校验后的真实路径，避免删除时再次经过符号链接。
			target = resolvedTarget
		}
		if s.restore != nil {
			// 恢复缓存按用户扫描时输入的路径登记，清理时继续用原路径。
			s.restore.ForgetCustomSources(task.TargetPath)
		}
		warnings = removeTaskData(target, task.ID, s.dataDir)
	}
	// 有 warning 说明数据没有清理干净，不能对客户端谎报 data_removed。
	writeJSON(w, r, http.StatusOK, deleteTaskBody{
		OK:          true,
		DataRemoved: removeData && len(warnings) == 0,
		Warnings:    warnings,
	})
}

// lockTaskForActivity 获取 {data-dir}/locks/{id}.lock，阻止备份、恢复与维护
// 作业在删除、导出等活动期间启动。没有可用数据目录时返回 nil 锁并保持原有
// 行为。
func (s *Server) lockTaskForActivity(taskID string) (fsutil.Lock, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, nil
	}
	dataDir := strings.TrimSpace(s.dataDir)
	if dataDir == "" && s.restore != nil {
		dataDir = strings.TrimSpace(s.restore.DataDir())
	}
	if dataDir == "" {
		return nil, nil
	}
	lock, err := fsutil.NewLock(filepath.Join(dataDir, "locks", taskID+".lock"))
	if err != nil {
		return nil, fmt.Errorf("准备任务锁失败: %w", err)
	}
	if err := lock.Lock(); err != nil {
		_ = lock.Close()
		if errors.Is(err, fsutil.ErrLocked) {
			return nil, fmt.Errorf("%w：任务正在运行或维护中，无法执行该操作（任务锁被占用）", fsutil.ErrLocked)
		}
		return nil, fmt.Errorf("获取任务锁失败: %w", err)
	}
	return lock, nil
}

// unlockTaskForActivity 释放活动任务持有的任务锁。
func (s *Server) unlockTaskForActivity(lock fsutil.Lock) {
	if lock == nil {
		return
	}
	_ = lock.Unlock()
	_ = lock.Close()
}

// taskRun 手动把任务加入队列；已在运行/排队时返回 409。
func (s *Server) taskRun(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if _, err := s.store.GetTask(r.Context(), id); err != nil {
		writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}
	if s.sched == nil {
		s.schedulerUnavailable(w, r)
		return
	}
	if !s.sched.Enqueue(id) {
		writeError(w, r, http.StatusConflict, "任务已在运行或排队中，或调度器尚未加载该任务")
		return
	}
	writeJSON(w, r, http.StatusOK, okBody{OK: true})
}

// taskCancel 取消运行中或排队中的任务。
func (s *Server) taskCancel(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if _, err := s.store.GetTask(r.Context(), id); err != nil {
		writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}
	if s.sched == nil {
		s.schedulerUnavailable(w, r)
		return
	}
	if !s.sched.Cancel(id) {
		writeError(w, r, http.StatusConflict, "任务不在调度器中")
		return
	}
	writeJSON(w, r, http.StatusOK, okBody{OK: true})
}

// taskPause 暂停运行中或排队中的任务；任务不存在/状态不符时返回 409。
func (s *Server) taskPause(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if _, err := s.store.GetTask(r.Context(), id); err != nil {
		writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}
	if s.sched == nil {
		s.schedulerUnavailable(w, r)
		return
	}
	if !s.sched.PauseTask(id) {
		writeError(w, r, http.StatusConflict, "任务不在运行或排队中，无法暂停")
		return
	}
	writeJSON(w, r, http.StatusOK, okBody{OK: true})
}

// taskResume 恢复已暂停的任务；任务不存在或未暂停时返回 409。
func (s *Server) taskResume(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if _, err := s.store.GetTask(r.Context(), id); err != nil {
		writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return
	}
	if s.sched == nil {
		s.schedulerUnavailable(w, r)
		return
	}
	if !s.sched.ResumeTask(id) {
		writeError(w, r, http.StatusConflict, "任务未暂停或不在调度器中")
		return
	}
	writeJSON(w, r, http.StatusOK, okBody{OK: true})
}

// batchRun 批量运行；逐项返回结果，部分失败仍返回 200。
func (s *Server) batchRun(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if s.sched == nil {
		s.schedulerUnavailable(w, r)
		return
	}
	ids, ok := decodeBatchIDs(w, r)
	if !ok {
		return
	}
	existing, err := s.store.ExistingTaskIDs(r.Context(), ids)
	if err != nil {
		writeInternalError(w, r, "批量查询任务 ID 失败", err, "读取任务失败")
		return
	}
	results := make([]batchResult, 0, len(ids))
	for _, id := range ids {
		result := batchResult{ID: id}
		switch {
		case strings.TrimSpace(id) == "":
			result.Error = "任务 ID 不能为空"
		case !existing[id]:
			result.Error = fmt.Sprintf("任务 %q 不存在", id)
		case s.sched.Enqueue(id):
			result.OK = true
		default:
			result.Error = "任务已在运行或排队中，或调度器尚未加载该任务"
		}
		results = append(results, result)
	}
	writeJSON(w, r, http.StatusOK, batchBody{OK: true, Results: results})
}

// batchCancel 批量取消；逐项返回结果，部分失败仍返回 200。
func (s *Server) batchCancel(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if s.sched == nil {
		s.schedulerUnavailable(w, r)
		return
	}
	ids, ok := decodeBatchIDs(w, r)
	if !ok {
		return
	}
	existing, err := s.store.ExistingTaskIDs(r.Context(), ids)
	if err != nil {
		writeInternalError(w, r, "批量查询任务 ID 失败", err, "读取任务失败")
		return
	}
	results := make([]batchResult, 0, len(ids))
	for _, id := range ids {
		result := batchResult{ID: id}
		switch {
		case strings.TrimSpace(id) == "":
			result.Error = "任务 ID 不能为空"
		case !existing[id]:
			result.Error = fmt.Sprintf("任务 %q 不存在", id)
		case s.sched.Cancel(id):
			result.OK = true
		default:
			result.Error = "任务不在调度器中"
		}
		results = append(results, result)
	}
	writeJSON(w, r, http.StatusOK, batchBody{OK: true, Results: results})
}

// reorderTasks 处理 PUT /api/tasks/order：按给定 id 顺序一次性保存 sort_order。
// 与批量运行/取消不同，重复 id 是不合法请求（顺序有歧义），必须返回 400。
func (s *Server) reorderTasks(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	var body batchRequest
	if !decodeJSONBody(w, r, &body) {
		return
	}
	if len(body.IDs) == 0 {
		writeError(w, r, http.StatusBadRequest, "ids 不能为空")
		return
	}
	if len(body.IDs) > maxBatchIDs {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("ids 数量不能超过 %d", maxBatchIDs))
		return
	}
	ids := make([]string, 0, len(body.IDs))
	seen := make(map[string]struct{}, len(body.IDs))
	for _, raw := range body.IDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			writeError(w, r, http.StatusBadRequest, "任务 ID 不能为空")
			return
		}
		if _, exists := seen[id]; exists {
			writeError(w, r, http.StatusBadRequest, fmt.Sprintf("任务 ID %q 重复", id))
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}

	ctx := r.Context()
	if err := s.store.ReorderTasks(ctx, ids); err != nil {
		if errors.Is(err, config.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, "排序任务不存在")
			return
		}
		writeInternalError(w, r, "保存任务顺序失败", err, "保存任务顺序失败")
		return
	}
	s.refreshScheduler(ctx)
	writeJSON(w, r, http.StatusOK, okBody{OK: true})
}

func decodeBatchIDs(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	var body batchRequest
	if !decodeJSONBody(w, r, &body) {
		return nil, false
	}
	if len(body.IDs) == 0 {
		writeError(w, r, http.StatusBadRequest, "ids 不能为空")
		return nil, false
	}
	if len(body.IDs) > maxBatchIDs {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("ids 数量不能超过 %d", maxBatchIDs))
		return nil, false
	}
	seen := make(map[string]struct{}, len(body.IDs))
	ids := make([]string, 0, len(body.IDs))
	for _, raw := range body.IDs {
		id := strings.TrimSpace(raw)
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids, true
}

// runningOrQueued 判断任务是否正在运行或排队；调度器不可用时按空闲处理。
func (s *Server) runningOrQueued(id string) bool {
	if s.sched == nil {
		return false
	}
	switch s.sched.Status(id) {
	case "running", "queued":
		return true
	default:
		return false
	}
}

// taskDTO 把数据库任务与调度器/task_state 信息合并为 API 表示。
func (s *Server) taskDTO(ctx context.Context, task config.Task) (taskDTO, error) {
	ts, err := s.store.GetTaskState(ctx, task.ID)
	switch {
	case err == nil:
		return s.taskDTOWithState(task, &ts), nil
	case errors.Is(err, config.ErrNotFound):
		// 新建任务的初始状态行缺失时按空状态处理。
		return s.taskDTOWithState(task, nil), nil
	default:
		return taskDTO{}, err
	}
}

// taskDTOWithState 用已读取的状态（nil 表示缺失）构造 DTO，供单任务与
// 批量列表共用，避免列表接口逐任务查询 task_state。
func (s *Server) taskDTOWithState(task config.Task, ts *config.TaskState) taskDTO {
	dto := taskFromConfig(task)
	dto.Status = "idle"

	if ts != nil {
		dto.LastRun = formatLocalTime(ts.LastRun)
		dto.NextRun = formatLocalTime(ts.NextRun)
		if ts.LastElapsedMS > 0 {
			dto.LastElapsed = formatElapsed(ts.LastElapsedMS)
		}
	}

	if s.sched != nil {
		dto.Status = s.sched.Status(task.ID)
		if next, ok := s.sched.NextRun(task.ID); ok {
			dto.NextRun = formatDisplayTime(next)
		}
	}
	return dto
}

// taskFromDTO 只读取可写字段；sort_order 由 DAO 维护，写入请求携带时不生效。
func taskFromDTO(dto taskDTO) config.Task {
	enabled := true
	if dto.Enabled != nil {
		enabled = *dto.Enabled
	}
	task := config.Task{
		ID:               dto.ID,
		Name:             dto.Name,
		Type:             dto.Type,
		Enabled:          enabled,
		SourcePath:       dto.SourcePath,
		TargetPath:       dto.TargetPath,
		Depth:            dto.Depth,
		Schedule:         dto.Schedule,
		ScheduleDays:     dto.ScheduleDays,
		CompressionLevel: dto.CompressionLevel,
		AutoDelete:       dto.AutoDelete,
		KeepCount:        dto.KeepCount,
		KeepVersions:     dto.KeepVersions,
		KeepTime:         dto.KeepTime,
		Blocksize:        dto.Blocksize,
		DblockSize:       dto.DblockSize,
		CreatedAt:        dto.CreatedAt,
		UpdatedAt:        dto.UpdatedAt,
	}
	if len(dto.Filters) > 0 {
		task.Filters = make([]config.Filter, 0, len(dto.Filters))
		for i, f := range dto.Filters {
			task.Filters = append(task.Filters, config.Filter{
				Kind:    f.Kind,
				Pattern: f.Pattern,
				Ord:     (i + 1) * 10,
			})
		}
	}
	normalizeTaskDefaults(&task)
	return task
}

// normalizeTaskDefaults 把 API/YAML 中省略的字段归一为文档默认值，避免依赖
// tasks 表的 DEFAULT（CreateTask 会显式写入全部列）。full 任务不使用增量
// 字段，统一回到默认值/零值，防止把非法值带进数据库。
func normalizeTaskDefaults(task *config.Task) {
	if strings.TrimSpace(task.ScheduleDays) == "" {
		task.ScheduleDays = defaultTaskScheduleDays
	} else {
		task.ScheduleDays = strings.TrimSpace(task.ScheduleDays)
	}
	if task.CompressionLevel == 0 {
		task.CompressionLevel = defaultTaskCompressionLevel
	}
	switch task.Type {
	case config.TaskTypeIncremental:
		if task.Blocksize == 0 {
			task.Blocksize = defaultTaskBlocksize
		}
		if task.DblockSize == 0 {
			task.DblockSize = defaultTaskDblockSize
		}
	case config.TaskTypeFull:
		task.Blocksize = defaultTaskBlocksize
		task.DblockSize = defaultTaskDblockSize
		task.KeepVersions = 0
		task.KeepTime = ""
	}
}

// normalizeScheduleForWrite 让多时间点固定计划以升序去重的格式落库。
// 校验已在调用前完成，这里只负责规范化；sort_order 不属于写入字段，不受影响。
func normalizeScheduleForWrite(task *config.Task) *validationError {
	normalized, err := scheduler.NormalizeSchedule(task.Schedule)
	if err != nil {
		return &validationError{
			Field: "schedule",
			Step:  4,
			Msg:   fmt.Sprintf("调度计划 %q 无效: %v", task.Schedule, err),
		}
	}
	task.Schedule = normalized
	return nil
}

func boolPtr(value bool) *bool {
	return &value
}

func taskFromConfig(task config.Task) taskDTO {
	dto := taskDTO{
		ID:               task.ID,
		Name:             task.Name,
		Type:             task.Type,
		Enabled:          boolPtr(task.Enabled),
		SourcePath:       task.SourcePath,
		TargetPath:       task.TargetPath,
		Depth:            task.Depth,
		Schedule:         task.Schedule,
		ScheduleDays:     task.ScheduleDays,
		CompressionLevel: task.CompressionLevel,
		AutoDelete:       task.AutoDelete,
		KeepCount:        task.KeepCount,
		KeepVersions:     task.KeepVersions,
		KeepTime:         task.KeepTime,
		Blocksize:        task.Blocksize,
		DblockSize:       task.DblockSize,
		CreatedAt:        task.CreatedAt,
		UpdatedAt:        task.UpdatedAt,
		SortOrder:        task.SortOrder,
		Filters:          make([]filterDTO, 0, len(task.Filters)),
	}
	for _, f := range task.Filters {
		dto.Filters = append(dto.Filters, filterDTO{Kind: f.Kind, Pattern: f.Pattern})
	}
	return dto
}

// decodeJSONBody 解析写接口的 JSON 请求体，出错时已写入响应。
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, r, http.StatusRequestEntityTooLarge, "请求体过大：上限为 1MB")
			return false
		}
		writeError(w, r, http.StatusBadRequest, "请求体必须是合法的 JSON 对象")
		return false
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		writeError(w, r, http.StatusBadRequest, "请求体必须是单个 JSON 对象")
		return false
	}
	return true
}

// formatDisplayTime 按界面格式输出本地时间：月日不补零、小时不补零、分钟两位
// 补零，例如 2026.12.8 3:05。
func formatDisplayTime(t time.Time) string {
	t = t.Local()
	return fmt.Sprintf("%d.%d.%d %d:%02d", t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute())
}

func formatLocalTime(value string) string {
	if value == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	return formatDisplayTime(t)
}

func formatElapsed(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d >= time.Minute {
		return fmt.Sprintf("%.1fm", d.Minutes())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// isUniqueConstraint 判断错误是否来自唯一约束冲突（任务 ID 已存在）。
//
// modernc.org/sqlite 的错误类型暴露 Code() 扩展结果码：
// SQLITE_CONSTRAINT_PRIMARYKEY(1555) / SQLITE_CONSTRAINT_UNIQUE(2067)。
// config 包用 %w 包装，所以用 errors.As 沿错误链查找。这里只依赖
// `Code() int` 接口，避免 web 层 import 具体数据库驱动；若错误链没有该接口，
// 退回文案匹配（集中在此函数，勿在别处复制）。
func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	var coder interface{ Code() int }
	if errors.As(err, &coder) {
		switch coder.Code() {
		case sqliteConstraintPrimaryKey, sqliteConstraintUnique:
			return true
		}
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}
