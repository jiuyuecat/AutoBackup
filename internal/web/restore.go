package web

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"autobackup/internal/backup/incr/index"
	incrrestore "autobackup/internal/backup/incr/restore"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/restorejob"
)

const (
	defaultFilesLimit = 200
	maxFilesLimit     = 1000
)

// versionDTO 是版本列表的一项。full 使用 name/size/mtime，incremental 使用
// id/timestamp/display/file_count/total_size 等字段。
type versionDTO struct {
	Kind      string `json:"kind"`
	Name      string `json:"name,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Mtime     string `json:"mtime,omitempty"`
	ID        int64  `json:"id,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
	Display   string `json:"display,omitempty"`
	FileCount int64  `json:"file_count,omitempty"`
	TotalSize int64  `json:"total_size,omitempty"`
	IsFull    bool   `json:"is_full,omitempty"`
	SourceOS  string `json:"source_os,omitempty"`
}

type versionsBody struct {
	OK       bool         `json:"ok"`
	Versions []versionDTO `json:"versions"`
}

// fileDTO 是扁平化的版本条目；前端根据 path 的父目录聚合文件树。
type fileDTO struct {
	Path       string `json:"path"`
	Type       string `json:"type"`
	Size       int64  `json:"size"`
	MtimeNS    int64  `json:"mtime_ns"`
	Mode       uint32 `json:"mode"`
	Attrs      uint32 `json:"attrs"`
	UID        uint32 `json:"uid"`
	GID        uint32 `json:"gid"`
	LinkTarget string `json:"link_target,omitempty"`
}

type filesBody struct {
	OK    bool      `json:"ok"`
	Files []fileDTO `json:"files"`
	// Total 是当前目录直接子项总数；RecordsTotal 是当前目录（含所有层级）
	// 的文件记录总数，供界面显示“本版本共 N 条记录”。
	Total        int `json:"total"`
	RecordsTotal int `json:"records_total"`
}

type restoreSubmitBody struct {
	OK    bool   `json:"ok"`
	JobID string `json:"job_id"`
}

type restoreJobBody struct {
	OK  bool           `json:"ok"`
	Job restorejob.Job `json:"job"`
}

type customScanRequest struct {
	Path string `json:"path"`
}

type customScanBody struct {
	OK     bool                        `json:"ok"`
	Source restorejob.CustomSourceInfo `json:"source"`
}

// restoreScan 处理 POST /api/restore/scan：扫描自定义备份目录，为增量目录
// 重建临时索引，返回可继续使用的恢复源。
func (s *Server) restoreScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.restore == nil {
		s.restoreUnavailable(w, r)
		return
	}
	var req customScanRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	source, err := s.restore.ScanCustomSource(r.Context(), req.Path)
	if err != nil {
		if isInternalError(err) {
			logWebError("扫描恢复目录失败", err)
			writeError(w, r, http.StatusInternalServerError, "扫描恢复目录失败")
			return
		}
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("扫描恢复目录失败: %v", err))
		return
	}
	writeJSON(w, r, http.StatusOK, customScanBody{OK: true, Source: source})
}

func (s *Server) restoreUnavailable(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusServiceUnavailable, "恢复管理器未配置")
}

// customSourceFor 解析 custom:<token> 形式的恢复源；失败时已写响应。
func (s *Server) customSourceFor(w http.ResponseWriter, r *http.Request, id string) (*restorejob.CustomSource, bool) {
	token, ok := restorejob.CustomSourceToken(id)
	if !ok {
		writeError(w, r, http.StatusBadRequest, "不是自定义恢复源")
		return nil, false
	}
	if s.restore == nil {
		s.restoreUnavailable(w, r)
		return nil, false
	}
	source, ok := s.restore.GetCustomSource(token)
	if !ok {
		writeError(w, r, http.StatusNotFound, "自定义恢复源不存在，请重新扫描目录")
		return nil, false
	}
	return &source, true
}

