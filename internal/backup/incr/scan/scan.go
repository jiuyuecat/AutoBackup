// Package scan 实现增量备份的目录扫描、过滤、深度限制、平台元数据读取
// 与变化检测。
//
// 语义见 docs/DEVELOPMENT.md 第 9.1、9.2 节：增量任务对每个条目 lstat，
// 不跟随符号链接（与全量任务不同）；目录和符号链接的 Size 置 0；平台元数据
// 由 fsutil.Stat 统一收集。
//
// 扫描分两阶段：阶段一（单 goroutine）只用 os.ReadDir + DirEntry.IsDir 枚举
// 目录树，产出待处理目录队列；阶段二由有界 worker 池对每个目录里的条目做
// stat/过滤/元数据编码/特殊文件检查。结果与 warning 都带一个确定的 DFS 序号，
// 汇总时按该序号排序，保证与串行实现逐字节一致。
package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"unicode/utf8"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
)

// scanCPUCount 是可供测试注入的 CPU 核数来源。生产环境取 runtime.NumCPU；
// 测试置为 0 可覆盖“读不到核数”的默认分支。
var scanCPUCount = runtime.NumCPU()

const (
	// scanDefaultWorkers 是读不到 CPU 核数时的默认 worker 数。
	scanDefaultWorkers = 4
	// scanMaxWorkers 是硬上限，避免大量目录时开启过多 goroutine 耗尽 fd。
	scanMaxWorkers = 32
)

// effectiveWorkerCount 返回实际 worker 数：按 CPU 核数，读不到用默认值，
// 再按目录数裁剪，最后夹到 [1, scanMaxWorkers]。
func effectiveWorkerCount(dirCount int) int {
	n := scanCPUCount
	if n <= 0 {
		n = scanDefaultWorkers
	}
	if n > scanMaxWorkers {
		n = scanMaxWorkers
	}
	if n > dirCount {
		n = dirCount
	}
	if n < 1 {
		n = 1
	}
	return n
}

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
		filters:  filters,
		depth:    opts.Depth,
		log:      opts.Log,
		bus:      opts.Bus,
		taskID:   opts.TaskID,
		prog:     prog,
		warnings: []string{},
		entries:  []core.Entry{},
	}
	source := filepath.Clean(opts.SourcePath)

	// 阶段一：单 goroutine 枚举目录树。
	tasks, enumWarnings, err := s.enumerateDirs(ctx, source)
	if err != nil {
		// 串行实现会在失败前把已遇到的 warning 写出，这里保持一致。
		s.flushWarnings(enumWarnings)
		return nil, s.warnings, err
	}

	// 阶段二：有界 worker 池处理每个目录里的条目。
	results, runErr := s.runWorkers(ctx, tasks)

	// warning 汇总（含阶段一的子目录读取失败）按确定的 DFS 序号排序后，
	// 只在主 goroutine 写日志与推送 Bus，保证顺序稳定。
	allWarnings := enumWarnings
	for _, res := range results {
		allWarnings = append(allWarnings, res.warnings...)
	}
	sort.SliceStable(allWarnings, func(i, j int) bool {
		return allWarnings[i].seq < allWarnings[j].seq
	})
	s.flushWarnings(allWarnings)

	if runErr != nil {
		return nil, s.warnings, runErr
	}
	// 元数据编码失败（实践上不可达）在串行实现里会立即中止扫描。
	for _, res := range results {
		if res.fatalErr != nil {
			return nil, s.warnings, res.fatalErr
		}
	}

	// 进度只在主 goroutine 汇总时更新，done 单调递增，不会乱序倒退。
	for _, res := range results {
		for _, entry := range res.entries {
			s.entries = append(s.entries, entry)
			s.prog.update(entry.Path, int64(len(s.entries)))
		}
	}

	sort.Slice(s.entries, func(i, j int) bool { return s.entries[i].Path < s.entries[j].Path })

	if opts.Log != nil {
		opts.Log.Info("[扫描] 完成，共 %d 个条目", len(s.entries))
	}
	return s.entries, s.warnings, nil
}

// warningAt 是一条带 DFS 序号的 warning，序号决定汇总后的输出顺序。
type warningAt struct {
	seq int
	msg string
}

// dirItem 是目录里的一个待处理条目；seq 是它在整个 DFS 中的事件位置。
type dirItem struct {
	name string
	seq  int
}

