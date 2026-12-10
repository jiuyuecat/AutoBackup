package web

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"autobackup/internal/config"
)

// deleteTaskBody 是删除任务接口的响应。附带本次清理的产物数量，方便界面
// 在需要时提示用户；warnings 记录删除失败但不影响任务删除的条目。
type deleteTaskBody struct {
	OK            bool     `json:"ok"`
	IndexRemoved  int      `json:"index_removed"`
	BackupRemoved int      `json:"backup_removed"`
	Warnings      []string `json:"warnings,omitempty"`
}

// artifactResult 汇总一次任务产物清理的结果。
type artifactResult struct {
	indexRemoved  int
	backupRemoved int
	warnings      []string
}

// queryBool 解析查询参数中的布尔开关；只有明确的真值才返回 true。
func queryBool(r *http.Request, name string) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// removeTaskArtifacts 删除任务的索引库与/或目标目录中的备份产物。
//
// 只删除文件名严格匹配本任务命名的普通文件：索引库为 index/{id}.db 及其
// 附属文件，备份文件为全量 zip 与 dblock/dindex/dlist 卷。目标目录可能被
// 多个任务共用，因此绝不递归、不删除目录、不触碰其他任务的卷。
func removeTaskArtifacts(task config.Task, dataDir string, removeIndex, removeBackup bool) artifactResult {
	var result artifactResult
	if removeIndex {
		removeIndexFiles(task, dataDir, &result)
	}
	if removeBackup {
		removeBackupFiles(task, &result)
	}
	return result
}

// removeIndexFiles 删除 index/{id}.db 及 -wal/-shm/-journal、.bak-* 备份与
// 重建残留。
func removeIndexFiles(task config.Task, dataDir string, result *artifactResult) {
	if strings.TrimSpace(dataDir) == "" {
		result.warnings = append(result.warnings, "未配置数据目录，跳过删除索引库")
		return
	}
	indexDir := filepath.Join(dataDir, "index")
	entries, err := os.ReadDir(indexDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			result.warnings = append(result.warnings, fmt.Sprintf("读取索引目录失败: %v", err))
		}
		return
	}
	base := task.ID + ".db"
	hiddenPrefix := "." + task.ID + ".rebuild-"
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, base) && !strings.HasPrefix(name, hiddenPrefix) {
			continue
		}
		if !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(indexDir, name)
		if err := os.Remove(path); err != nil {
			result.warnings = append(result.warnings, fmt.Sprintf("删除索引库文件 %s 失败: %v", name, err))
			continue
		}
		result.indexRemoved++
	}
}

// removeBackupFiles 删除目标目录中属于本任务的备份文件与临时残留。
func removeBackupFiles(task config.Task, result *artifactResult) {
	target := strings.TrimSpace(task.TargetPath)
	if target == "" {
		result.warnings = append(result.warnings, "任务未配置目标目录，跳过删除备份文件")
		return
	}
	info, err := os.Stat(target)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			result.warnings = append(result.warnings, fmt.Sprintf("读取目标目录失败: %v", err))
		}
		return
	}
	if !info.IsDir() {
		result.warnings = append(result.warnings, "目标路径不是目录，跳过删除备份文件")
		return
	}

	id := regexp.QuoteMeta(task.ID)
	fullRE := regexp.MustCompile(`^` + id + `_\d{8}_\d{6}\.zip$`)
	volumeRE := regexp.MustCompile(`^` + id + `_[^\\/]+\.(dblock|dindex|dlist)\.zip$`)
	pendingName := task.ID + ".pending.json"

	entries, err := os.ReadDir(target)
	if err != nil {
		result.warnings = append(result.warnings, fmt.Sprintf("读取目标目录失败: %v", err))
		return
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !fullRE.MatchString(name) && !volumeRE.MatchString(name) {
			continue
		}
		if err := os.Remove(filepath.Join(target, name)); err != nil {
			result.warnings = append(result.warnings, fmt.Sprintf("删除备份文件 %s 失败: %v", name, err))
			continue
		}
		result.backupRemoved++
	}

	// .tmp 下可能残留本任务的临时卷与 pending 清单，一并清理；目录保留。
	tmpDir := filepath.Join(target, ".tmp")
	tmpEntries, err := os.ReadDir(tmpDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			result.warnings = append(result.warnings, fmt.Sprintf("读取临时目录失败: %v", err))
		}
		return
	}
	prefix := task.ID + "_"
	for _, entry := range tmpEntries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) && name != pendingName {
			continue
		}
		if err := os.Remove(filepath.Join(tmpDir, name)); err != nil {
			result.warnings = append(result.warnings, fmt.Sprintf("删除临时文件 %s 失败: %v", name, err))
		}
	}
}
