// Package scan 实现增量备份的目录扫描、过滤、深度限制、平台元数据读取
// 与变化检测。
//
// 语义见 docs/DEVELOPMENT.md 第 9.1、9.2 节：增量任务对每个条目 lstat，
// 不跟随符号链接（与全量任务不同）；目录和符号链接的 Size 置 0；平台元数据
// 由 fsutil.Stat 统一收集。
package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"unicode/utf8"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
)

// Options 是 Scan 的输入。
//
// Depth 与全量任务一致：源目录算第 1 层，0 表示不限深度，N>=1 时只在当前层
// depth < N 时进入子目录（Depth=1 只返回源目录的直接子项）。
// Log、Bus 可为 nil；TaskID 为空时不上报进度。
type Options struct {
	SourcePath string
	Depth      int
	Filters    []config.Filter
	Log        *logfile.Logger
	Bus        *state.Bus
	TaskID     string
}

// Scan 递归扫描源目录，返回全部条目（文件、目录、符号链接）与 warning。
//
// 返回的条目按 Path 升序排列；Path 使用 '/' 分隔且不含前导分隔符。
// 根目录读取失败返回 error；子项 lstat/ReadDir 失败、特殊文件、非 UTF-8
// 文件名记录 warning 后跳过，不中断扫描。取消时返回 context.Canceled。
func Scan(ctx context.Context, opts Options) ([]core.Entry, []string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if opts.SourcePath == "" {
		return nil, nil, errors.New("源路径不能为空")
	}
	if opts.Depth < 0 {
		return nil, nil, fmt.Errorf("目录深度无效 %d：不能为负数", opts.Depth)
	}
	filters, err := compileFilters(opts.Filters)
	if err != nil {
		return nil, nil, err
	}

	if opts.Log != nil {
		opts.Log.Info("[扫描] 正在统计文件: %s", opts.SourcePath)
	}

	prog := newProgress(opts.Bus, opts.TaskID)
	prog.start()
	defer prog.clear()

	s := &scanner{
		ctx:      ctx,
		filters:  filters,
		depth:    opts.Depth,
		log:      opts.Log,
		prog:     prog,
		warnings: []string{},
		entries:  []core.Entry{},
	}
	source := filepath.Clean(opts.SourcePath)
	if err := s.walkDir(source, "", 1); err != nil {
		return nil, s.warnings, err
	}

	sort.Slice(s.entries, func(i, j int) bool { return s.entries[i].Path < s.entries[j].Path })

	if opts.Log != nil {
		opts.Log.Info("[扫描] 完成，共 %d 个条目", len(s.entries))
	}
	return s.entries, s.warnings, nil
}

// scanner 是一次扫描的可变状态。单 goroutine 使用，无需加锁。
type scanner struct {
	ctx     context.Context
	filters *filterSet
	depth   int
	log     *logfile.Logger
	prog    *progress

	warnings []string
	entries  []core.Entry
}

// walkDir 遍历 absDir，relDir 是它相对源目录的 '/' 路径（根目录为空）。
// level 是当前目录的层级：源目录为 1。
func (s *scanner) walkDir(absDir, relDir string, level int) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}

	items, err := os.ReadDir(absDir)
	if err != nil {
		if relDir == "" {
			return fmt.Errorf("读取源目录失败 %s: %w", absDir, err)
		}
		s.warn("跳过目录 %s: %v", relDir, err)
		return nil
	}

	for _, item := range items {
		if err := s.ctx.Err(); err != nil {
			return err
		}

		name := item.Name()
		rel := name
		if relDir != "" {
			rel = relDir + "/" + name
		}
		abs := filepath.Join(absDir, name)

		// Linux 上可能存在非 UTF-8 文件名；v1 跳过并告警，不做静默替换。
		if !utf8.ValidString(name) {
			s.warn("跳过文件 %s: 文件名不是合法的 UTF-8", rel)
			continue
		}

		meta, err := fsutil.Stat(abs)
		if err != nil {
			s.warn("跳过文件 %s: %v", rel, err)
			continue
		}

		switch meta.Type {
		case "dir":
			// exclude_dir 命中时整棵子树不扫描，也不记录目录条目。
			// rel 永远非空，源目录根不会走到这个分支。
			if s.filters.excludeDir(rel) {
				continue
			}
			if err := s.add(rel, meta); err != nil {
				return err
			}
			if s.depth != 0 && level >= s.depth {
				continue
			}
			if err := s.walkDir(abs, rel, level+1); err != nil {
				return err
			}
		case "symlink":
			// 不跟随链接；即使目标缺失也照常记录。
			if err := s.add(rel, meta); err != nil {
				return err
			}
		case "file":
			special, err := fsutil.IsSpecial(abs)
			if err != nil {
				s.warn("跳过文件 %s: %v", rel, err)
				continue
			}
			if special {
				s.warn("跳过特殊文件 %s: socket/FIFO/设备文件不受支持", rel)
				continue
			}
			// include/exclude 只作用于文件，目录始终记录（用于恢复空目录）；
			// 目录的排除由上面的 exclude_dir 负责。
			if !s.filters.match(rel) {
				continue
			}
			if err := s.add(rel, meta); err != nil {
				return err
			}
		default:
			s.warn("跳过文件 %s: 未知的文件类型 %q", rel, meta.Type)
		}
	}
	return nil
}

// add 规范化元数据并追加条目，同时更新扫描进度。
func (s *scanner) add(rel string, meta fsutil.Meta) error {
	// dlist 约定：目录和符号链接不记录大小。
	if meta.Type == "dir" || meta.Type == "symlink" {
		meta.Size = 0
	}
	jsonText, hash, err := core.MetaJSON(meta)
	if err != nil {
		return fmt.Errorf("编码元数据失败 %s: %w", rel, err)
	}
	s.entries = append(s.entries, core.Entry{
		Path:     rel,
		Meta:     meta,
		MetaJSON: jsonText,
		MetaHash: hash,
	})
	s.prog.update(rel, int64(len(s.entries)))
	return nil
}

// warn 记录一条 warning：加入返回值，并在 Log 非 nil 时写 WARN 日志。
func (s *scanner) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.warnings = append(s.warnings, msg)
	if s.log != nil {
		s.log.Warn("%s", msg)
	}
}