// dirTask 是阶段一产出的一个待处理目录。
type dirTask struct {
	absDir string
	relDir string // 相对源目录的 '/' 路径，根目录为空
	items  []dirItem
}

// dirResult 是一个目录的处理结果，由单个 worker 独占写入，按任务下标归位。
type dirResult struct {
	entries  []core.Entry
	warnings []warningAt
	fatalErr error
}

// scanner 是一次扫描的共享只读配置 + 主 goroutine 独占的可变状态。
// worker 只读取 filters/depth，所有 entries/warnings/prog/log/bus 的写入
// 都发生在主 goroutine，因此无需为这些字段加锁。
type scanner struct {
	filters *filterSet
	depth   int
	log     *logfile.Logger
	bus     *state.Bus
	taskID  string
	prog    *progress

	warnings []string
	entries  []core.Entry
}

// enumerateDirs 枚举目录树，产出有序的目录任务列表与子目录读取失败的 warning。
// 只用 os.ReadDir + DirEntry.IsDir，尽量不 stat；是否递归的判断与串行实现一致：
// UTF-8 名称、IsDir、exclude_dir 未命中、深度未到上限。
func (s *scanner) enumerateDirs(ctx context.Context, source string) ([]dirTask, []warningAt, error) {
	var tasks []dirTask
	var warns []warningAt
	var stopErr error
	seq := 0

	var visit func(absDir, relDir string, level int)
	visit = func(absDir, relDir string, level int) {
		if stopErr != nil {
			return
		}
		if err := ctx.Err(); err != nil {
			stopErr = err
			return
		}
		items, err := os.ReadDir(absDir)
		if err != nil {
			if relDir == "" {
				stopErr = fmt.Errorf("读取源目录失败 %s: %w", absDir, err)
				return
			}
			warns = append(warns, warningAt{seq: seq, msg: fmt.Sprintf("跳过目录 %s: %v", relDir, err)})
			seq++
			tasks = append(tasks, dirTask{absDir: absDir, relDir: relDir})
			return
		}

		// 先占位再填充，使任务按 DFS 前序排列（与串行实现添加条目的顺序一致），
		// 进度汇总的 current 路径因此也更接近串行行为。
		idx := len(tasks)
		tasks = append(tasks, dirTask{absDir: absDir, relDir: relDir})
		for _, item := range items {
			if err := ctx.Err(); err != nil {
				stopErr = err
				return
			}
			name := item.Name()
			rel := name
			if relDir != "" {
				rel = relDir + "/" + name
			}
			tasks[idx].items = append(tasks[idx].items, dirItem{name: name, seq: seq})
			seq++

			// 阶段一只决定是否递归；UTF-8/类型/stat 的最终判断在阶段二，
			// 这里跳过递归不会漏掉串行实现产生的 warning。
			if !utf8.ValidString(name) || !item.IsDir() {
				continue
			}
			if s.filters.excludeDir(rel) {
				continue
			}
			if s.depth != 0 && level >= s.depth {
				continue
			}
			visit(filepath.Join(absDir, name), rel, level+1)
			if stopErr != nil {
				return
			}
		}
	}
	visit(source, "", 1)
	return tasks, warns, stopErr
}

