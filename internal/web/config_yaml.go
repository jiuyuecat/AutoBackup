package web

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"autobackup/internal/config"

	"gopkg.in/yaml.v3"
)

// configYAMLVersion 是手动导入导出的文件格式版本；版本不符直接拒绝。
const configYAMLVersion = 1

// configFile 是 YAML 导入导出的顶层结构，见 docs/DEVELOPMENT.md 第 14.3 节。
type configFile struct {
	Version int              `yaml:"version"`
	Tasks   []configTaskYAML `yaml:"tasks"`
}

// configTaskYAML 是任务在 YAML 中的表示；字段名与数据库列名保持一致。
type configTaskYAML struct {
	ID               string       `yaml:"id"`
	Name             string       `yaml:"name"`
	Type             string       `yaml:"type"`
	Enabled          bool         `yaml:"enabled"`
	SourcePath       string       `yaml:"source_path"`
	TargetPath       string       `yaml:"target_path"`
	Depth            int          `yaml:"depth"`
	Schedule         string       `yaml:"schedule"`
	ScheduleDays     string       `yaml:"schedule_days"`
	CompressionLevel int          `yaml:"compression_level"`
	AutoDelete       bool         `yaml:"auto_delete"`
	KeepCount        int          `yaml:"keep_count"`
	KeepVersions     int          `yaml:"keep_versions"`
	KeepTime         string       `yaml:"keep_time"`
	Blocksize        int64        `yaml:"blocksize"`
	DblockSize       int64        `yaml:"dblock_size"`
	Filters          []filterYAML `yaml:"filters"`
}

type filterYAML struct {
	Kind    string `yaml:"kind"`
	Pattern string `yaml:"pattern"`
}

type configImportItem struct {
	ID     string `json:"id"`
	Action string `json:"action"`
}

type configImportError struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

type configImportBody struct {
	OK       bool                `json:"ok"`
	Imported []configImportItem  `json:"imported"`
	Errors   []configImportError `json:"errors"`
}

// handleConfigExport 导出全部任务为 YAML 附件。
func (s *Server) handleConfigExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}

	tasks, err := s.store.ListTasks(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "读取任务列表失败")
		return
	}

	doc := configFile{Version: configYAMLVersion, Tasks: make([]configTaskYAML, 0, len(tasks))}
	for _, task := range tasks {
		doc.Tasks = append(doc.Tasks, taskToYAML(task))
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		writeError(w, r, http.StatusInternalServerError, "生成 YAML 失败")
		return
	}
	if err := enc.Close(); err != nil {
		writeError(w, r, http.StatusInternalServerError, "生成 YAML 失败")
		return
	}

	h := w.Header()
	h.Set("Content-Type", "application/yaml; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="autobackup-tasks.yaml"`)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

// handleConfigImport 从 YAML 导入任务：按 ID upsert，逐任务返回成功或错误，
// 部分失败仍返回 200。YAML 只用于手工导入导出，不参与运行时配置。
func (s *Server) handleConfigImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, r, http.StatusRequestEntityTooLarge, "请求体过大：上限为 1MB")
			return
		}
		writeError(w, r, http.StatusBadRequest, "读取请求体失败")
		return
	}

	var doc configFile
	if err := yaml.Unmarshal(data, &doc); err != nil {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("YAML 解析失败: %v", err))
		return
	}
	if doc.Version != configYAMLVersion {
		writeError(w, r, http.StatusBadRequest, "YAML 版本必须为 1")
		return
	}
	if len(doc.Tasks) == 0 {
		writeError(w, r, http.StatusBadRequest, "YAML 中没有任务")
		return
	}

	out := configImportBody{
		OK:       true,
		Imported: make([]configImportItem, 0, len(doc.Tasks)),
		Errors:   make([]configImportError, 0),
	}
	now := time.Now().UTC().Format(time.RFC3339)
	ctx := r.Context()
	for _, item := range doc.Tasks {
		task := taskFromYAML(item)
		task.CreatedAt = now
		task.UpdatedAt = now

		if msg := validateImportedTask(task); msg != "" {
			out.Errors = append(out.Errors, configImportError{ID: task.ID, Error: msg})
			continue
		}

		existing, err := s.store.GetTask(ctx, task.ID)
		switch {
		case err == nil:
			// 导入更新保留原创建时间。
			task.CreatedAt = existing.CreatedAt
			if err := s.store.UpdateTask(ctx, &task); err != nil {
				out.Errors = append(out.Errors, configImportError{ID: task.ID, Error: "更新任务失败"})
				continue
			}
			out.Imported = append(out.Imported, configImportItem{ID: task.ID, Action: "updated"})
		case errors.Is(err, config.ErrNotFound):
			if err := s.store.CreateTask(ctx, &task); err != nil {
				out.Errors = append(out.Errors, configImportError{ID: task.ID, Error: "创建任务失败"})
				continue
			}
			out.Imported = append(out.Imported, configImportItem{ID: task.ID, Action: "created"})
		default:
			out.Errors = append(out.Errors, configImportError{ID: task.ID, Error: "读取任务失败"})
		}
	}

	// 让新任务立即进入调度器，无需等待默认重载周期。
	s.refreshScheduler(ctx)

	writeJSON(w, r, http.StatusOK, out)
}

func taskToYAML(task config.Task) configTaskYAML {
	out := configTaskYAML{
		ID:               task.ID,
		Name:             task.Name,
		Type:             task.Type,
		Enabled:          task.Enabled,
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
		Filters:          make([]filterYAML, 0, len(task.Filters)),
	}
	for _, f := range task.Filters {
		out.Filters = append(out.Filters, filterYAML{Kind: f.Kind, Pattern: f.Pattern})
	}
	return out
}

func taskFromYAML(item configTaskYAML) config.Task {
	task := config.Task{
		ID:               item.ID,
		Name:             item.Name,
		Type:             item.Type,
		Enabled:          item.Enabled,
		SourcePath:       item.SourcePath,
		TargetPath:       item.TargetPath,
		Depth:            item.Depth,
		Schedule:         item.Schedule,
		ScheduleDays:     item.ScheduleDays,
		CompressionLevel: item.CompressionLevel,
		AutoDelete:       item.AutoDelete,
		KeepCount:        item.KeepCount,
		KeepVersions:     item.KeepVersions,
		KeepTime:         item.KeepTime,
		Blocksize:        item.Blocksize,
		DblockSize:       item.DblockSize,
	}
	if len(item.Filters) > 0 {
		task.Filters = make([]config.Filter, 0, len(item.Filters))
		for i, f := range item.Filters {
			task.Filters = append(task.Filters, config.Filter{
				Kind:    f.Kind,
				Pattern: f.Pattern,
				Ord:     (i + 1) * 10,
			})
		}
	}
	return task
}

// validateImportedTask 复用 config.ValidateTask 与 Web 任务的增强校验。
// 全量任务不使用块参数：校验时补默认值，与 POST /api/tasks 的口径一致。
func validateImportedTask(task config.Task) string {
	base := task
	if base.Type == config.TaskTypeFull {
		if base.Blocksize <= 0 {
			base.Blocksize = 1
		}
		if base.DblockSize <= 0 {
			base.DblockSize = 1
		}
		base.KeepVersions = 0
		base.KeepTime = ""
	}
	if err := config.ValidateTask(base); err != nil {
		return err.Error()
	}
	if verr := validateTaskInput(task); verr != nil {
		return verr.Msg
	}
	return ""
}
