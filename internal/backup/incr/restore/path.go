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

// normalizeRelPath 按清单约定校验版本内的相对路径。
//
// 先用 fsutil.NormalizeArchiveName 按平台规范化：Windows 上反斜杠视为
// 分隔符，Linux 上反斜杠是合法文件名字符（与全量恢复一致）。随后校验
// NUL、绝对路径、盘符、空段、'.'/'..' 与每段 fsutil.IsValidName（Windows
// 保留名/非法字符/结尾点空格，Linux 非 UTF-8/超长）。返回规范化后的
// '/'-分隔相对路径。
func normalizeRelPath(path string) (string, error) {
	if path == "" {
		return "", errors.New("路径不能为空")
	}
	if strings.ContainsRune(path, 0) {
		return "", errors.New("路径包含 NUL 字符")
	}
	path = fsutil.NormalizeArchiveName(path)
	if strings.HasPrefix(path, "/") {
		return "", errors.New("路径不能是绝对路径")
	}
	if fsutil.HasDriveLetter(path) {
		return "", errors.New("路径不能包含盘符")
	}

	segments := strings.Split(path, "/")
	for _, segment := range segments {
		if segment == "" {
			return "", errors.New("路径包含空段")
		}
		if err := fsutil.IsValidName(segment); err != nil {
			return "", err
		}
	}
	return strings.Join(segments, "/"), nil
}

// parentRel 返回相对路径的父目录（'/'-分隔）；顶层条目的父目录为空串。
func parentRel(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return ""
}

// destPath 把相对路径转换成本机绝对路径，并用 filepath.Rel + IsLocal 二次
// 确认目标仍在恢复根目录内。
func (r *restoreRun) destPath(rel string) (string, error) {
	dest := filepath.Join(r.root, filepath.FromSlash(rel))
	check, err := filepath.Rel(r.root, dest)
	if err != nil {
		return "", fmt.Errorf("计算目标路径失败 %s: %w", rel, err)
	}
	if !filepath.IsLocal(check) {
		return "", fmt.Errorf("目标路径 %q 超出恢复目录", rel)
	}
	return dest, nil
}

// relOf 把恢复根目录下的绝对路径转换回 '/'-分隔相对路径。
func (r *restoreRun) relOf(dest string) (string, error) {
	rel, err := filepath.Rel(r.root, dest)
	if err != nil {
		return "", fmt.Errorf("计算相对路径失败 %s: %w", dest, err)
	}
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("路径 %s 不在恢复目录内", dest)
	}
	return filepath.ToSlash(rel), nil
}

// applyDirRemap 应用 rename 策略下目录改名产生的映射。父目录一定先于子项
// 处理，因此直接按原路径前缀替换即可；嵌套改名取最长匹配。
func (r *restoreRun) applyDirRemap(rel string) string {
	best := ""
	for old := range r.dirRemap {
		if old == "" {
			continue
		}
		if rel == old || strings.HasPrefix(rel, old+"/") {
			if len(old) > len(best) {
				best = old
			}
		}
	}
	if best == "" {
		return rel
	}
	return r.dirRemap[best] + strings.TrimPrefix(rel, best)
}

// caseConflict 在大小写不敏感的目标上检测同一批恢复条目内的路径冲突。
// 先处理的条目保留，后来者报告冲突；Windows 的 EqualFold 与 ToLower 在
// 文件名常用字符上等价。
//
// 冲突检测必须覆盖每一级祖先目录：Linux 备份可以同时包含 Dir/a 与 dir/b，
// 目标为 Windows 时两者会落进同一个目录；只比较完整路径会把 dir/b 静默
// 写进 Dir。任一前缀折叠后与已登记前缀不同即视为冲突。
func (r *restoreRun) caseConflict(rel string) (string, bool) {
	if !r.caseInsensitive {
		return "", false
	}

	segments := strings.Split(rel, "/")
	prefixes := make([]string, len(segments))
	prefix := ""
	for i, segment := range segments {
		if i == 0 {
			prefix = segment
		} else {
			prefix += "/" + segment
		}
		prefixes[i] = prefix
	}

	for i, item := range prefixes {
		original, ok := r.seenFold[strings.ToLower(item)]
		if !ok {
			continue
		}
		// 祖先目录同名（大小写完全一致）是正常路径；完整路径重复仍按冲突处理。
		if original != item || i == len(prefixes)-1 {
			return original, true
		}
	}
	for _, item := range prefixes {
		folded := strings.ToLower(item)
		if _, ok := r.seenFold[folded]; !ok {
			r.seenFold[folded] = item
		}
	}
	return "", false
}

// ensureDirs 逐段创建 dirRel 下的目录，并拒绝经过符号链接或非目录组件
// 写出目标目录。已确认的目录会缓存，避免每次恢复文件都重复 Lstat。
func (r *restoreRun) ensureDirs(dirRel string) error {
	if dirRel == "" {
		return nil
	}

	current := ""
	for _, segment := range strings.Split(dirRel, "/") {
		if current == "" {
			current = segment
		} else {
			current += "/" + segment
		}
		if r.checked[current] {
			continue
		}

		abs := filepath.Join(r.root, filepath.FromSlash(current))
		fi, err := os.Lstat(abs)
		switch {
		case err == nil:
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("目标路径组件 %q 是符号链接，已拒绝写出", current)
			}
			if !fi.IsDir() {
				return fmt.Errorf("目标路径组件 %q 不是目录", current)
			}
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(abs, 0o755); err != nil {
				return fmt.Errorf("创建目录 %s 失败: %w", abs, err)
			}
		default:
			return fmt.Errorf("检查目录 %s 失败: %w", abs, err)
		}
		r.checked[current] = true
	}
	return nil
}
