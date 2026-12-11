package restorejob

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
)

// buildEntry 校验 SubmitRequest 并构造待入队作业。
func (m *Manager) buildEntry(req SubmitRequest) (*jobEntry, error) {
	if strings.TrimSpace(m.dataDir) == "" {
		return nil, errors.New("恢复管理器缺少数据目录")
	}
	if m.store == nil {
		return nil, errors.New("任务存储未配置")
	}

	taskID := strings.TrimSpace(req.TaskID)
	var task config.Task
	indexDir := filepath.Join(m.dataDir, "index")
	if strings.TrimSpace(req.SourceID) != "" {
		source, ok := m.GetCustomSource(req.SourceID)
		if !ok {
			return nil, errors.New("自定义恢复源不存在，请重新扫描目录")
		}
		task = source.Task()
		indexDir = source.IndexDir
	} else {
		if taskID == "" {
			return nil, errors.New("任务 ID 不能为空")
		}
		var err error
		task, err = m.store.GetTask(context.Background(), taskID)
		if err != nil {
			if errors.Is(err, config.ErrNotFound) {
				return nil, fmt.Errorf("任务 %q 不存在", taskID)
			}
			return nil, fmt.Errorf("读取任务 %q 失败: %w", taskID, err)
		}
	}
	if task.Type != config.TaskTypeFull && task.Type != config.TaskTypeIncremental {
		return nil, fmt.Errorf("任务 %s 的类型 %q 不受支持", task.ID, task.Type)
	}

	targetDir, err := normalizeTargetDir(req.TargetDir)
	if err != nil {
		return nil, err
	}
	if backupTarget := strings.TrimSpace(task.TargetPath); backupTarget != "" {
		overlap, err := restoreTargetOverlapsBackup(targetDir, backupTarget)
		if err != nil {
			return nil, err
		}
		if overlap {
			return nil, errors.New("恢复目标目录不能与备份目标目录相同或互相包含，避免覆盖备份卷")
		}
	}

	conflict, err := normalizeConflict(req.Conflict)
	if err != nil {
		return nil, err
	}

	entry := &jobEntry{
		task:     task,
		indexDir: indexDir,
		paths:    append([]string(nil), req.Paths...),
		done:     make(chan struct{}),
		job: Job{
			ID:        newJobID(),
			TaskID:    task.ID,
			TaskType:  task.Type,
			TargetDir: targetDir,
			Conflict:  conflict,
			ExportZip: req.ExportZip,
			Status:    StatusQueued,
			Phase:     string(StatusQueued),
			Warnings:  []string{},
			CreatedAt: formatTime(m.now()),
		},
	}

	switch task.Type {
	case config.TaskTypeFull:
		entry.job.Kind = "backup"
		version, err := resolveFullVersion(task, req.Version)
		if err != nil {
			return nil, err
		}
		entry.job.Version = version
	case config.TaskTypeIncremental:
		entry.job.Kind = "incremental"
		fileSet, err := m.resolveIncrementalVersion(task, indexDir, req.VersionID)
		if err != nil {
			return nil, err
		}
		entry.versionID = fileSet.ID
		entry.versionTimestamp = fileSet.Timestamp
		entry.job.Version = formatVersionTimestamp(fileSet.Timestamp)
	}
	return entry, nil
}

// normalizeTargetDir 要求绝对路径并返回清理后的路径。
func normalizeTargetDir(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("恢复目标目录不能为空")
	}
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("恢复目标目录必须是绝对路径: %s", value)
	}
	return filepath.Clean(value), nil
}

// normalizeConflict 校验并规范化冲突策略，空值按 overwrite 处理。
func normalizeConflict(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "overwrite":
		return "overwrite", nil
	case "skip":
		return "skip", nil
	case "rename":
		return "rename", nil
	default:
		return "", fmt.Errorf("冲突策略 %q 无效：只支持 overwrite、skip、rename", value)
	}
}

