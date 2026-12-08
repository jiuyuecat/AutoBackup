package web

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 历史日志读取上限：优先最近的文件，避免超大日志目录拖慢 WebUI。
const (
	maxLogFiles     = 10
	maxLogBytes     = 2 << 20
	maxLogLines     = 5000
	maxLogLineBytes = 8 << 10
)

var (
	// 日志正文格式见 docs/DEVELOPMENT.md 第 13 节。
	logLinePattern = regexp.MustCompile(`^\[(\d{2}):(\d{2}):(\d{2})\] \[(TRACE|DEBUG|INFO|WARN|ERROR)\] (.*)$`)
	// 文件名形如 2026.12.8_0305.log，同分钟冲突后缀 _2、_3；月/日不补零，
	// 时/分两位补零。
	logFilePattern = regexp.MustCompile(`^(\d{4})\.(\d{1,2})\.(\d{1,2})_(\d{2})(\d{2})(?:_(\d+))?\.log$`)
)

// logFileSpec 是按文件名解析出的日志文件信息。
type logFileSpec struct {
	path   string
	date   string
	at     time.Time
	suffix int
}

// logTaskFilter 是任务筛选条件。task 可以是任务 ID 或名称：能在 Store 中
// 找到时同时匹配 ID 与名称，找不到时按原始文本匹配，便于查看已删除任务的
// 历史日志。
type logTaskFilter struct {
	raw  string
	id   string
	name string
}

func (f logTaskFilter) match(msg string) bool {
	if f.raw == "" && f.id == "" && f.name == "" {
		return true
	}
	haystack := strings.ToLower(msg)
	for _, value := range []string{f.id, f.name, f.raw} {
		if value != "" && strings.Contains(haystack, strings.ToLower(value)) {
			return true
		}
	}
	return false
}

// parsedLog 是解析后、等待排序的一条日志。
type parsedLog struct {
	entry logEntry
	at    time.Time
	seq   int
}