// runWorkers 用有界 worker 池处理目录任务。工作队列预填后关闭，worker 通过
// range 取下标，结果写入 results[idx]（下标互不重叠，无数据竞争）。
func (s *scanner) runWorkers(ctx context.Context, tasks []dirTask) ([]dirResult, error) {
	results := make([]dirResult, len(tasks))
	if err := ctx.Err(); err != nil {
		return results, err
	}
	if len(tasks) == 0 {
		return results, nil
	}

	work := make(chan int, len(tasks))
	for i := range tasks {
		work <- i
	}
	close(work)

	n := effectiveWorkerCount(len(tasks))
	var wg sync.WaitGroup
	wg.Add(n)
	for w := 0; w < n; w++ {
		go func() {
			defer wg.Done()
			for idx := range work {
				// ctx 取消：快速中断，剩余任务保持零值，主 goroutine 随后返回错误。
				if ctx.Err() != nil {
					return
				}
				s.processDir(ctx, tasks[idx], &results[idx])
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return results, err
	}
	return results, nil
}

// processDir 处理一个目录里的所有条目，逻辑与串行 walkDir 的条目循环一致，
// 但不递归（子树由阶段一的目录任务覆盖）。
func (s *scanner) processDir(ctx context.Context, task dirTask, res *dirResult) {
	for _, item := range task.items {
		if ctx.Err() != nil {
			return
		}
		rel := item.name
		if task.relDir != "" {
			rel = task.relDir + "/" + item.name
		}
		abs := filepath.Join(task.absDir, item.name)

		// Linux 上可能存在非 UTF-8 文件名；v1 跳过并告警，不做静默替换。
		if !utf8.ValidString(item.name) {
			res.warnings = append(res.warnings, warningAt{seq: item.seq,
				msg: fmt.Sprintf("跳过文件 %s: 文件名不是合法的 UTF-8", rel)})
			continue
		}

		meta, err := fsutil.Stat(abs)
		if err != nil {
			res.warnings = append(res.warnings, warningAt{seq: item.seq,
				msg: fmt.Sprintf("跳过文件 %s: %v", rel, err)})
			continue
		}

		switch meta.Type {
		case "dir":
			// exclude_dir 命中时整棵子树不扫描，也不记录目录条目。
			if s.filters.excludeDir(rel) {
				continue
			}
			entry, err := makeEntry(rel, meta)
			if err != nil {
				res.fatalErr = err
				return
			}
			res.entries = append(res.entries, entry)
		case "symlink":
			// 不跟随链接；即使目标缺失也照常记录。
			entry, err := makeEntry(rel, meta)
			if err != nil {
				res.fatalErr = err
				return
			}
			res.entries = append(res.entries, entry)
		case "file":
			special, err := fsutil.IsSpecial(abs)
			if err != nil {
				res.warnings = append(res.warnings, warningAt{seq: item.seq,
					msg: fmt.Sprintf("跳过文件 %s: %v", rel, err)})
				continue
			}
			if special {
				res.warnings = append(res.warnings, warningAt{seq: item.seq,
					msg: fmt.Sprintf("跳过特殊文件 %s: socket/FIFO/设备文件不受支持", rel)})
				continue
			}
			// include/exclude 只作用于文件，目录始终记录（用于恢复空目录）。
			if !s.filters.match(rel) {
				continue
			}
			entry, err := makeEntry(rel, meta)
			if err != nil {
				res.fatalErr = err
				return
			}
			res.entries = append(res.entries, entry)
		default:
			res.warnings = append(res.warnings, warningAt{seq: item.seq,
				msg: fmt.Sprintf("跳过文件 %s: 未知的文件类型 %q", rel, meta.Type)})
		}
	}
}

// makeEntry 规范化元数据并编码，等价于串行 add 中除进度上报以外的部分。
func makeEntry(rel string, meta fsutil.Meta) (core.Entry, error) {
	// dlist 约定：目录和符号链接不记录大小。
	if meta.Type == "dir" || meta.Type == "symlink" {
		meta.Size = 0
	}
	// MetaJSON 只在写索引库时需要，不再随扫描结果常驻内存（99 万文件约
	// 150MB）。这里仍调用 core.MetaJSON 计算出规范的 MetaHash；写库时由
	// pipeline_dlist.ensureFileLookup 用同一个函数从 Meta 现场重建 JSON。
	_, hash, err := core.MetaJSON(meta)
	if err != nil {
		return core.Entry{}, fmt.Errorf("编码元数据失败 %s: %w", rel, err)
	}
	return core.Entry{
		Path:     rel,
		Meta:     meta,
		MetaHash: hash,
	}, nil
}

// flushWarnings 在主 goroutine 按给定顺序写 warning：加入返回值、写 WARN
// 日志，并立即推送到通知面板。日志保留完整原始错误（含绝对路径与英文），
// 前端只收到简化后的中文短因。
func (s *scanner) flushWarnings(ws []warningAt) {
	for _, w := range ws {
		s.warn("%s", w.msg)
	}
}

// warn 记录一条 warning：加入返回值、写 WARN 日志，并立即推送到通知面板。
func (s *scanner) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.warnings = append(s.warnings, msg)
	if s.log != nil {
		s.log.Warn("%s", msg)
	}
	if s.bus != nil {
		s.bus.AddWarning(fsutil.WarningText(s.taskID, msg))
	}
}
