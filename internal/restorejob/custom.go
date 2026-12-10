package restorejob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"autobackup/internal/backup/incr/rebuild"
	"autobackup/internal/config"
)

// customSourcePrefix 是 Web 层用来区分“自定义恢复目录”与普通任务 ID 的前缀。
// 任务 ID 校验不允许冒号，因此不会与真实任务冲突。
const customSourcePrefix = "custom:"

// customCacheDir 是自定义恢复源重建索引的缓存目录（位于 data-dir 下）。
const customCacheDir = "restore-cache"

var (
	customDListRE = regexp.MustCompile(`^([A-Za-z0-9_.-]{1,64})_\d{8}_\d{6}(?:_\d+)?\.dlist\.zip$`)
	customFullRE  = regexp.MustCompile(`^([A-Za-z0-9_.-]{1,64})_\d{8}_\d{6}\.zip$`)
)

// CustomSource 是一个未注册为任务的自定义恢复目录。
//
// 全量目录没有索引库；增量目录会从 dlist/dindex/dblock 重建一个临时索引库，
// 存放在 {data-dir}/restore-cache/{id}/，供版本列表、文件列表与恢复引擎使用。
type CustomSource struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	Kind      string `json:"kind"` // full | incremental
	TaskID    string `json:"task_id"`
	IndexDir  string `json:"-"` // 增量目录的临时索引目录
	Signature string `json:"-"`
	CreatedAt time.Time
}

// Task 返回供恢复引擎使用的合成任务；只填恢复所需字段。
func (s CustomSource) Task() config.Task {
	taskType := config.TaskTypeFull
	if s.Kind == config.TaskTypeIncremental {
		taskType = config.TaskTypeIncremental
	}
	return config.Task{
		ID:         s.TaskID,
		Type:       taskType,
		TargetPath: s.Path,
		Blocksize:  1 << 20,
	}
}

// CustomSourceInfo 是扫描接口返回的公开信息。
type CustomSourceInfo struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	TaskID string `json:"task_id"`
}

// CustomSourceToken 从 custom:<token> 形式的 ID 中取出 token。
func CustomSourceToken(id string) (string, bool) {
	id = strings.TrimSpace(id)
	if !strings.HasPrefix(id, customSourcePrefix) {
		return "", false
	}
	token := strings.TrimSpace(strings.TrimPrefix(id, customSourcePrefix))
	return token, token != ""
}

