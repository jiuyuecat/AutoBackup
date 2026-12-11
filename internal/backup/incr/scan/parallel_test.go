package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
)

// serialScan 是改造前的串行实现，作为并行实现的对照基准。
// 逻辑逐行对应原 walkDir/add，保留相同的 warning 顺序与条目顺序。
func serialScan(ctx context.Context, source string, depth int, filters []config.Filter) ([]core.Entry, []string, error) {
	fs, err := compileFilters(filters)
	if err != nil {
		return nil, nil, err
	}
	var entries []core.Entry
	var warnings []string
	warn := func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}
	add := func(rel string, meta fsutil.Meta) error {
		if meta.Type == "dir" || meta.Type == "symlink" {
			meta.Size = 0
		}
		_, hash, err := core.MetaJSON(meta)
		if err != nil {
			return fmt.Errorf("编码元数据失败 %s: %w", rel, err)
		}
		entries = append(entries, core.Entry{Path: rel, Meta: meta, MetaHash: hash})
		return nil
	}
	var walk func(absDir, relDir string, level int) error
	walk = func(absDir, relDir string, level int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		items, err := os.ReadDir(absDir)
		if err != nil {
			if relDir == "" {
				return fmt.Errorf("读取源目录失败 %s: %w", absDir, err)
			}
			warn("跳过目录 %s: %v", relDir, err)
			return nil
		}
		for _, item := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := item.Name()
			rel := name
			if relDir != "" {
				rel = relDir + "/" + name
			}
			abs := filepath.Join(absDir, name)
			if !utf8.ValidString(name) {
				warn("跳过文件 %s: 文件名不是合法的 UTF-8", rel)
				continue
			}
			meta, err := fsutil.Stat(abs)
			if err != nil {
				warn("跳过文件 %s: %v", rel, err)
				continue
			}
			switch meta.Type {
			case "dir":
				if fs.excludeDir(rel) {
					continue
				}
				if err := add(rel, meta); err != nil {
					return err
				}
				if depth != 0 && level >= depth {
					continue
				}
				if err := walk(abs, rel, level+1); err != nil {
					return err
				}
			case "symlink":
				if err := add(rel, meta); err != nil {
					return err
				}
			case "file":
				special, err := fsutil.IsSpecial(abs)
				if err != nil {
					warn("跳过文件 %s: %v", rel, err)
					continue
				}
				if special {
					warn("跳过特殊文件 %s: socket/FIFO/设备文件不受支持", rel)
					continue
				}
				if !fs.match(rel) {
					continue
				}
				if err := add(rel, meta); err != nil {
					return err
				}
			default:
				warn("跳过文件 %s: 未知的文件类型 %q", rel, meta.Type)
			}
		}
		return nil
	}
	if err := walk(source, "", 1); err != nil {
		return nil, warnings, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, warnings, nil
}

// assertScanEqualSerial 比较并行与串行结果逐字节一致（条目含 Meta/MetaHash，
// warning 的顺序与内容也要一致）。
func assertScanEqualSerial(t *testing.T, source string, opts Options) {
	t.Helper()
	wantEntries, wantWarnings, wantErr := serialScan(context.Background(), source, opts.Depth, opts.Filters)
	gotEntries, gotWarnings, gotErr := Scan(context.Background(), opts)
	if (wantErr == nil) != (gotErr == nil) {
		t.Fatalf("err = %v, 串行 err = %v", gotErr, wantErr)
	}
	// 归一化 nil 与空切片，避免 reflect.DeepEqual 因 nil vs [] 产生差异。
	if wantEntries == nil {
		wantEntries = []core.Entry{}
	}
	if gotEntries == nil {
		gotEntries = []core.Entry{}
	}
	if wantWarnings == nil {
		wantWarnings = []string{}
	}
	if gotWarnings == nil {
		gotWarnings = []string{}
	}
	if !reflect.DeepEqual(gotEntries, wantEntries) {
		t.Fatalf("并行条目与串行不一致\n got: %+v\nwant: %+v", gotEntries, wantEntries)
	}
	if !reflect.DeepEqual(gotWarnings, wantWarnings) {
		t.Fatalf("并行 warning 与串行不一致\n got: %v\nwant: %v", gotWarnings, wantWarnings)
	}
}

