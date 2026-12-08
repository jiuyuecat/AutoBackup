package restore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"autobackup/internal/fsutil"
)

// renameAttempts 限制 rename 冲突策略的候选名尝试次数。
const renameAttempts = 1000

// isConflictPolicy 判断冲突策略是否合法。
func isConflictPolicy(policy string) bool {
	switch policy {
	case ConflictOverwrite, ConflictSkip, ConflictRename:
		return true
	}
	return false
}

// renamedDest 为已存在的目标选择 name_1.ext、name_2.ext… 形式的候选名。
// 点文件（如 .bashrc）整体作为基名，得到 .bashrc_1。
func renamedDest(dest string) (string, error) {
	dir := filepath.Dir(dest)
	name := filepath.Base(dest)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	if base == "" {
		base, ext = name, ""
	}

	for i := 1; i <= renameAttempts; i++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s_%d%s", base, i, ext))
		_, err := os.Lstat(candidate)
		if errors.Is(err, fs.ErrNotExist) {
			return candidate, nil
		}
		if err != nil {
			return "", fmt.Errorf("检查重命名目标 %s 失败: %w", candidate, err)
		}
	}
	return "", fmt.Errorf("目标 %s 的重命名冲突超过 %d 次", dest, renameAttempts)
}

// resolveFileConflict 按冲突策略处理普通文件的已存在目标。
// 返回最终目标路径与是否跳过。
func (r *restoreRun) resolveFileConflict(dest string) (string, bool, error) {
	if _, err := os.Lstat(dest); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return dest, false, nil
		}
		return "", false, fmt.Errorf("检查目标 %s 失败: %w", dest, err)
	}

	switch r.conflict {
	case ConflictSkip:
		return "", true, nil
	case ConflictRename:
		renamed, err := renamedDest(dest)
		if err != nil {
			return "", false, err
		}
		return renamed, false, nil
	default:
		return dest, false, nil
	}
}

// renameInto 把临时文件原子改名为最终目标。overwrite 策略下，Windows 目标
// 只读时改名会失败，此时清除只读位后重试一次；符号链接不做 chmod（避免修改
// 链接指向的外部文件）。
func (r *restoreRun) renameInto(tmpPath, dest string) error {
	err := fsutil.AtomicRename(tmpPath, dest)
	if err == nil {
		return nil
	}
	if r.conflict != ConflictOverwrite {
		return err
	}

	fi, statErr := os.Lstat(dest)
	if statErr != nil || !fi.Mode().IsRegular() {
		return err
	}
	if chmodErr := os.Chmod(dest, 0o644); chmodErr != nil {
		return err
	}
	if retryErr := fsutil.AtomicRename(tmpPath, dest); retryErr == nil {
		return nil
	}
	return err
}