// handleLogs 返回 logs/ 下的历史日志，支持按任务、级别过滤与分页。
//
// 分页从最新条目开始：offset=0 返回最近 limit 条，offset=limit 返回再往前
// 一页；返回体始终按时间正序（旧→新）排列。读取范围最多最近 10 个文件、
// 总计 2MB、5000 行，total/has_more 只描述该扫描窗口内的匹配结果。
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}

	limit, err := parseLogLimit(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	offset, err := parseLogOffset(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	level, err := parseLogLevel(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	task := s.resolveLogTask(r.Context(), strings.TrimSpace(r.URL.Query().Get("task")))
	entries := s.readHistoricalLogs(level, task)

	total := len(entries)
	page := make([]logEntry, 0)
	hasMore := false
	if offset < total {
		end := total - offset
		start := end - limit
		if start < 0 {
			start = 0
		}
		page = append(page, entries[start:end]...)
		hasMore = start > 0
	}

	writeJSON(w, r, http.StatusOK, logsBody{OK: true, Logs: page, Total: total, HasMore: hasMore})
}

// logDataDir 返回历史日志所在的 {data-dir}；未显式配置时回退恢复管理器。
func (s *Server) logDataDir() string {
	if s.dataDir != "" {
		return s.dataDir
	}
	if s.restore != nil {
		return s.restore.DataDir()
	}
	return ""
}

// resolveLogTask 把 task 查询参数解析成 ID/名称组合；Store 不可用时退化为
// 文本匹配，不影响只配置 DataDir 的预览与测试。
func (s *Server) resolveLogTask(ctx context.Context, value string) logTaskFilter {
	filter := logTaskFilter{raw: value}
	if value == "" || s.store == nil {
		return filter
	}
	if task, err := s.store.GetTask(ctx, value); err == nil {
		filter.id = task.ID
		filter.name = task.Name
		return filter
	}
	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		return filter
	}
	for _, task := range tasks {
		if strings.EqualFold(task.ID, value) ||
			(task.Name != "" && strings.EqualFold(task.Name, value)) {
			filter.id = task.ID
			filter.name = task.Name
			return filter
		}
	}
	return filter
}

// readHistoricalLogs 读取最近日志文件并返回按时间正序排列的匹配条目。
// 目录不存在、没有日志或读取失败都返回空切片，由调用方输出空结果。
func (s *Server) readHistoricalLogs(level string, task logTaskFilter) []logEntry {
	dataDir := s.logDataDir()
	if dataDir == "" {
		return nil
	}
	files := listLogFiles(filepath.Join(dataDir, "logs"))
	if len(files) == 0 {
		return nil
	}

	var collected []parsedLog
	bytesLeft := maxLogBytes
	linesLeft := maxLogLines
	seq := 0
	for _, file := range files {
		if bytesLeft <= 0 || linesLeft <= 0 {
			break
		}
		entries, bytesRead, linesRead, err := readLogFile(file, bytesLeft, linesLeft, level, task, &seq)
		if err != nil {
			// 单个文件失败不应影响其它日志；Web 层没有 logger，使用标准库记录。
			log.Printf("web: 读取日志文件 %s 失败: %v", file.path, err)
			continue
		}
		bytesLeft -= bytesRead
		linesLeft -= linesRead
		collected = append(collected, entries...)
	}
	if len(collected) == 0 {
		return nil
	}

	sort.SliceStable(collected, func(i, j int) bool {
		if !collected[i].at.Equal(collected[j].at) {
			return collected[i].at.Before(collected[j].at)
		}
		// 同一秒内按文件顺序排列：读取时从新到旧，seq 越小越靠后。
		return collected[i].seq > collected[j].seq
	})
	out := make([]logEntry, 0, len(collected))
	for _, item := range collected {
		out = append(out, item.entry)
	}
	return out
}

// listLogFiles 只接受严格匹配 YYYY.M.D_HHMM[_N].log 的文件，按时间从新到旧
// 排序并截断到 maxLogFiles 个。
func listLogFiles(dir string) []logFileSpec {
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	specs := make([]logFileSpec, 0, len(dirEntries))
	for _, dirEntry := range dirEntries {
		if dirEntry.IsDir() {
			continue
		}
		name := dirEntry.Name()
		if !strings.HasSuffix(name, ".log") {
			continue
		}
		match := logFilePattern.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		year, _ := strconv.Atoi(match[1])
		month, _ := strconv.Atoi(match[2])
		day, _ := strconv.Atoi(match[3])
		hour, _ := strconv.Atoi(match[4])
		minute, _ := strconv.Atoi(match[5])
		if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 {
			continue
		}
		at := time.Date(year, time.Month(month), day, hour, minute, 0, 0, time.UTC)
		// time.Date 会把 2 月 30 日之类归一化到 3 月，这里拒绝对不上的文件名。
		if at.Year() != year || int(at.Month()) != month || at.Day() != day {
			continue
		}
		suffix := 1
		if match[6] != "" {
			value, err := strconv.Atoi(match[6])
			if err != nil || value < 1 {
				continue
			}
			suffix = value
		}
		specs = append(specs, logFileSpec{
			path:   filepath.Join(dir, name),
			date:   fmt.Sprintf("%04d-%02d-%02d", year, month, day),
			at:     at,
			suffix: suffix,
		})
	}
	sort.Slice(specs, func(i, j int) bool {
		if !specs[i].at.Equal(specs[j].at) {
			return specs[i].at.After(specs[j].at)
		}
		if specs[i].suffix != specs[j].suffix {
			return specs[i].suffix > specs[j].suffix
		}
		return specs[i].path > specs[j].path
	})
	if len(specs) > maxLogFiles {
		specs = specs[:maxLogFiles]
	}
	return specs
}

// readLogFile 从文件尾部读取（最多 maxBytes 字节），再从后往前解析，保证
// 达到行数上限时保留的是较新的日志。返回实际读取字节数与非空行数。
func readLogFile(
	file logFileSpec,
	maxBytes int,
	maxLines int,
	level string,
	task logTaskFilter,
	seq *int,
) ([]parsedLog, int, int, error) {
	handle, err := os.Open(file.path)
	if err != nil {
		return nil, 0, 0, err
	}
	defer func() { _ = handle.Close() }()

	info, err := handle.Stat()
	if err != nil {
		return nil, 0, 0, err
	}
	size := info.Size()
	if size <= 0 || maxBytes <= 0 {
		return nil, 0, 0, nil
	}
	start := int64(0)
	length := size
	if length > int64(maxBytes) {
		start = size - int64(maxBytes)
		length = int64(maxBytes)
	}
	data, err := io.ReadAll(io.NewSectionReader(handle, start, length))
	if err != nil {
		return nil, 0, 0, err
	}

	lines := strings.Split(string(data), "\n")
	first := 0
	if start > 0 {
		// 起始位置落在行中间时丢弃第一个残行；若恰好在新行开头则保留。
		first = 1
		var previous [1]byte
		if n, readErr := handle.ReadAt(previous[:], start-1); n == 1 && readErr == nil && previous[0] == '\n' {
			first = 0
		}
	}

	entries := make([]parsedLog, 0)
	linesRead := 0
	for index := len(lines) - 1; index >= first; index-- {
		line := strings.TrimSuffix(lines[index], "\r")
		if line == "" {
			continue
		}
		if linesRead >= maxLines {
			break
		}
		linesRead++
		if len(line) > maxLogLineBytes {
			continue
		}
		match := logLinePattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		hour, _ := strconv.Atoi(match[1])
		minute, _ := strconv.Atoi(match[2])
		second, _ := strconv.Atoi(match[3])
		if hour > 23 || minute > 59 || second > 59 {
			continue
		}
		entryLevel := strings.ToLower(match[4])
		if level != "" && entryLevel != level {
			continue
		}
		msg := sanitizeLogMessage(match[5])
		if !task.match(msg) {
			continue
		}
		entries = append(entries, parsedLog{
			entry: logEntry{
				Time:  match[1] + ":" + match[2] + ":" + match[3],
				Level: entryLevel,
				Msg:   msg,
				Date:  file.date,
			},
			at:  file.at.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute + time.Duration(second)*time.Second),
			seq: *seq,
		})
		*seq = *seq + 1
	}
	return entries, len(data), linesRead, nil
}