// restoreSource 解析 URL 中的恢复来源：普通任务从存储读取配置，custom: 前缀
// 使用已扫描的自定义目录。返回任务与索引目录。
func (s *Server) restoreSource(w http.ResponseWriter, r *http.Request, id string) (config.Task, string, bool) {
	if _, custom := restorejob.CustomSourceToken(id); custom {
		source, ok := s.customSourceFor(w, r, id)
		if !ok {
			return config.Task{}, "", false
		}
		return source.Task(), source.IndexDir, true
	}
	task, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
		return config.Task{}, "", false
	}
	indexDir := ""
	if s.restore != nil {
		indexDir = filepath.Join(s.restore.DataDir(), "index")
	}
	return task, indexDir, true
}

// taskVersions 处理 GET /api/tasks/{id}/versions。
func (s *Server) taskVersions(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if s.restore == nil {
		s.restoreUnavailable(w, r)
		return
	}
	task, indexDir, ok := s.restoreSource(w, r, id)
	if !ok {
		return
	}

	versions := make([]versionDTO, 0)
	var err error
	switch task.Type {
	case config.TaskTypeFull:
		versions, err = s.fullVersions(task.TargetPath, task.ID)
	case config.TaskTypeIncremental:
		versions, err = s.incrementalVersions(r, indexDir, task.ID)
	default:
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("任务 %s 的类型 %q 不受支持", task.ID, task.Type))
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("读取版本列表失败: %v", err))
		return
	}
	writeJSON(w, r, http.StatusOK, versionsBody{OK: true, Versions: versions})
}

// fullVersions 扫描备份目标目录中的 zip；目录不存在时返回空列表。
func (s *Server) fullVersions(targetDir, taskID string) ([]versionDTO, error) {
	if _, err := os.Stat(targetDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []versionDTO{}, nil
		}
		return nil, err
	}
	versions, err := restorejob.ListFullVersions(targetDir, taskID)
	if err != nil {
		return nil, err
	}
	out := make([]versionDTO, 0, len(versions))
	for _, version := range versions {
		out = append(out, versionDTO{
			Kind:  config.TaskTypeFull,
			Name:  version.Name,
			Size:  version.Size,
			Mtime: formatDisplayTime(version.MTime),
		})
	}
	return out, nil
}

// incrementalVersions 读取索引库中的 fileset 列表；索引库不存在时返回空列表。
func (s *Server) incrementalVersions(r *http.Request, indexDir, taskID string) ([]versionDTO, error) {
	dbPath := filepath.Join(indexDir, taskID+".db")
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []versionDTO{}, nil
		}
		return nil, err
	}
	db, err := index.Open(dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	fileSets, err := db.ListFileSets(r.Context())
	if err != nil {
		return nil, err
	}
	out := make([]versionDTO, 0, len(fileSets))
	for _, fileSet := range fileSets {
		out = append(out, versionDTO{
			Kind:      config.TaskTypeIncremental,
			ID:        fileSet.ID,
			Timestamp: fileSet.Timestamp,
			Display:   formatVersionTime(fileSet.Timestamp),
			FileCount: fileSet.FileCount,
			TotalSize: fileSet.TotalSize,
			IsFull:    fileSet.IsFull,
			SourceOS:  fileSet.SourceOS,
		})
	}
	return out, nil
}

