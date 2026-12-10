package web

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"autobackup/internal/config"
	"autobackup/internal/fsutil"
)

// deleteTaskBody 是删除任务接口的响应。delete_data 勾选时备份文件夹与索引库
// 会被整体删除；未勾选时两者都保留，便于以后重新接入或直接从备份目录恢复。
type deleteTaskBody struct {
	OK          bool     `json:"ok"`
	DataRemoved bool     `json:"data_removed"`
	Warnings    []string `json:"warnings,omitempty"`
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

// validateTaskDataRemoval 校验能否安全删除任务的整个备份目录。
//
// 目标目录可能被配置成磁盘根、与数据目录/源目录重叠，或被多个任务共用；
// 这些情况一律拒绝，避免误删程序数据或唯一的源数据。目标目录不存在时视为
// 已删除，允许继续。
func validateTaskDataRemoval(task config.Task, dataDir string, tasks []config.Task) error {
	target := strings.TrimSpace(task.TargetPath)
	if target == "" {
		return errors.New("任务未配置目标目录，无法删除备份数据")
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("解析目标目录失败: %w", err)
	}
	absTarget = foldPath(absTarget)
	if filepath.Dir(absTarget) == absTarget {
		return errors.New("目标目录是文件系统根目录，拒绝删除")
	}

	if strings.TrimSpace(dataDir) != "" {
		absData, err := filepath.Abs(dataDir)
		if err == nil {
			absData = foldPath(absData)
			if absTarget == absData || isAncestor(absTarget, absData) {
				return errors.New("目标目录包含程序数据目录，拒绝删除")
			}
			if isAncestor(absData, absTarget) {
				return errors.New("目标目录位于程序数据目录内，拒绝删除")
			}
		}
	}

	source := strings.TrimSpace(task.SourcePath)
	if source != "" {
		absSource, err := filepath.Abs(source)
		if err == nil {
			absSource = foldPath(absSource)
			if absTarget == absSource || isAncestor(absTarget, absSource) {
				return errors.New("目标目录包含源目录，删除会丢失原始数据，已拒绝")
			}
		}
	}

	for _, other := range tasks {
		if other.ID == task.ID {
			continue
		}
		otherTarget, err := filepath.Abs(strings.TrimSpace(other.TargetPath))
		if err != nil {
			continue
		}
		if foldPath(otherTarget) == absTarget {
			return fmt.Errorf("目标目录被任务 %s 共用，无法整体删除", other.ID)
		}
	}

	info, err := os.Lstat(absTarget)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("检查目标目录失败: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("目标路径是符号链接，拒绝删除")
	}
	if !info.IsDir() {
		return errors.New("目标路径不是目录，拒绝删除")
	}
	return nil
}

// foldPath 在大小写不敏感的文件系统上把路径转为小写，用于重叠判断；
// 不存在的目标目录按所在文件系统的既有规则判断。
func foldPath(path string) string {
	path = filepath.Clean(path)
	if fsutil.CaseInsensitiveFS(path) {
		return strings.ToLower(path)
	}
	return path
}

// isAncestor 判断 parent 是否是 child 的祖先目录（两者都已 Clean）。
func isAncestor(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// removeTaskData 删除任务的整个备份目录与索引库；失败项只记 warning。
func removeTaskData(task config.Task, dataDir string) []string {
	var warnings []string
	if target := strings.TrimSpace(task.TargetPath); target != "" {
		if err := os.RemoveAll(target); err != nil {
			warnings = append(warnings, fmt.Sprintf("删除备份目录 %s 失败: %v", target, err))
		}
	}
	if strings.TrimSpace(dataDir) == "" {
		warnings = append(warnings, "未配置数据目录，跳过删除索引库")
		return warnings
	}
	indexDir := filepath.Join(dataDir, "index")
	entries, err := os.ReadDir(indexDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			warnings = append(warnings, fmt.Sprintf("读取索引目录失败: %v", err))
		}
		return warnings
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
		if err := os.Remove(filepath.Join(indexDir, name)); err != nil {
			warnings = append(warnings, fmt.Sprintf("删除索引库文件 %s 失败: %v", name, err))
		}
	}
	return warnings
}