// sanitizeLogMessage 去掉控制字符并替换非法 UTF-8，避免把二进制内容送到
// 浏览器。制表符按空格处理，保留中文与普通空白。
func sanitizeLogMessage(msg string) string {
	msg = strings.ToValidUTF8(msg, "\uFFFD")
	if msg == "" {
		return ""
	}
	var builder strings.Builder
	builder.Grow(len(msg))
	for _, char := range msg {
		if char == '\t' || char < 0x20 || char == 0x7f {
			builder.WriteByte(' ')
			continue
		}
		builder.WriteRune(char)
	}
	return builder.String()
}

func parseLogLimit(r *http.Request) (int, error) {
	value := strings.TrimSpace(r.URL.Query().Get("limit"))
	if value == "" {
		return defaultLogsLimit, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit <= 0 {
		return 0, fmt.Errorf("limit 参数必须是 1-1000 的整数")
	}
	if limit > maxLogsLimit {
		limit = maxLogsLimit
	}
	return limit, nil
}

func parseLogOffset(r *http.Request) (int, error) {
	value := strings.TrimSpace(r.URL.Query().Get("offset"))
	if value == "" {
		return 0, nil
	}
	offset, err := strconv.Atoi(value)
	if err != nil || offset < 0 {
		return 0, fmt.Errorf("offset 参数必须是非负整数")
	}
	return offset, nil
}

func parseLogLevel(r *http.Request) (string, error) {
	value := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("level")))
	switch value {
	case "", "trace", "debug", "info", "warn", "error":
		return value, nil
	default:
		return "", fmt.Errorf("level 参数必须是 trace/debug/info/warn/error 之一")
	}
}