// taskFiles 处理 GET /api/tasks/{id}/files?version=...&path=...&offset=&limit=。
func (s *Server) taskFiles(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}
	if s.restore == nil {
		s.restoreUnavailable(w, r)
		return
	}

	task, indexDir, ok := s.restoreSource(w, r, id)
	if !ok {
		return
	}

	query := r.URL.Query()
	version := strings.TrimSpace(query.Get("version"))
	if version == "" {
		writeError(w, r, http.StatusBadRequest, "version 参数不能为空")
		return
	}
	offset, limit, err := parseFileQuery(query.Get("offset"), query.Get("limit"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	prefix := normalizePathPrefix(query.Get("path"))

	cacheSource := strings.TrimSpace(id)
	cacheVersion := version
	var files []fileDTO
	generation := ""
	switch task.Type {
	case config.TaskTypeFull:
		files, generation, err = s.fullFiles(task.TargetPath, task.ID, version, cacheSource)
	case config.TaskTypeIncremental:
		// version=0 必须先解析为具体 fileset ID，否则新版本提交后旧缓存仍
		// 会以 "0" 为 key 返回过期内容。解析只需读最新版本元数据，不会
		// 重复读取整版本记录。
		cacheVersion, err = s.resolveIncrementalVersionForFiles(r, indexDir, task.ID, version)
		if err == nil {
			files, err = s.incrementalFiles(r, indexDir, task.ID, cacheVersion, cacheSource)
		}
	default:
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("任务 %s 的类型 %q 不受支持", task.ID, task.Type))
		return
	}
	if err != nil {
		var statusErr *restoreStatusError
		if errors.As(err, &statusErr) {
			writeError(w, r, statusErr.status, statusErr.Error())
			return
		}
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("读取版本文件失败: %v", err))
		return
	}

	// 目录列表按“直接子项”分页：嵌套路径折叠成目录节点，total 不再是
	// 文件记录数，否则界面上的“加载更多根条目”会按记录翻页。
	children, recordsTotal, ok := s.filesCache.getChildren(cacheSource, cacheVersion, generation, prefix)
	if !ok {
		children, recordsTotal = immediateChildren(prefix, files)
		s.filesCache.putChildren(cacheSource, cacheVersion, generation, prefix, children, recordsTotal)
	}
	writeJSON(w, r, http.StatusOK, filesBody{
		OK:           true,
		Files:        paginateFiles(children, offset, limit),
		Total:        len(children),
		RecordsTotal: recordsTotal,
	})
}

// taskExport 处理 GET /api/tasks/{id}/export：full 用 version（zip 文件名），
// incremental 用 version_id（0=最新）。成功时直接流式输出 zip 附件。
func (s *Server) taskExport(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}

	task, indexDir, ok := s.restoreSource(w, r, id)
	if !ok {
		return
	}

	if message := s.taskExportBlockedMessage(task.ID); message != "" {
		writeError(w, r, http.StatusConflict, message)
		return
	}
	// 导出与删除版本/任务、compact 等写作业共用任务锁：导出期间不能让卷或
	// 索引库被删除，否则下载会中途失败。
	lock, err := s.lockTaskForActivity(task.ID)
	if err != nil {
		writeError(w, r, http.StatusConflict, err.Error())
		return
	}
	if lock != nil {
		defer s.unlockTaskForActivity(lock)
	}

	switch task.Type {
	case config.TaskTypeFull:
		s.exportFull(w, r, task.TargetPath, task.ID)
	case config.TaskTypeIncremental:
		if s.restore == nil {
			s.restoreUnavailable(w, r)
			return
		}
		s.exportIncremental(w, r, indexDir, task.ID, task.TargetPath)
	default:
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("任务 %s 的类型 %q 不受支持", task.ID, task.Type))
	}
}

// taskExportBlockedMessage 返回导出被拒绝的原因；任务空闲时返回空串。
func (s *Server) taskExportBlockedMessage(taskID string) string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return ""
	}
	if s.runningOrQueued(taskID) {
		return "任务正在运行或排队中，无法导出"
	}
	if s.repair != nil && s.repair.ActiveTask(taskID) {
		return "任务有校验/修复作业在排队或运行中，无法导出"
	}
	if s.restore != nil && s.restore.ActiveTask(taskID) {
		return "任务有恢复/导出作业在排队或运行中，无法导出"
	}
	return ""
}