// ScanCustomSource 扫描目录中的备份卷并准备恢复所需的索引。
//
// 目录必须只包含一个任务前缀，且不能同时出现全量与增量备份。增量目录会
// 用 rebuild 引擎重建临时索引；同一路径再次扫描时会根据 dlist 签名复用缓存。
func (m *Manager) ScanCustomSource(ctx context.Context, path string) (CustomSourceInfo, error) {
	var info CustomSourceInfo
	if ctx == nil {
		return info, errors.New("扫描恢复目录的上下文不能为空")
	}
	if err := ctx.Err(); err != nil {
		return info, err
	}
	if strings.TrimSpace(m.dataDir) == "" {
		return info, errors.New("恢复管理器缺少数据目录")
	}
	absPath, err := normalizeCustomPath(path)
	if err != nil {
		return info, err
	}

	m.customScanMu.Lock()
	defer m.customScanMu.Unlock()

	scan, err := inspectCustomDir(absPath)
	if err != nil {
		return info, err
	}
	token := customSourceToken(absPath)

	previous := m.customSourceByPath(absPath)
	if previous != nil && previous.Kind == scan.kind && previous.Signature == scan.signature &&
		(scan.kind == config.TaskTypeFull || customIndexExists(previous)) {
		return CustomSourceInfo{ID: previous.ID, Path: previous.Path, Kind: previous.Kind, TaskID: previous.TaskID}, nil
	}

	source := &CustomSource{
		ID:        token,
		Path:      absPath,
		Kind:      scan.kind,
		TaskID:    scan.taskID,
		Signature: scan.signature,
		CreatedAt: m.now(),
	}
	if scan.kind == config.TaskTypeIncremental {
		// 缓存目录按 token+签名版本化：重扫同一目录时新缓存写入新目录，
		// 旧目录只有在没有恢复作业使用时才删除。
		cacheDir := customCachePath(m.dataDir, token, scan.signature)
		if m.customIndexDirInUse(cacheDir) {
			return info, errors.New("恢复缓存正在被运行中的恢复作业使用，请稍后重试")
		}
		if err := os.RemoveAll(cacheDir); err != nil {
			return info, fmt.Errorf("清理旧的恢复缓存失败: %w", err)
		}
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return info, fmt.Errorf("创建恢复缓存目录失败: %w", err)
		}
		indexPath := filepath.Join(cacheDir, scan.taskID+".db")
		if _, err := rebuild.Run(ctx, rebuild.Options{
			TaskID:    scan.taskID,
			TargetDir: absPath,
			IndexPath: indexPath,
			Log:       m.log,
			Now:       m.now,
		}); err != nil {
			_ = os.RemoveAll(cacheDir)
			return info, fmt.Errorf("扫描增量备份目录失败: %w", err)
		}
		source.IndexDir = cacheDir
	}

	m.customMu.Lock()
	m.customSources[token] = source
	m.customByPath[absPath] = token
	m.customMu.Unlock()

	if previous != nil && previous.IndexDir != "" && previous.IndexDir != source.IndexDir &&
		!m.customIndexDirInUse(previous.IndexDir) {
		_ = os.RemoveAll(previous.IndexDir)
	}

	return CustomSourceInfo{ID: token, Path: source.Path, Kind: source.Kind, TaskID: source.TaskID}, nil
}

// GetCustomSource 按 token 读取已扫描的自定义恢复源。
func (m *Manager) GetCustomSource(token string) (CustomSource, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return CustomSource{}, false
	}
	m.customMu.Lock()
	defer m.customMu.Unlock()
	source := m.customSources[token]
	if source == nil {
		return CustomSource{}, false
	}
	return *source, true
}

// ForgetCustomSources 删除目录及其子目录对应的恢复源缓存；任务数据被整体
// 删除时调用，避免 restore-cache 里留下无用的索引库。仍被排队/运行中作业
// 使用的缓存会保留注册表条目，避免正在执行的恢复作业失去索引。
func (m *Manager) ForgetCustomSources(path string) {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" || path == "." {
		return
	}
	prefix := path + string(filepath.Separator)
	m.customMu.Lock()
	defer m.customMu.Unlock()
	for token, source := range m.customSources {
		if source.Path != path && !strings.HasPrefix(source.Path, prefix) {
			continue
		}
		if source.IndexDir != "" {
			if m.customIndexDirInUse(source.IndexDir) {
				continue
			}
			_ = os.RemoveAll(source.IndexDir)
		}
		delete(m.customSources, token)
		delete(m.customByPath, source.Path)
	}
}

// customSourceByPath 按绝对路径查找已缓存的恢复源。
func (m *Manager) customSourceByPath(path string) *CustomSource {
	m.customMu.Lock()
	defer m.customMu.Unlock()
	token := m.customByPath[path]
	if token == "" {
		return nil
	}
	return m.customSources[token]
}

// customCachePath 返回按 token+签名版本化的恢复缓存目录。
func customCachePath(dataDir, token, signature string) string {
	if len(signature) > 8 {
		signature = signature[:8]
	}
	return filepath.Join(dataDir, customCacheDir, token+"-"+signature)
}

// resetCustomSources 清空内存注册表；启动时同时清理重建缓存。与扫描串行，
// 避免启动清理与并发扫描互相删除目录。
func (m *Manager) resetCustomSources() {
	m.customScanMu.Lock()
	defer m.customScanMu.Unlock()
	m.customMu.Lock()
	m.customSources = make(map[string]*CustomSource)
	m.customByPath = make(map[string]string)
	m.customMu.Unlock()
	_ = os.RemoveAll(filepath.Join(m.dataDir, customCacheDir))
}