// samePath 判断两个绝对路径是否指向同一位置；两者都存在时用 os.SameFile
// 处理大小写不敏感文件系统与符号链接。
func samePath(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return false
	}
	return os.SameFile(infoA, infoB)
}

// restoreTargetOverlapsBackup 判断恢复目标目录是否与备份目标目录相同、位于
// 备份目录内或包含备份目录。比较前尽量解析符号链接与 junction，并按文件系统
// 大小写规则折叠路径，避免通过链接或大小写绕过。
func restoreTargetOverlapsBackup(targetDir, backupTarget string) (bool, error) {
	target, err := resolveComparePath(targetDir)
	if err != nil {
		return false, fmt.Errorf("解析恢复目标目录失败: %w", err)
	}
	backup, err := resolveComparePath(backupTarget)
	if err != nil {
		return false, fmt.Errorf("解析备份目标目录失败: %w", err)
	}
	if samePath(target, backup) {
		return true, nil
	}
	target = foldComparePath(target)
	backup = foldComparePath(backup)
	return pathContains(target, backup) || pathContains(backup, target), nil
}

// resolveComparePath 把路径解析为真实路径。存在的路径用 EvalSymlinks 解析
// 全部链接；不存在的路径解析最深的已存在祖先，再拼回不存在的剩余部分。
func resolveComparePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	current := abs
	var remainder []string
	for {
		if info, err := os.Lstat(current); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("路径 %s 是悬空符号链接，无法安全解析", current)
		}
		parent := filepath.Dir(current)
		if parent == current {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			return joinCompareRemainder(resolved, remainder), nil
		}
		remainder = append([]string{filepath.Base(current)}, remainder...)
		current = parent
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			return joinCompareRemainder(resolved, remainder), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
}

// joinCompareRemainder 把已解析的祖先与不存在的剩余部分重新拼接。
func joinCompareRemainder(base string, remainder []string) string {
	parts := append([]string{base}, remainder...)
	return filepath.Clean(filepath.Join(parts...))
}

// foldComparePath 在大小写不敏感的文件系统上把路径转为小写。
func foldComparePath(path string) string {
	path = filepath.Clean(path)
	if fsutil.CaseInsensitiveFS(path) {
		return strings.ToLower(path)
	}
	return path
}

// pathContains 判断 child 是否等于 parent 或位于 parent 之内。
func pathContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// FullVersion 是备份目标目录中的一个全量 zip。
type FullVersion struct {
	Name  string
	Size  int64
	MTime time.Time
}

// resolveFullVersion 解析全量恢复版本：空值取 mtime 最新；显式值必须是
// 该任务目录下真实存在的 {taskid}_*.zip 文件名，防止路径穿越。
func resolveFullVersion(task config.Task, requested string) (string, error) {
	versions, err := ListFullVersions(task.TargetPath, task.ID)
	if err != nil {
		return "", err
	}

	name := strings.TrimSpace(requested)
	if name != "" {
		if !ValidFullVersionName(name, task.ID) {
			return "", fmt.Errorf("备份文件名无效：必须是任务 %s 的 {taskid}_*.zip 文件名", task.ID)
		}
		for _, version := range versions {
			if version.Name == name {
				return name, nil
			}
		}
		return "", fmt.Errorf("全量备份文件不存在: %s", name)
	}

	if len(versions) == 0 {
		return "", fmt.Errorf("任务 %s 没有可恢复的全量备份文件", task.ID)
	}
	return versions[0].Name, nil
}