// exportFull 直接流式下载全量任务的目标 zip，不重新打包。
func (s *Server) exportFull(w http.ResponseWriter, r *http.Request, targetDir, taskID string) {
	version := strings.TrimSpace(r.URL.Query().Get("version"))
	if version == "" {
		writeError(w, r, http.StatusBadRequest, "version 参数不能为空")
		return
	}

	zipPath, err := fullVersionPath(targetDir, taskID, version)
	if err != nil {
		writeRestoreStatusError(w, r, err)
		return
	}

	file, err := os.Open(zipPath)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("打开备份文件失败: %v", err))
		return
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("读取备份文件失败: %v", err))
		return
	}
	if !info.Mode().IsRegular() {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("备份路径不是普通文件: %s", version))
		return
	}

	setExportHeaders(w.Header(), version)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, file)
}

// exportIncremental 把增量版本重新打包成单个 zip 流。先解析版本以确定
// 下载文件名，真正写响应体前失败仍返回 JSON 错误。
func (s *Server) exportIncremental(w http.ResponseWriter, r *http.Request, indexDir, taskID, targetDir string) {
	raw := strings.TrimSpace(r.URL.Query().Get("version_id"))
	if raw == "" {
		writeError(w, r, http.StatusBadRequest, "version_id 参数不能为空")
		return
	}
	versionID, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || versionID < 0 {
		writeError(w, r, http.StatusBadRequest, "version_id 参数必须是非负整数")
		return
	}

	dbPath := filepath.Join(indexDir, taskID+".db")
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeError(w, r, http.StatusNotFound, fmt.Sprintf("任务 %s 的索引库不存在", taskID))
			return
		}
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("检查索引库失败: %v", err))
		return
	}

	db, err := index.Open(dbPath)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("打开索引库失败: %v", err))
		return
	}
	fileSet, err := resolveFileSet(r, db, versionID)
	closeErr := db.Close()
	if err != nil {
		writeRestoreStatusError(w, r, err)
		return
	}
	if closeErr != nil {
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("关闭索引库失败: %v", closeErr))
		return
	}

	filename, err := exportZipName(taskID, fileSet.Timestamp)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("解析版本时间失败: %v", err))
		return
	}

	if r.Method == http.MethodHead {
		setExportHeaders(w.Header(), filename)
		w.WriteHeader(http.StatusOK)
		return
	}

	stream := newExportStream(w, filename)
	_, exportErr := incrrestore.ExportZip(r.Context(), incrrestore.ExportOptions{
		IndexDir:  indexDir,
		TaskID:    taskID,
		TargetDir: targetDir,
		VersionID: fileSet.ID,
	}, stream)
	if exportErr != nil {
		if stream.started || r.Context().Err() != nil {
			// 响应体已开始或客户端已断开，无法再改状态码；直接结束会让
			// 客户端看到不完整的下载。
			return
		}
		writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("导出备份版本失败: %v", exportErr))
		return
	}
	if !stream.started {
		stream.start()
	}
}

// writeRestoreStatusError 输出携带 HTTP 状态码的恢复错误；非 statusError
// 按 500 处理。
func writeRestoreStatusError(w http.ResponseWriter, r *http.Request, err error) {
	var statusErr *restoreStatusError
	if errors.As(err, &statusErr) {
		writeError(w, r, statusErr.status, statusErr.Error())
		return
	}
	writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("读取版本失败: %v", err))
}

// exportZipName 按版本时间生成本地时间文件名：{taskid}_{YYYYMMDD_HHMMSS}.zip。
func exportZipName(taskID, timestamp string) (string, error) {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(timestamp))
	if err != nil {
		return "", fmt.Errorf("版本时间 %q 不是 RFC3339: %w", timestamp, err)
	}
	return fmt.Sprintf("%s_%s.zip", taskID, t.Local().Format("20060102_150405")), nil
}

// setExportHeaders 设置 zip 下载头。
func setExportHeaders(h http.Header, filename string) {
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	h.Set("Cache-Control", "no-store")
}

// exportStream 延迟写响应头：ExportZip 在写第一个字节前失败时，调用方仍
// 可以返回 JSON 错误；一旦开始写 zip 就固定 200。
type exportStream struct {
	w       http.ResponseWriter
	headers http.Header
	started bool
}