// normalizeCustomPath 校验并清理用户输入的目录。
func normalizeCustomPath(value string) (string, error) {
	value = strings.TrimSpace(strings.Trim(value, `"'`))
	if value == "" {
		return "", errors.New("恢复目录不能为空")
	}
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("恢复目录必须是绝对路径: %s", value)
	}
	abs, err := filepath.Abs(value)
	if err != nil {
		return "", fmt.Errorf("解析恢复目录失败: %w", err)
	}
	abs = filepath.Clean(abs)
	info, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("恢复目录不存在: %s", abs)
		}
		return "", fmt.Errorf("读取恢复目录失败: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("恢复路径不是目录: %s", abs)
	}
	return abs, nil
}

// customSourceToken 由绝对路径生成稳定的 16 位十六进制 token。
func customSourceToken(absPath string) string {
	sum := sha256.Sum256([]byte(absPath))
	return hex.EncodeToString(sum[:8])
}

// customIndexExists 判断缓存索引库是否仍然存在。
func customIndexExists(source *CustomSource) bool {
	if source == nil || strings.TrimSpace(source.IndexDir) == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(source.IndexDir, source.TaskID+".db"))
	return err == nil
}

// customDirScan 是目录扫描的中间结果。
type customDirScan struct {
	kind      string
	taskID    string
	signature string
}

// inspectCustomDir 判断目录属于全量还是增量备份，并计算卷签名。
func inspectCustomDir(path string) (customDirScan, error) {
	var scan customDirScan
	entries, err := os.ReadDir(path)
	if err != nil {
		return scan, fmt.Errorf("读取恢复目录失败: %w", err)
	}

	dlistPrefixes := make(map[string]struct{})
	fullPrefixes := make(map[string]struct{})
	signature := sha256.New()
	relevant := make([]string, 0)
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		var prefix string
		var kind string
		if match := customDListRE.FindStringSubmatch(name); match != nil {
			prefix, kind = match[1], config.TaskTypeIncremental
			dlistPrefixes[prefix] = struct{}{}
		} else if match := customFullRE.FindStringSubmatch(name); match != nil {
			prefix, kind = match[1], config.TaskTypeFull
			fullPrefixes[prefix] = struct{}{}
		} else {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return scan, fmt.Errorf("读取备份文件信息失败 %s: %w", name, err)
		}
		relevant = append(relevant, fmt.Sprintf("%s|%s|%d|%d", kind, name, info.Size(), info.ModTime().UnixNano()))
	}

	switch {
	case len(dlistPrefixes) > 0 && len(fullPrefixes) > 0:
		return scan, errors.New("目录同时包含全量与增量备份，请选择只包含一种备份的目录")
	case len(dlistPrefixes) == 0 && len(fullPrefixes) == 0:
		return scan, errors.New("目录中没有可恢复的备份（未找到 dlist 或全量 zip）")
	case len(dlistPrefixes) > 1:
		return scan, fmt.Errorf("目录中存在多个备份任务（%s），请选择只包含一个任务的目录", joinPrefixes(dlistPrefixes))
	case len(fullPrefixes) > 1:
		return scan, fmt.Errorf("目录中存在多个备份任务（%s），请选择只包含一个任务的目录", joinPrefixes(fullPrefixes))
	case len(dlistPrefixes) == 1:
		scan.kind = config.TaskTypeIncremental
		for prefix := range dlistPrefixes {
			scan.taskID = prefix
		}
	default:
		scan.kind = config.TaskTypeFull
		for prefix := range fullPrefixes {
			scan.taskID = prefix
		}
	}

	sort.Strings(relevant)
	for _, item := range relevant {
		_, _ = signature.Write([]byte(item))
	}
	scan.signature = hex.EncodeToString(signature.Sum(nil))
	return scan, nil
}

// joinPrefixes 把前缀集合排序后拼接为中文可读列表。
func joinPrefixes(prefixes map[string]struct{}) string {
	names := make([]string, 0, len(prefixes))
	for name := range prefixes {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, "、")
}
