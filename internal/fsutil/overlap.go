package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// 源/目标重叠的三种语义。调用方可用 errors.Is 区分并映射到自己的字段错误，
// 不需要重复实现路径比较。
var (
	ErrSameSourceTarget   = errors.New("源目录与目标目录不能相同")
	ErrTargetInsideSource = errors.New("目标目录不能位于源目录内部")
	ErrSourceInsideTarget = errors.New("源目录不能位于目标目录内部")
)

// CheckSourceTargetOverlap 检查源目录与目标目录是否相同、互相包含。
//
// 先按文本路径比较（目标目录允许尚不存在，必须在创建前拦截嵌套写入），
// 再按解析符号链接后的真实路径比较。解析不存在的路径时只解析已存在的最深
// 祖先，避免把“尚不存在的目标”误判为不重叠。无重叠时返回 nil。
func CheckSourceTargetOverlap(source, target string) error {
	sourceAbs, err := filepath.Abs(source)
	if err != nil {
		return fmt.Errorf("解析源目录失败: %w", err)
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("解析目标目录失败: %w", err)
	}
	sourceAbs = filepath.Clean(sourceAbs)
	targetAbs = filepath.Clean(targetAbs)

	if err := checkPathPair(sourceAbs, targetAbs); err != nil {
		return err
	}
	sourceReal := resolveOverlapPath(sourceAbs)
	targetReal := resolveOverlapPath(targetAbs)
	if sourceReal == sourceAbs && targetReal == targetAbs {
		return nil
	}
	return checkPathPair(sourceReal, targetReal)
}

// checkPathPair 判断两个已清理的路径是否相同或互为祖先。filepath.Rel 在
// Windows 下按平台规则忽略大小写；不同卷返回 false。
func checkPathPair(source, target string) error {
	rel, err := filepath.Rel(source, target)
	if err == nil && withinRel(rel) {
		if rel == "." {
			return fmt.Errorf("%w: %s", ErrSameSourceTarget, source)
		}
		return fmt.Errorf("%w: 源 %s，目标 %s", ErrTargetInsideSource, source, target)
	}
	rel, err = filepath.Rel(target, source)
	if err == nil && withinRel(rel) {
		if rel == "." {
			return fmt.Errorf("%w: %s", ErrSameSourceTarget, target)
		}
		return fmt.Errorf("%w: 源 %s，目标 %s", ErrSourceInsideTarget, source, target)
	}
	return nil
}

func withinRel(rel string) bool {
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// resolveOverlapPath 解析路径中的符号链接；路径不存在时解析最深的已存在
// 祖先再拼回剩余部分。无法解析（悬空链接、权限错误等）时退回绝对路径，
// 至少保留文本路径层面的重叠判断。
func resolveOverlapPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return path
	}

	current := path
	var remainder []string
	for {
		if info, err := os.Lstat(current); err == nil && info.Mode()&os.ModeSymlink != 0 {
			// 悬空链接无法确定真实位置，保留原路径由调用方继续判断。
			return path
		}
		parent := filepath.Dir(current)
		if parent == current {
			if resolved, err := filepath.EvalSymlinks(current); err == nil {
				return joinOverlapRemainder(resolved, remainder)
			}
			return path
		}
		remainder = append([]string{filepath.Base(current)}, remainder...)
		current = parent
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			return joinOverlapRemainder(resolved, remainder)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return path
		}
	}
}

func joinOverlapRemainder(base string, remainder []string) string {
	parts := append([]string{base}, remainder...)
	return filepath.Clean(filepath.Join(parts...))
}