func newExportStream(w http.ResponseWriter, filename string) *exportStream {
	headers := make(http.Header)
	setExportHeaders(headers, filename)
	return &exportStream{w: w, headers: headers}
}

func (s *exportStream) start() {
	h := s.w.Header()
	for key, values := range s.headers {
		h[key] = append([]string(nil), values...)
	}
	s.w.WriteHeader(http.StatusOK)
	s.started = true
}

func (s *exportStream) Write(p []byte) (int, error) {
	if !s.started {
		s.start()
	}
	return s.w.Write(p)
}

// restoreStatusError 携带需要返回给客户端的 HTTP 状态码。
type restoreStatusError struct {
	status int
	msg    string
}

func (e *restoreStatusError) Error() string { return e.msg }

func statusError(status int, format string, args ...any) error {
	return &restoreStatusError{status: status, msg: fmt.Sprintf(format, args...)}
}

// parseFileQuery 解析 offset/limit。limit 默认 200，最大 1000。
func parseFileQuery(offsetRaw, limitRaw string) (int, int, error) {
	offset := 0
	if value := strings.TrimSpace(offsetRaw); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return 0, 0, fmt.Errorf("offset 参数必须是非负整数")
		}
		offset = n
	}

	limit := defaultFilesLimit
	if value := strings.TrimSpace(limitRaw); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			return 0, 0, fmt.Errorf("limit 参数必须是正整数")
		}
		if n > maxFilesLimit {
			n = maxFilesLimit
		}
		limit = n
	}
	return offset, limit, nil
}

// paginateFiles 返回 [offset, offset+limit) 的切片；越界时返回空切片。
func paginateFiles(files []fileDTO, offset, limit int) []fileDTO {
	if offset >= len(files) {
		return []fileDTO{}
	}
	end := offset + limit
	if end > len(files) {
		end = len(files)
	}
	return append([]fileDTO{}, files[offset:end]...)
}

// normalizePathPrefix 统一为 "/" 分隔并去掉首尾分隔符。
func normalizePathPrefix(value string) string {
	value = strings.ReplaceAll(value, "\\", "/")
	value = strings.TrimPrefix(value, "/")
	value = strings.TrimSuffix(value, "/")
	return value
}

// immediateChildren 把匹配 prefix 的文件记录折叠成当前目录的直接子项，并
// 返回匹配 prefix 的完整记录数（recordsTotal）。由更深路径推断出来的目录
// 使用 type=dir；如果同一路径还有显式记录，则以显式记录为准。结果按路径
// 升序，便于稳定分页。
func immediateChildren(prefix string, files []fileDTO) ([]fileDTO, int) {
	prefix = strings.Trim(prefix, "/")
	base := prefix
	if base != "" {
		base += "/"
	}
	byPath := make(map[string]fileDTO)
	recordsTotal := 0
	for _, file := range files {
		if prefix != "" {
			if file.Path == prefix {
				recordsTotal++
				continue
			}
			if !strings.HasPrefix(file.Path, base) {
				continue
			}
		}
		recordsTotal++
		rel := file.Path
		if base != "" {
			rel = file.Path[len(base):]
		}
		if rel == "" {
			continue
		}
		if slash := strings.IndexByte(rel, '/'); slash >= 0 {
			child := base + rel[:slash]
			if _, ok := byPath[child]; !ok {
				byPath[child] = fileDTO{Path: child, Type: "dir"}
			}
			continue
		}
		byPath[file.Path] = file
	}
	children := make([]fileDTO, 0, len(byPath))
	for _, child := range byPath {
		children = append(children, child)
	}
	sort.Slice(children, func(i, j int) bool { return children[i].Path < children[j].Path })
	return children, recordsTotal
}

// zipCacheGeneration 返回全量 zip 的缓存指纹：路径 + 字节数 + mtime。
// 内容 hash 需要读取整个备份文件，成本过高；该指纹能覆盖正常的原子替换
// （文件名、大小或修改时间变化），但同一路径下同 size 且同 mtime 的原位
// 覆盖在 TTL 内不会被识别，这是已接受的缓存限制。
func zipCacheGeneration(path string, info os.FileInfo) string {
	return fmt.Sprintf("%s\x00%d\x00%d", path, info.Size(), info.ModTime().UnixNano())
}