// makeParallelFixture 构造包含目录、文件、符号链接、中文名的多层目录树。
func makeParallelFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, rel := range []string{
		"root.txt",
		"root.log",
		"dirA/a.txt",
		"dirA/sub/nested.txt",
		"dirB/b.txt",
		"dirB/deep/deeper/x.txt",
		"中文 目录/空格 文件.txt",
		"emptyDir/.keep",
	} {
		scanWriteFile(t, filepath.Join(root, filepath.FromSlash(rel)), rel)
	}
	if err := os.MkdirAll(filepath.Join(root, "emptyDir2"), 0o755); err != nil {
		t.Fatalf("创建空目录失败: %v", err)
	}
	if err := os.Symlink("root.txt", filepath.Join(root, "link.txt")); err != nil {
		t.Skipf("当前系统不支持符号链接: %v", err)
	}
	if err := os.Symlink("dirA", filepath.Join(root, "linkdir")); err != nil {
		t.Skipf("当前系统不支持目录符号链接: %v", err)
	}
	if err := os.Symlink("missing", filepath.Join(root, "dangling")); err != nil {
		t.Skipf("当前系统不支持悬空符号链接: %v", err)
	}
	return root
}

// TestParallelMatchesSerial 覆盖并行扫描与串行参考结果逐字节一致：
// 目录、文件、符号链接、过滤、深度边界、exclude_dir。
func TestParallelMatchesSerial(t *testing.T) {
	root := makeParallelFixture(t)

	cases := []struct {
		name string
		opts Options
	}{
		{name: "无过滤 unlimited depth", opts: Options{SourcePath: root}},
		{name: "深度1", opts: Options{SourcePath: root, Depth: 1}},
		{name: "深度2", opts: Options{SourcePath: root, Depth: 2}},
		{name: "深度3", opts: Options{SourcePath: root, Depth: 3}},
		{name: "include 与 exclude", opts: Options{SourcePath: root, Filters: []config.Filter{
			{Kind: config.FilterKindInclude, Pattern: `\.txt$`},
			{Kind: config.FilterKindExclude, Pattern: `^dirB/`},
		}}},
		{name: "exclude_dir 剪枝", opts: Options{SourcePath: root, Filters: []config.Filter{
			{Kind: config.FilterKindExcludeDir, Pattern: `^dirA$`},
		}}},
		{name: "include 与 exclude_dir 与深度组合", opts: Options{SourcePath: root, Depth: 2, Filters: []config.Filter{
			{Kind: config.FilterKindInclude, Pattern: `\.(txt|log)$`},
			{Kind: config.FilterKindExclude, Pattern: `root\.log$`},
			{Kind: config.FilterKindExcludeDir, Pattern: `^中文 目录$`},
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 用多种 worker 配置重复，确保并发度不影响结果。
			for _, cpu := range []int{1, 3, 8, 0} {
				old := scanCPUCount
				scanCPUCount = cpu
				func() {
					defer func() { scanCPUCount = old }()
					assertScanEqualSerial(t, root, tc.opts)
				}()
			}
		})
	}
}

// TestParallelWarningsOrderStable 验证并行下多个 warning 的顺序仍与串行 DFS 一致。
func TestParallelWarningsOrderStable(t *testing.T) {
	root := t.TempDir()
	// 多个非 UTF-8 文件名分散在不同层，触发多条 warning。
	bad1 := string([]byte{'a', 0xff})
	bad2 := string([]byte{'b', 0xfe})
	scanWriteFile(t, filepath.Join(root, "good.txt"), "x")
	if err := os.WriteFile(filepath.Join(root, bad1), []byte("x"), 0o644); err != nil {
		t.Skipf("当前文件系统不支持非 UTF-8 文件名: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "zdir", bad2), []byte("x"), 0o644); err != nil {
		t.Skipf("当前文件系统不支持非 UTF-8 文件名: %v", err)
	}
	assertScanEqualSerial(t, root, Options{SourcePath: root})
}

// withCPUCount 临时注入 CPU 核数并在测试结束后恢复。
func withCPUCount(t *testing.T, n int) {
	t.Helper()
	old := scanCPUCount
	scanCPUCount = n
	t.Cleanup(func() { scanCPUCount = old })
}

// TestEffectiveWorkerCount 验证 worker 数按 CPU 核数、按目录数裁剪、并受硬上限约束。
func TestEffectiveWorkerCount(t *testing.T) {
	tests := []struct {
		name     string
		cpu      int
		dirCount int
		want     int
	}{
		{name: "读不到核数用默认4", cpu: 0, dirCount: 100, want: scanDefaultWorkers},
		{name: "按核数", cpu: 6, dirCount: 100, want: 6},
		{name: "按目录数裁剪", cpu: 8, dirCount: 3, want: 3},
		{name: "硬上限裁剪", cpu: 128, dirCount: 1000, want: scanMaxWorkers},
		{name: "单目录至少1", cpu: 8, dirCount: 1, want: 1},
		{name: "零目录至少1", cpu: 8, dirCount: 0, want: 1},
		{name: "负核数用默认4", cpu: -1, dirCount: 100, want: scanDefaultWorkers},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withCPUCount(t, tc.cpu)
			if got := effectiveWorkerCount(tc.dirCount); got != tc.want {
				t.Fatalf("effectiveWorkerCount(%d) with cpu=%d = %d, want %d",
					tc.dirCount, tc.cpu, got, tc.want)
			}
		})
	}
}

