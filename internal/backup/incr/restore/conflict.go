package restore

import (
	"errors"
	"fmt"
	"path/filepath"

	"autobackup/internal/backup/restorecommon"
)

// isConflictPolicy 判断冲突策略是否合法。
func isConflictPolicy(policy string) bool {
	return restorecommon.IsConflict(policy)
}

// renamedDest 为已存在的目标选择 name_1.ext、name_2.ext… 形式的候选名。
// 候选生成与上限由 restorecommon 统一；这里保留增量恢复原有的错误文案。
func renamedDest(dest string) (string, error) {
	path, err := restorecommon.UniqueName(filepath.Dir(dest), filepath.Base(dest))
	if err == nil {
		return path, nil
	}
	var renameErr *restorecommon.RenameError
	if errors.As(err, &renameErr) {
		if renameErr.Exhausted {
			return "", fmt.Errorf("目标 %s 的重命名冲突超过 %d 次",
				dest, restorecommon.MaxRenameAttempts)
		}
		return "", fmt.Errorf("检查重命名目标 %s 失败: %w", renameErr.Candidate, renameErr.Err)
	}
	return "", err
}

// resolveFileConflict 按冲突策略处理普通文件的已存在目标。
// 返回最终目标路径与是否跳过。
func (r *restoreRun) resolveFileConflict(dest string) (string, bool, error) {
	resolved, skip, _, err := restorecommon.ResolveTarget(dest, r.conflict)
	if err != nil {
		var renameErr *restorecommon.RenameError
		if errors.As(err, &renameErr) {
			return "", false, renamedDestError(dest, renameErr)
		}
		return "", false, fmt.Errorf("检查目标 %s 失败: %w", dest, err)
	}
	return resolved, skip, nil
}

// renamedDestError 把共享包的 rename 失败映射为增量恢复原有文案。
func renamedDestError(dest string, err *restorecommon.RenameError) error {
	if err.Exhausted {
		return fmt.Errorf("目标 %s 的重命名冲突超过 %d 次", dest, restorecommon.MaxRenameAttempts)
	}
	return fmt.Errorf("检查重命名目标 %s 失败: %w", err.Candidate, err.Err)
}

// renameInto 把临时文件原子改名为最终目标。overwrite 策略下，Windows 目标
// 只读时改名会失败，此时清除只读位后重试一次。
func (r *restoreRun) renameInto(tmpPath, dest string) error {
	return restorecommon.RenameInto(tmpPath, dest, r.conflict == restorecommon.ConflictOverwrite)
}