// fullFiles 返回全量 zip 的全部条目，并返回用于缓存失效的签名。中央目录
// 解析结果按 zip 路径 + size + mtime 缓存，翻页时不再重复打开 zip。
func (s *Server) fullFiles(targetDir, taskID, version, cacheSource string) ([]fileDTO, string, error) {
	zipPath, info, err := fullVersionFile(targetDir, taskID, version)
	if err != nil {
		return nil, "", err
	}
	generation := zipCacheGeneration(zipPath, info)
	if files, ok := s.filesCache.getRecords(cacheSource, version, generation); ok {
		return files, generation, nil
	}

	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, "", statusError(http.StatusInternalServerError, "打开 zip 文件失败: %v", err)
	}
	defer func() { _ = reader.Close() }()

	files := make([]fileDTO, 0, len(reader.File))
	for _, file := range reader.File {
		name, ok := normalizeZipEntryName(file.Name)
		if !ok {
			continue
		}
		kind := "file"
		switch {
		case file.Mode()&os.ModeSymlink != 0:
			kind = "symlink"
		case strings.HasSuffix(file.Name, "/") || file.FileInfo().IsDir():
			kind = "dir"
		}
		files = append(files, fileDTO{
			Path:    name,
			Type:    kind,
			Size:    int64(file.UncompressedSize64),
			MtimeNS: zipEntryTime(file).UnixNano(),
			Mode:    uint32(file.Mode().Perm()),
		})
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	s.filesCache.putRecords(cacheSource, version, generation, files)
	return files, generation, nil
}

// fullVersionPath 校验版本名并返回 zip 路径；不合法返回 400，不存在返回 404。
func fullVersionPath(targetDir, taskID, version string) (string, error) {
	path, _, err := fullVersionFile(targetDir, taskID, version)
	return path, err
}

// fullVersionFile 与 fullVersionPath 相同，额外返回 stat 结果，供缓存签名使用。
func fullVersionFile(targetDir, taskID, version string) (string, os.FileInfo, error) {
	if !restorejob.ValidFullVersionName(version, taskID) {
		return "", nil, statusError(http.StatusBadRequest, "备份文件名无效：必须是任务 %s 的 {taskid}_*.zip 文件名", taskID)
	}
	path := filepath.Join(targetDir, version)
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, statusError(http.StatusNotFound, "全量备份文件不存在: %s", version)
		}
		return "", nil, statusError(http.StatusInternalServerError, "读取备份文件失败: %v", err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, statusError(http.StatusBadRequest, "备份路径不是普通文件: %s", version)
	}
	return path, info, nil
}

// normalizeZipEntryName 把条目名统一为 "/" 相对路径；目录去掉末尾 "/"。
func normalizeZipEntryName(name string) (string, bool) {
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.HasSuffix(name, "/") {
		name = strings.TrimSuffix(name, "/")
	}
	if name == "" {
		return "", false
	}
	return name, true
}

// zipEntryTime 与全量恢复保持一致：只有 DOS 时间的条目按本地墙钟解释。
func zipEntryTime(file *zip.File) time.Time {
	if file.ModifiedDate == 0 && file.ModifiedTime == 0 {
		return time.Now()
	}
	modified := file.Modified
	if modified.IsZero() {
		return time.Now()
	}
	if modified.Location() == time.UTC {
		return time.Date(modified.Year(), modified.Month(), modified.Day(),
			modified.Hour(), modified.Minute(), modified.Second(), 0, time.Local)
	}
	return modified
}