// ListFullVersions 扫描备份目标目录中的全量 zip，按 mtime、文件名倒序。
// 只包含普通文件，且文件名必须是 {taskid}_*.zip。
func ListFullVersions(targetDir, taskID string) ([]FullVersion, error) {
	if strings.TrimSpace(targetDir) == "" {
		return nil, errors.New("任务的备份目标目录不能为空")
	}
	info, err := os.Stat(targetDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("备份目标目录不存在: %s", targetDir)
		}
		return nil, fmt.Errorf("读取备份目标目录失败 %s: %w", targetDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("备份目标路径不是目录: %s", targetDir)
	}

	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return nil, fmt.Errorf("读取备份目标目录失败 %s: %w", targetDir, err)
	}
	versions := make([]FullVersion, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !matchFullVersionName(taskID, name) {
			continue
		}
		fileInfo, err := entry.Info()
		if err != nil || !fileInfo.Mode().IsRegular() {
			continue
		}
		versions = append(versions, FullVersion{
			Name:  name,
			Size:  fileInfo.Size(),
			MTime: fileInfo.ModTime(),
		})
	}
	sort.SliceStable(versions, func(i, j int) bool {
		if !versions[i].MTime.Equal(versions[j].MTime) {
			return versions[i].MTime.After(versions[j].MTime)
		}
		return versions[i].Name > versions[j].Name
	})
	return versions, nil
}

// ValidFullVersionName 校验全量版本名只是安全的文件名，且严格匹配
// {taskid}_{YYYYMMDD}_{HHMMSS}[_N].zip。
func ValidFullVersionName(name, taskID string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return false
	}
	if filepath.Base(name) != name {
		return false
	}
	return matchFullVersionName(taskID, name)
}

// matchFullVersionName 判断 name 是否是 taskID 的正式全量版本名：
// {taskID}_{YYYYMMDD}_{HHMMSS}[_N].zip。N 为至少一位数字，与
// full.backupZipPattern 的同秒冲突后缀保持一致；时间戳只校验格式，不校验
// 日历合法性。
func matchFullVersionName(taskID, name string) bool {
	if taskID == "" || !strings.HasSuffix(name, ".zip") {
		return false
	}
	prefix := taskID + "_"
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	body := name[len(prefix) : len(name)-len(".zip")]
	const stampLen = len("20060102_150405")
	if len(body) != stampLen && len(body) < stampLen+2 {
		return false
	}
	stamp := body[:stampLen]
	if stamp[8] != '_' ||
		!allASCIIDigits(stamp[:8]) ||
		!allASCIIDigits(stamp[9:]) {
		return false
	}
	tail := body[stampLen:]
	if tail == "" {
		return true
	}
	return tail[0] == '_' && len(tail) > 1 && allASCIIDigits(tail[1:])
}

func allASCIIDigits(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

// resolveIncrementalVersion 打开索引库并解析版本；0 表示最新版本。
func (m *Manager) resolveIncrementalVersion(task config.Task, indexDir string, versionID int64) (*index.FileSet, error) {
	if versionID < 0 {
		return nil, fmt.Errorf("增量版本 ID %d 无效：不能为负数", versionID)
	}
	if strings.TrimSpace(indexDir) == "" {
		indexDir = filepath.Join(m.dataDir, "index")
	}

	dbPath := filepath.Join(indexDir, task.ID+".db")
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("任务 %s 的索引库不存在，无法恢复", task.ID)
		}
		return nil, fmt.Errorf("检查索引库失败 %s: %w", dbPath, err)
	}

	db, err := index.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("打开索引库失败: %w", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			m.logWarn("关闭索引库失败: %v", err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), indexTimeout)
	defer cancel()

	if versionID == 0 {
		fileSet, err := db.LatestFileSet(ctx)
		if errors.Is(err, index.ErrNotFound) {
			return nil, fmt.Errorf("任务 %s 没有可恢复的版本", task.ID)
		}
		if err != nil {
			return nil, fmt.Errorf("读取最新版本失败: %w", err)
		}
		return fileSet, nil
	}

	fileSet, err := db.GetFileSet(ctx, versionID)
	if errors.Is(err, index.ErrNotFound) {
		return nil, fmt.Errorf("版本 %d 不存在", versionID)
	}
	if err != nil {
		return nil, fmt.Errorf("读取版本 %d 失败: %w", versionID, err)
	}
	return fileSet, nil
}

// formatVersionTimestamp 把索引库中的 UTC RFC3339 时间转成界面显示格式。
func formatVersionTimestamp(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	return formatTime(t)
}