// cancelAfterN 在指定次数的 Err 调用后返回 context.Canceled，
// 用原子计数保证多 worker 并发下确定性（到达次数即全部取消）。
type cancelAfterN struct {
	context.Context
	left atomic.Int64
}

func (c *cancelAfterN) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

// TestWorkersRespectCancellation 验证 ctx 取消能快速中断 worker：
// 若 worker 不检查 ctx，runWorkers 会正常返回 nil；现在必须返回 context.Canceled。
func TestWorkersRespectCancellation(t *testing.T) {
	withCPUCount(t, 4)
	root := t.TempDir()
	for i := 0; i < 12; i++ {
		scanWriteFile(t, filepath.Join(root, "dir"+strconv.Itoa(i), "f.txt"), "x")
	}
	fs, err := compileFilters(nil)
	if err != nil {
		t.Fatalf("compileFilters 失败: %v", err)
	}
	s := &scanner{filters: fs}
	tasks, _, err := s.enumerateDirs(context.Background(), root)
	if err != nil {
		t.Fatalf("enumerateDirs 失败: %v", err)
	}
	if len(tasks) < 2 {
		t.Fatalf("测试需要多个目录任务，实际 %d", len(tasks))
	}

	ctx := &cancelAfterN{Context: context.Background()}
	ctx.left.Store(3) // 前 3 次 Err 返回 nil，之后全部返回 Canceled。
	done := make(chan error, 1)
	go func() {
		_, err := s.runWorkers(ctx, tasks)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runWorkers err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消后 worker 未及时退出")
	}
}

// TestScanCancelDuringWorkers 通过完整 Scan 验证扫描中取消返回 context.Canceled，
// 且不返回条目；取消由 Err 调用计数触发，确保经过足够多的检查点。
func TestScanCancelDuringWorkers(t *testing.T) {
	root := makeParallelFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx2 := &cancelOnDemand{Context: ctx, cancel: cancel}
	ctx2.left.Store(8)
	entries, _, err := Scan(ctx2, Options{SourcePath: root})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Scan err = %v, want context.Canceled", err)
	}
	if entries != nil {
		t.Fatalf("取消后不应返回条目: %v", scanEntryPaths(entries))
	}
}

// cancelOnDemand 在 Err 被调用 left 次后关闭底层 context。
type cancelOnDemand struct {
	context.Context
	cancel context.CancelFunc
	left   atomic.Int64
}

func (c *cancelOnDemand) Err() error {
	if c.left.Add(-1) <= 0 {
		c.cancel()
	}
	return c.Context.Err()
}

// TestParallelDoesNotDisturbOtherBusState 验证并行扫描下进度与 warning 推送仍只影响本任务。
func TestParallelDoesNotDisturbOtherBusState(t *testing.T) {
	root := makeParallelFixture(t)
	bus := state.New(100)
	bus.UpdateActive(state.Active{TaskID: "other", Phase: "processing", FilesDone: 7})
	logger, err := logfile.Open(logfile.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("打开日志失败: %v", err)
	}
	defer logger.Close()

	if _, _, err := Scan(context.Background(), Options{
		SourcePath: root,
		Log:        logger,
		Bus:        bus,
		TaskID:     "scan",
	}); err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	active := bus.Snapshot().Active
	if len(active) != 1 || active[0].TaskID != "other" || active[0].FilesDone != 7 {
		t.Fatalf("active = %+v, want 仅保留 other/FilesDone=7", active)
	}
}