// resolveIncrementalVersionForFiles 把 version=0 解析为当前 fileset ID，
// 供文件树缓存作为 key；显式版本 ID 原样返回。这样备份提交新版本后，latest
// 的缓存 key 会自然改变，不必等待 TTL。
func (s *Server) resolveIncrementalVersionForFiles(r *http.Request, indexDir, taskID, version string) (string, error) {
	versionID, err := strconv.ParseInt(strings.TrimSpace(version), 10, 64)
	if err != nil || versionID < 0 {
		return "", statusError(http.StatusBadRequest, "version 参数必须是增量版本 ID")
	}
	if versionID > 0 {
		return strconv.FormatInt(versionID, 10), nil
	}

	dbPath := filepath.Join(indexDir, taskID+".db")
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", statusError(http.StatusNotFound, "任务 %s 的索引库不存在", taskID)
		}
		return "", statusError(http.StatusInternalServerError, "检查索引库失败: %v", err)
	}
	db, err := index.Open(dbPath)
	if err != nil {
		return "", statusError(http.StatusInternalServerError, "打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	fileSet, err := db.LatestFileSet(r.Context())
	if errors.Is(err, index.ErrNotFound) {
		return "", statusError(http.StatusNotFound, "任务没有可恢复的版本")
	}
	if err != nil {
		return "", statusError(http.StatusInternalServerError, "读取最新版本失败: %v", err)
	}
	return strconv.FormatInt(fileSet.ID, 10), nil
}

// incrementalFiles 从索引库读取版本的全部文件记录；versionID=0 表示最新
// 版本。记录切片按任务/恢复源 + version 缓存，翻页不再打开索引库或解析
// meta_json；缓存记录重新加载时会清掉同版本的目录折叠结果。
func (s *Server) incrementalFiles(r *http.Request, indexDir, taskID, version, cacheSource string) ([]fileDTO, error) {
	versionID, err := strconv.ParseInt(version, 10, 64)
	if err != nil || versionID < 0 {
		return nil, statusError(http.StatusBadRequest, "version 参数必须是增量版本 ID")
	}

	// generation 为空串：增量记录按请求的 version 缓存，删除版本/任务时主动
	// 失效，其他变化依赖 45s TTL。
	if files, ok := s.filesCache.getRecords(cacheSource, version, ""); ok {
		return files, nil
	}

	dbPath := filepath.Join(indexDir, taskID+".db")
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, statusError(http.StatusNotFound, "任务 %s 的索引库不存在", taskID)
		}
		return nil, statusError(http.StatusInternalServerError, "检查索引库失败: %v", err)
	}
	db, err := index.Open(dbPath)
	if err != nil {
		return nil, statusError(http.StatusInternalServerError, "打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	fileSet, err := resolveFileSet(r, db, versionID)
	if err != nil {
		return nil, err
	}
	lookups, err := db.ListFileLookupsByFileSet(r.Context(), fileSet.ID)
	if err != nil {
		return nil, statusError(http.StatusInternalServerError, "读取版本文件失败: %v", err)
	}

	files := make([]fileDTO, 0, len(lookups))
	for _, lookup := range lookups {
		file := fileDTO{
			Path:       lookup.Path,
			Type:       lookup.Type,
			Size:       lookup.Size,
			MtimeNS:    lookup.MtimeNS,
			LinkTarget: lookup.LinkTarget,
		}
		if lookup.MetaJSON != "" {
			var meta fsutil.Meta
			if err := json.Unmarshal([]byte(lookup.MetaJSON), &meta); err == nil {
				file.Mode = meta.Mode
				file.Attrs = meta.Attrs
				file.UID = meta.UID
				file.GID = meta.GID
			}
		}
		files = append(files, file)
	}
	s.filesCache.invalidateChildren(cacheSource, version)
	s.filesCache.putRecords(cacheSource, version, "", files)
	return files, nil
}

// resolveFileSet 解析版本 ID；0 表示最新版本。
func resolveFileSet(r *http.Request, db *index.DB, versionID int64) (*index.FileSet, error) {
	if versionID == 0 {
		fileSet, err := db.LatestFileSet(r.Context())
		if errors.Is(err, index.ErrNotFound) {
			return nil, statusError(http.StatusNotFound, "任务没有可恢复的版本")
		}
		if err != nil {
			return nil, statusError(http.StatusInternalServerError, "读取最新版本失败: %v", err)
		}
		return fileSet, nil
	}
	fileSet, err := db.GetFileSet(r.Context(), versionID)
	if errors.Is(err, index.ErrNotFound) {
		return nil, statusError(http.StatusNotFound, "版本 %d 不存在", versionID)
	}
	if err != nil {
		return nil, statusError(http.StatusInternalServerError, "读取版本 %d 失败: %v", versionID, err)
	}
	return fileSet, nil
}

// taskRestore 处理 POST /api/tasks/{id}/restore。
func (s *Server) taskRestore(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.restore == nil {
		s.restoreUnavailable(w, r)
		return
	}
	if s.store == nil {
		s.storeUnavailable(w, r)
		return
	}

	var req restorejob.SubmitRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	// URL 中的任务是唯一来源，忽略请求体中的同名字段；custom: 前缀改为
	// 使用已扫描的自定义恢复源。普通任务必须清空请求体里的 source_id，
	// 防止用其他恢复源的索引库伪造任务来源。
	token, custom := restorejob.CustomSourceToken(id)
	if !custom {
		if _, err := s.store.GetTask(r.Context(), id); err != nil {
			s.writeStoreError(w, r, err, fmt.Sprintf("任务 %q 不存在", id))
			return
		}
		req.SourceID = ""
		req.TaskID = id
	} else {
		req.SourceID = token
		req.TaskID = ""
	}

	job, message, err := s.restore.Submit(req)
	if err != nil {
		message = strings.TrimSpace(message)
		if message == "" {
			message = err.Error()
		}
		switch {
		case errors.Is(err, restorejob.ErrBackupRunning):
			writeError(w, r, http.StatusConflict, message)
		case errors.Is(err, config.ErrNotFound):
			writeError(w, r, http.StatusNotFound, message)
		case isInternalError(err):
			logWebError("提交恢复作业失败", err)
			writeError(w, r, http.StatusInternalServerError, "恢复任务提交失败")
		default:
			writeError(w, r, http.StatusBadRequest, message)
		}
		return
	}
	writeJSON(w, r, http.StatusAccepted, restoreSubmitBody{OK: true, JobID: job.ID})
}

// handleRestorePath 处理 /api/restore/{jobid} 与 /api/restore/{jobid}/cancel。
func (s *Server) handleRestorePath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/restore/")
	if rest == "" || strings.HasSuffix(rest, "/") {
		writeError(w, r, http.StatusNotFound, "接口不存在")
		return
	}
	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 1:
		s.restoreJob(w, r, parts[0])
	case 2:
		if parts[1] != "cancel" {
			writeError(w, r, http.StatusNotFound, "接口不存在")
			return
		}
		s.restoreCancel(w, r, parts[0])
	default:
		writeError(w, r, http.StatusNotFound, "接口不存在")
	}
}

// restoreJob 处理 GET /api/restore/{jobid}。
func (s *Server) restoreJob(w http.ResponseWriter, r *http.Request, jobID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	if s.restore == nil {
		s.restoreUnavailable(w, r)
		return
	}
	job, ok := s.restore.Get(jobID)
	if !ok {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("恢复作业 %q 不存在", jobID))
		return
	}
	writeJSON(w, r, http.StatusOK, restoreJobBody{OK: true, Job: job})
}

// restoreCancel 处理 POST /api/restore/{jobid}/cancel。
func (s *Server) restoreCancel(w http.ResponseWriter, r *http.Request, jobID string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, "POST")
		return
	}
	if s.restore == nil {
		s.restoreUnavailable(w, r)
		return
	}
	if !s.restore.Cancel(jobID) {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("恢复作业 %q 不存在", jobID))
		return
	}
	writeJSON(w, r, http.StatusOK, okBody{OK: true})
}

// formatVersionTime 把索引库中的 UTC RFC3339 时间转成界面显示格式。
func formatVersionTime(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	return formatDisplayTime(t)
}
