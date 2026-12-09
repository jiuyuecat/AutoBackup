package full

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"unicode/utf8"

	"autobackup/internal/config"
)

// filterSet 是编译后的过滤器正则集合。
//
// include/exclude 语义与 reference/autobackup/core/engine.py 一致：正则使用
// “查找”而非整串匹配（Python re.search / Go MatchString），区分大小写；匹配
// 对象是相对源目录、以 "/" 分隔的文件路径；只作用于文件，不过滤目录。
// exclude_dir 单独作用于目录：匹配对象是相对源目录、以 "/" 分隔且无结尾
// "/" 的目录路径，命中后整棵子树不扫描、不写入 zip。
type filterSet struct {
	include     []*regexp.Regexp
	exclude     []*regexp.Regexp
	excludeDirs []*regexp.Regexp
}

func compileFilters(filters []config.Filter) (*filterSet, error) {
	set := &filterSet{}
	for _, filter := range filters {
		re, err := regexp.Compile(filter.Pattern)
		if err != nil {
			return nil, fmt.Errorf("过滤器正则无效 %q: %w", filter.Pattern, err)
		}
		switch filter.Kind {
		case config.FilterKindInclude:
			set.include = append(set.include, re)
		case config.FilterKindExclude:
			set.exclude = append(set.exclude, re)
		case config.FilterKindExcludeDir:
			set.excludeDirs = append(set.excludeDirs, re)
		default:
			return nil, fmt.Errorf("过滤器类型无效 %q：必须是 include、exclude 或 exclude_dir", filter.Kind)
		}
	}
	return set, nil
}

// match 判断相对路径的文件是否应被备份。
func (f *filterSet) match(relPath string) bool {
	if len(f.include) > 0 {
		matched := false
		for _, re := range f.include {
			if re.MatchString(relPath) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, re := range f.exclude {
		if re.MatchString(relPath) {
			return false
		}
	}
	return true
}

// excludeDir 报告相对目录路径是否命中 exclude_dir。调用方只在处理目录
// 条目时使用；源目录根（relDir == ""）由调用方保证不检查。
func (f *filterSet) excludeDir(relDir string) bool {
	for _, re := range f.excludeDirs {
		if re.MatchString(relDir) {
			return true
		}
	}
	return false
}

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
// 目录循环与同一真实目录的重复遍历。fsutil 当前没有 inode/文件 ID API，
// 这里用 filepath.EvalSymlinks 得到真实路径字符串集合作 visited 集合：
// 对循环链接 EvalSymlinks 会返回 ELOOP 或已访问的真实路径，直接跳过。
// 不用 inode 的另一个原因：Windows 与 Linux 的 inode 抽象不同，而业务层
// 不允许按平台分支，真实路径集合在两端行为一致。
func (e *Engine) walk(ctx context.Context, source string, maxDepth int, filters *filterSet, rs *runState, hooks walkHooks) error {
	rootReal, err := filepath.EvalSymlinks(source)
	if err != nil {
		return fmt.Errorf("解析源目录真实路径失败 %s: %w", source, err)
	}
	seen := map[string]struct{}{filepath.Clean(rootReal): {}}
	return e.walkDir(ctx, source, "", 1, maxDepth, filters, seen, rs, hooks)
}

func (e *Engine) walkDir(ctx context.Context, absDir, relDir string, depth, maxDepth int, filters *filterSet, seen map[string]struct{}, rs *runState, hooks walkHooks) error {
	if err := ctx.Err(); err != nil {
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
			real, err := filepath.EvalSymlinks(abs)
			if err != nil {
				rs.addWarning(fmt.Sprintf("跳过目录 %s: %v", rel, err))
				continue
			}
			key := filepath.Clean(real)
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
