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

// validateTaskDataRemoval 校验能否安全删除任务的整个备份目录，返回删除时
// 应当使用的真实路径。
//
// 目标目录可能被配置成磁盘根、与数据目录/源目录重叠，或被多个任务共用；
// 这些情况一律拒绝，避免误删程序数据或唯一的源数据。校验前尽量解析符号链接
// 与 junction：存在的路径用 EvalSymlinks，不存在的路径解析最深的已存在祖先
// 后拼接剩余部分；解析后的真实路径会重新执行全部重叠检查，删除也必须使用该
// 真实路径，防止通过链接绕过校验。目标目录不存在时视为已删除，允许继续。
func validateTaskDataRemoval(task config.Task, dataDir string, tasks []config.Task) (string, error) {
	target := strings.TrimSpace(task.TargetPath)
	if target == "" {
		return "", errors.New("任务未配置目标目录，无法删除备份数据")
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("解析目标目录失败: %w", err)
	}
	realTarget, err := resolveRealPath(absTarget)
	if err != nil {
		return "", fmt.Errorf("解析目标目录真实路径失败: %w", err)
	}
	foldTarget := foldPath(realTarget)
	if filepath.Dir(foldTarget) == foldTarget {
		return "", errors.New("目标目录是文件系统根目录，拒绝删除")
	}

	if dir := strings.TrimSpace(dataDir); dir != "" {
		if absData, err := filepath.Abs(dir); err == nil {
			foldData := comparePath(absData)
			if foldTarget == foldData || isAncestor(foldTarget, foldData) {
				return "", errors.New("目标目录包含程序数据目录，拒绝删除")
			}
			if isAncestor(foldData, foldTarget) {
				return "", errors.New("目标目录位于程序数据目录内，拒绝删除")
			}
		}
	}

	if source := strings.TrimSpace(task.SourcePath); source != "" {
		// 与任务保存、备份预检共用同一套源/目标重叠判断（含符号链接解析），
		// 避免删除校验与其他入口的规则漂移。
		if err := fsutil.CheckSourceTargetOverlap(source, task.TargetPath); err != nil {
			switch {
			case errors.Is(err, fsutil.ErrTargetInsideSource), errors.Is(err, fsutil.ErrSameSourceTarget):
				return "", errors.New("目标目录包含源目录，删除会丢失原始数据，已拒绝")
			case errors.Is(err, fsutil.ErrSourceInsideTarget):
				return "", errors.New("目标目录位于源目录内，无法安全区分备份数据与源数据，已拒绝")
			default:
				return "", fmt.Errorf("校验源目录与目标目录失败: %w", err)
			}
		}
	}

	for _, other := range tasks {
		if other.ID == task.ID {
			continue
		}
		if path := strings.TrimSpace(other.TargetPath); path != "" {
			if absOther, err := filepath.Abs(path); err == nil {
				if pathsOverlap(foldTarget, comparePath(absOther)) {
					return "", fmt.Errorf("目标目录与任务 %s 的备份目标目录 %s 重叠，拒绝整体删除", other.ID, path)
				}
			}
		}
		if path := strings.TrimSpace(other.SourcePath); path != "" {
			if absOther, err := filepath.Abs(path); err == nil {
				if pathsOverlap(foldTarget, comparePath(absOther)) {
					return "", fmt.Errorf("目标目录与任务 %s 的源目录 %s 重叠，删除会丢失原始数据，已拒绝", other.ID, path)
				}
			}
		}
	}

	info, err := os.Lstat(realTarget)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return realTarget, nil
		}
		return "", fmt.Errorf("检查目标目录失败: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("目标路径仍包含无法解析的符号链接，拒绝删除")
	}
	if !info.IsDir() {
		return "", errors.New("目标路径不是目录，拒绝删除")
	}
	return realTarget, nil
}

// resolveRealPath 把绝对路径解析为真实路径。存在的路径用 EvalSymlinks 解析
// 全部符号链接与 junction；不存在的路径先解析最深的已存在祖先，再拼回不存在
// 的剩余部分。悬空符号链接、链接环或权限错误返回错误，调用方不得继续删除。
func resolveRealPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	current := abs
	var remainder []string
	for {
		if info, err := os.Lstat(current); err == nil && info.Mode()&os.ModeSymlink != 0 {
			// 路径不存在但本身是悬空符号链接，无法确定真实位置。
			return "", fmt.Errorf("路径 %s 是悬空符号链接，无法安全解析", current)
		}
		parent := filepath.Dir(current)
		if parent == current {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			return joinRemainder(resolved, remainder), nil
		}
		remainder = append([]string{filepath.Base(current)}, remainder...)
		current = parent
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			return joinRemainder(resolved, remainder), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
}

// joinRemainder 把已解析的祖先与尚未存在的相对部分重新拼接为清理后的路径。
func joinRemainder(base string, remainder []string) string {
	parts := append([]string{base}, remainder...)
	return filepath.Clean(filepath.Join(parts...))
}

// comparePath 返回用于重叠判断的路径：尽可能解析符号链接，失败时退回绝对
// 路径，最后按文件系统大小写规则折叠。
func comparePath(path string) string {
	if resolved, err := resolveRealPath(path); err == nil {
		return foldPath(resolved)
	}
	if abs, err := filepath.Abs(path); err == nil {
		return foldPath(abs)
	}
	return foldPath(filepath.Clean(path))
}

// pathsOverlap 判断两个已折叠的路径是否相等或存在祖先/后代关系。
func pathsOverlap(a, b string) bool {
	return a == b || isAncestor(a, b) || isAncestor(b, a)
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

// isTaskIndexFile 判断 index 目录中的文件名是否属于 taskID。
//
// 只接受索引库本身、SQLite 的 -wal/-shm/-journal 附属文件和本任务的时间戳
// 备份；不能用简单前缀匹配，否则删除任务 foo 会误删任务 foo.db2 的
// foo.db2.db，或误删 foo.dbx 等相邻名字。
func isTaskIndexFile(name, taskID string) bool {
	base := taskID + ".db"
	switch name {
	case base, base + "-wal", base + "-shm", base + "-journal":
		return true
	}
	if strings.HasPrefix(name, base+".bak-") {
		return true
	}
	hiddenPrefix := "." + taskID + ".rebuild-"
	if !strings.HasPrefix(name, hiddenPrefix) || !strings.HasSuffix(name, ".db") {
		return false
	}
	// 重建临时库名是 .{taskid}.rebuild-{jobid}.db；jobid 由十六进制或
	// "job-<时间戳>" 组成，不含点。要求剩余部分只有一个扩展名，避免把
	// 名字形如 .foo.rebuild-.rebuild-x.db 的其他任务文件算进来。
	core := strings.TrimSuffix(name[len(hiddenPrefix):], ".db")
	return core != "" && !strings.Contains(core, ".")
}

// removeTaskData 删除任务的整个备份目录与索引库；失败项只记 warning。
// target 必须是 validateTaskDataRemoval 返回的真实路径。
func removeTaskData(target, taskID, dataDir string) []string {
	var warnings []string
	if target != "" {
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
	for _, entry := range entries {
		name := entry.Name()
		if !isTaskIndexFile(name, taskID) {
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
