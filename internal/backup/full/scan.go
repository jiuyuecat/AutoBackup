package full

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"unicode/utf8"

	"autobackup/internal/fsutil"
	"autobackup/internal/taskpause"
)

type scanStats struct {
	files int64
	bytes int64
}

// walkHooks 是两遍遍历的差异点：扫描统计时只关心文件，压缩时额外需要
// [遍历] 目录日志。
type walkHooks struct {
	onDir  func(absDir string) error
	onFile func(absPath, relPath string, info fs.FileInfo) error
}

// scan 统计满足深度与过滤规则的文件数与总字节数。文件打不开/读不到时记
// warning 并跳过，不中断任务。
func (e *Engine) scan(ctx context.Context, source string, maxDepth int, filters *filterSet, rs *runState) (scanStats, error) {
	var stats scanStats
	err := e.walk(ctx, source, maxDepth, filters, rs, walkHooks{
		onFile: func(_, _ string, info fs.FileInfo) error {
			stats.files++
			stats.bytes += info.Size()
			return nil
		},
	})
	return stats, err
}

// walk 从源目录递归遍历。目录深度语义与参考实现一致：源目录本身算第 1 层，
// maxDepth==0 表示不限深度；否则仅在 depth < maxDepth 时进入子目录，即
// maxDepth=1 只备份根目录文件，maxDepth=2 再包含一层子目录。
//
// 符号链接按参考实现跟随目标（os.Stat / ReadDir 会解析链接），因此必须防护
// 目录循环与同一真实目录的重复遍历。visited 集合优先使用 fsutil.FileID
// （Linux Dev+Ino，Windows 卷序列号+文件索引）；FileID 不可用时回退到
// filepath.EvalSymlinks 的真实路径字符串，保持原有兼容行为。两者都跟随
// 符号链接，语义与 os.Stat 一致。
func (e *Engine) walk(ctx context.Context, source string, maxDepth int, filters *filterSet, rs *runState, hooks walkHooks) error {
	rootKey, err := directoryVisitKey(source)
	if err != nil {
		return fmt.Errorf("解析源目录身份失败 %s: %w", source, err)
	}
	seen := map[string]struct{}{rootKey: {}}
	return e.walkDir(ctx, source, "", 1, maxDepth, filters, seen, rs, hooks)
}

// directoryVisitKey 返回目录的 visited 键。优先使用文件 ID；Windows 上
// 某些特殊文件系统/权限场景 GetFileInformationByHandle 可能失败，此时回退
// 到 EvalSymlinks 的真实路径，避免把可备份目录误跳过。
func directoryVisitKey(path string) (string, error) {
	id, fileIDErr := fsutil.FileID(path)
	if fileIDErr == nil {
		// 某些网络/虚拟文件系统可能返回全零 ID；把它当作不可用，避免所有
		// 目录共用同一个 visited 键而互相跳过。
		if id.Volume != 0 || id.Index != 0 {
			return fmt.Sprintf("id:%d:%d", id.Volume, id.Index), nil
		}
		fileIDErr = fmt.Errorf("文件 ID 为空")
	}
	real, evalErr := filepath.EvalSymlinks(path)
	if evalErr != nil {
		return "", fmt.Errorf("%v；回退解析真实路径失败: %w", fileIDErr, evalErr)
	}
	return "path:" + filepath.Clean(real), nil
}

func (e *Engine) walkDir(ctx context.Context, absDir, relDir string, depth, maxDepth int, filters *filterSet, seen map[string]struct{}, rs *runState, hooks walkHooks) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := taskpause.Wait(ctx); err != nil {
		return err
	}
	// 参考实现先输出 [遍历] 日志再执行慢操作 ReadDir。
	if hooks.onDir != nil {
		if err := hooks.onDir(absDir); err != nil {
			return err
		}
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		if relDir == "" {
			return fmt.Errorf("读取源目录失败 %s: %w", absDir, err)
		}
		rs.addWarning(fmt.Sprintf("跳过目录 %s: %v", relDir, err))
		return nil
	}

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return err
		}

		name := entry.Name()
		rel := name
		if relDir != "" {
			rel = relDir + "/" + name
		}
		abs := filepath.Join(absDir, name)

		// Linux 上可能存在非 UTF-8 文件名；v1 跳过并告警，不做静默替换。
		if !utf8.ValidString(name) {
			rs.addWarning(fmt.Sprintf("跳过文件 %s: 文件名不是合法的 UTF-8", rel))
			continue
		}

		// os.Stat 跟随符号链接，与参考实现的 Path.is_dir/is_file/stat 一致。
		info, err := os.Stat(abs)
		if err != nil {
			rs.addWarning(fmt.Sprintf("跳过文件 %s: %v", rel, err))
			continue
		}

		if info.IsDir() {
			// exclude_dir 只匹配目录；命中后整棵子树不递归、不写 zip。
			// 这里的 rel 永远非空，源目录根不会走到这个分支。
			if filters.excludeDir(rel) {
				continue
			}
			if maxDepth != 0 && depth >= maxDepth {
				continue
			}
			key, err := directoryVisitKey(abs)
			if err != nil {
				rs.addWarning(fmt.Sprintf("跳过目录 %s: %v", rel, err))
				continue
			}
			if _, ok := seen[key]; ok {
				rs.addWarning(fmt.Sprintf("跳过目录 %s: 检测到符号链接循环或重复目录", rel))
				continue
			}
			seen[key] = struct{}{}
			if err := e.walkDir(ctx, abs, rel, depth+1, maxDepth, filters, seen, rs, hooks); err != nil {
				return err
			}
			continue
		}

		if !info.Mode().IsRegular() {
			rs.addWarning(fmt.Sprintf("跳过文件 %s: 不是普通文件", rel))
			continue
		}
		if !filters.match(rel) {
			continue
		}
		if hooks.onFile != nil {
			if err := hooks.onFile(abs, rel, info); err != nil {
				return err
			}
		}
	}
	return nil
}
