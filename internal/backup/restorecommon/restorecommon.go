// Package restorecommon 提供全量恢复与增量恢复共享的小块逻辑：冲突策略
// 取值、恢复临时文件命名、rename 候选名生成与上限、取消感知读取，以及
// 覆盖只读文件时的原子改名重试。
//
// 两种恢复都在这里统一行为与上限；各引擎自己的条目分类、进度上报和
// 用户提示仍保留在各自包内，错误文案由调用方决定。
package restorecommon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"autobackup/internal/fsutil"
	"autobackup/internal/taskpause"
)

// 冲突策略取值。空值按 overwrite 处理，由 NormalizeConflict 归一化。
const (
	ConflictOverwrite = "overwrite"
	ConflictSkip      = "skip"
	ConflictRename    = "rename"
)

const (
	// TempPattern 是恢复临时文件的命名模式。临时文件必须与目标同目录，
	// 才能用 fsutil.AtomicRename 原子替换；前缀保证可识别并清理。
	TempPattern = ".autobackup-restore-*.tmp"

	// MaxRenameAttempts 限制 rename 冲突策略的候选名尝试次数。全量与
	// 增量恢复统一使用该上限，避免异常目录下死循环。
	MaxRenameAttempts = 10000
)

// IsConflict 报告 policy 是否为合法冲突策略（不做空值归一化）。
func IsConflict(policy string) bool {
	switch policy {
	case ConflictOverwrite, ConflictSkip, ConflictRename:
		return true
	}
	return false
}

// NormalizeConflict 把空串归一化为 overwrite；其他值原样返回，合法性由
// 调用方通过 IsConflict 判断。
func NormalizeConflict(value string) string {
	if value == "" {
		return ConflictOverwrite
	}
	return value
}

// CreateTemp 在 dir 中创建恢复临时文件，使用统一的 TempPattern。
func CreateTemp(dir string) (*os.File, error) {
	return os.CreateTemp(dir, TempPattern)
}

// ResolveTarget 按冲突策略处理已存在的目标路径，返回最终目标与是否跳过。
//
// info 为 nil 表示目标尚不存在；调用方可据此做“覆盖同名目录”等类型判断。
// Lstat 的其他错误原样返回，由调用方保留各自错误文案。skip/rename 只在
// 目标已存在时生效，与两种恢复引擎原有语义一致。
func ResolveTarget(dest, policy string) (final string, skip bool, info fs.FileInfo, err error) {
	info, statErr := os.Lstat(dest)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return dest, false, nil, nil
		}
		return "", false, nil, statErr
	}

	switch policy {
	case ConflictSkip:
		return "", true, info, nil
	case ConflictRename:
		renamed, renameErr := UniqueName(filepath.Dir(dest), filepath.Base(dest))
		if renameErr != nil {
			return "", false, info, renameErr
		}
		return renamed, false, info, nil
	default:
		return dest, false, info, nil
	}
}

// RenameError 描述 rename 候选名生成的失败原因：候选检查出错，或尝试次数
// 耗尽。调用方用 errors.As 区分后各自保留原有错误文案。
type RenameError struct {
	// Dest 是冲突的原始目标路径。
	Dest string
	// Candidate 是检查失败的候选路径；仅检查出错时有值。
	Candidate string
	// Err 是底层 Lstat 错误；仅检查出错时有值。
	Err error
	// Exhausted 表示在 MaxRenameAttempts 次内没有找到可用候选名。
	Exhausted bool
}

// Error 返回一个引擎无关的描述；各恢复引擎仍应映射为自己的文案。
func (e *RenameError) Error() string {
	if e.Exhausted {
		return fmt.Sprintf("目标 %s 的重命名冲突超过 %d 次", e.Dest, MaxRenameAttempts)
	}
	return fmt.Sprintf("检查重命名目标 %s 失败: %v", e.Candidate, e.Err)
}

// Unwrap 暴露底层 Lstat 错误。
func (e *RenameError) Unwrap() error { return e.Err }

// UniqueName 为 dir 中已存在的 name 选择 name_1.ext、name_2.ext… 形式的
// 候选名。扩展名按最后一个点保留；没有扩展名（含点文件）时整体作为基名。
// 候选检查出错或尝试次数耗尽时返回 *RenameError。
func UniqueName(dir, name string) (string, error) {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	if base == "" {
		base, ext = name, ""
	}

	for i := 1; i <= MaxRenameAttempts; i++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s_%d%s", base, i, ext))
		_, err := os.Lstat(candidate)
		if errors.Is(err, fs.ErrNotExist) {
			return candidate, nil
		}
		if err != nil {
			return "", &RenameError{
				Dest:      filepath.Join(dir, name),
				Candidate: candidate,
				Err:       err,
			}
		}
	}
	return "", &RenameError{
		Dest:      filepath.Join(dir, name),
		Exhausted: true,
	}
}

// RenameInto 把临时文件原子改名为最终目标。overwrite 策略下，Windows 目标
// 只读时改名会失败，此时清除只读位后重试一次；符号链接不做 chmod（避免
// 修改链接指向的外部文件）。
func RenameInto(tmpPath, dest string, overwrite bool) error {
	err := fsutil.AtomicRename(tmpPath, dest)
	if err == nil {
		return nil
	}
	if !overwrite {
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

// ContextReader 在每次读取前检查取消，取消后 io.Copy 会立刻返回 ctx.Err()。
type ContextReader struct {
	ctx context.Context
	r   io.Reader
}

// NewContextReader 包装 r，使读取可被 ctx 取消。
func NewContextReader(ctx context.Context, r io.Reader) *ContextReader {
	return &ContextReader{ctx: ctx, r: r}
}

// Read 在读取前检查 ctx，并在暂停门闸处阻塞（取消优先）。
func (r *ContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if err := taskpause.Wait(r.ctx); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
