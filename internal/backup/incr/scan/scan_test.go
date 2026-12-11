package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
)

// scanWriteFile 创建父目录并写入文件内容。
func scanWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建目录 %s 失败: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写入文件 %s 失败: %v", path, err)
	}
}

// scanAssertPaths 断言条目路径（已排序）与期望一致。
func scanAssertPaths(t *testing.T, entries []core.Entry, want []string) {
	t.Helper()
	got := scanEntryPaths(entries)
	if !slices.Equal(got, want) {
		t.Fatalf("条目路径 = %v, want %v", got, want)
	}
}

// scanEntryPaths 提取条目路径。
func scanEntryPaths(entries []core.Entry) []string {
	paths := make([]string, len(entries))
	for i, entry := range entries {
		paths[i] = entry.Path
	}
	return paths
}

// scanEntryByPath 按路径查找条目，不存在时失败。
func scanEntryByPath(t *testing.T, entries []core.Entry, path string) core.Entry {
	t.Helper()
	for _, entry := range entries {
		if entry.Path == path {
			return entry
		}
	}
	t.Fatalf("缺少条目 %q，实际条目: %v", path, scanEntryPaths(entries))
	return core.Entry{}
}

// scanWarningContains 判断是否存在包含指定子串的 warning。
func scanWarningContains(warnings []string, substr string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, substr) {
			return true
		}
	}
	return false
}

func TestScanBasicTree(t *testing.T) {
	root := t.TempDir()
	scanWriteFile(t, filepath.Join(root, "root.txt"), "hello")
	scanWriteFile(t, filepath.Join(root, "empty.txt"), "")
	scanWriteFile(t, filepath.Join(root, "dirA", "a.txt"), "abc")
	scanWriteFile(t, filepath.Join(root, "dirA", "sub", "nested.txt"), "nested")
	scanWriteFile(t, filepath.Join(root, "中文 目录", "空格 文件.txt"), "中文")
	if err := os.MkdirAll(filepath.Join(root, "emptyDir"), 0o755); err != nil {
		t.Fatalf("创建空目录失败: %v", err)
	}

	entries, warnings, err := Scan(context.Background(), Options{SourcePath: root})
	if err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("不应有 warning: %v", warnings)
	}

	scanAssertPaths(t, entries, []string{
		"dirA",
		"dirA/a.txt",
		"dirA/sub",
		"dirA/sub/nested.txt",
		"empty.txt",
		"emptyDir",
		"root.txt",
		"中文 目录",
		"中文 目录/空格 文件.txt",
	})

	wantSizes := map[string]int64{
		"dirA/a.txt":          3,
		"dirA/sub/nested.txt": 6,
		"empty.txt":           0,
		"root.txt":            5,
		"中文 目录/空格 文件.txt":     int64(len("中文")),
	}
	for _, entry := range entries {
		// MetaJSON 不再随扫描结果常驻，写库时由 Meta 现场重建；这里验证
		// 同一 Meta 重建出的 JSON 与 MetaHash 一致。
		metaJSON, metaHash, err := core.MetaJSON(entry.Meta)
		if err != nil {
			t.Fatalf("编码 %q 元数据失败: %v", entry.Path, err)
		}
		if metaJSON == "" || entry.MetaHash == "" || metaHash != entry.MetaHash {
			t.Fatalf("条目 %q MetaJSON/MetaHash 不一致: json=%q hash=%q want=%q",
				entry.Path, metaJSON, entry.MetaHash, metaHash)
		}
		if strings.HasPrefix(entry.Path, "/") || strings.Contains(entry.Path, `\`) {
			t.Fatalf("条目路径 %q 必须使用 '/' 分隔且不含前导分隔符", entry.Path)
		}
		switch entry.Meta.Type {
		case "dir":
			if entry.Meta.Size != 0 {
				t.Fatalf("目录 %q Size = %d, want 0", entry.Path, entry.Meta.Size)
			}
		case "file":
			want, ok := wantSizes[entry.Path]
			if !ok {
				t.Fatalf("多出文件条目 %q", entry.Path)
			}
			if entry.Meta.Size != want {
				t.Fatalf("文件 %q Size = %d, want %d", entry.Path, entry.Meta.Size, want)
			}
		default:
			t.Fatalf("条目 %q 类型 = %q, want file/dir", entry.Path, entry.Meta.Type)
		}
	}

	// dlist 约定：目录的 size 在 MetaJSON 中也必须为 0。
	emptyDirJSON, _, err := core.MetaJSON(scanEntryByPath(t, entries, "emptyDir").Meta)
	if err != nil || !strings.Contains(emptyDirJSON, `"size":0`) {
		t.Fatalf("目录 MetaJSON = %s, want size 0 (err %v)", emptyDirJSON, err)
	}
	rootFileJSON, _, err := core.MetaJSON(scanEntryByPath(t, entries, "root.txt").Meta)
	if err != nil || !strings.Contains(rootFileJSON, `"size":5`) {
		t.Fatalf("文件 MetaJSON = %s, want size 5 (err %v)", rootFileJSON, err)
	}
}

func TestScanFilters(t *testing.T) {
	root := t.TempDir()
	scanWriteFile(t, filepath.Join(root, "keep.txt"), "keep")
	scanWriteFile(t, filepath.Join(root, "skip.log"), "skip")
	scanWriteFile(t, filepath.Join(root, "sub", "keep.txt"), "keep")
	scanWriteFile(t, filepath.Join(root, "sub", "drop.log"), "drop")
	scanWriteFile(t, filepath.Join(root, "sub", "deep", "note.txt"), "note")
	scanWriteFile(t, filepath.Join(root, "cache", "data.txt"), "data")

	t.Run("include 与 exclude 组合", func(t *testing.T) {
		entries, warnings, err := Scan(context.Background(), Options{
			SourcePath: root,
			Filters: []config.Filter{
				{Kind: config.FilterKindInclude, Pattern: `\.txt$`},
				{Kind: config.FilterKindExclude, Pattern: `^cache/`},
				{Kind: config.FilterKindExclude, Pattern: `drop\.log$`},
			},
		})
		if err != nil {
			t.Fatalf("Scan 失败: %v", err)
		}
		if len(warnings) != 0 {
			t.Fatalf("不应有 warning: %v", warnings)
		}
		// 目录始终记录（即使被 exclude 命中），因此 cache 仍在结果里。
		scanAssertPaths(t, entries, []string{
			"cache",
			"keep.txt",
			"sub",
			"sub/deep",
			"sub/deep/note.txt",
			"sub/keep.txt",
		})
	})

	t.Run("只过滤文件不过滤目录", func(t *testing.T) {
		entries, _, err := Scan(context.Background(), Options{
			SourcePath: root,
			Filters: []config.Filter{
				{Kind: config.FilterKindInclude, Pattern: `^sub/`},
			},
		})
		if err != nil {
			t.Fatalf("Scan 失败: %v", err)
		}
		scanAssertPaths(t, entries, []string{
			"cache",
			"sub",
			"sub/deep",
			"sub/deep/note.txt",
			"sub/drop.log",
			"sub/keep.txt",
		})
	})

	t.Run("排除优先", func(t *testing.T) {
		entries, _, err := Scan(context.Background(), Options{
			SourcePath: root,
			Filters: []config.Filter{
				{Kind: config.FilterKindInclude, Pattern: `\.txt$`},
				{Kind: config.FilterKindExclude, Pattern: `\.txt$`},
			},
		})
		if err != nil {
			t.Fatalf("Scan 失败: %v", err)
		}
		scanAssertPaths(t, entries, []string{"cache", "sub", "sub/deep"})
	})

	t.Run("区分大小写", func(t *testing.T) {
		entries, _, err := Scan(context.Background(), Options{
			SourcePath: root,
			Filters: []config.Filter{
				{Kind: config.FilterKindInclude, Pattern: `^KEEP\.txt$`},
			},
		})
		if err != nil {
			t.Fatalf("Scan 失败: %v", err)
		}
		scanAssertPaths(t, entries, []string{"cache", "sub", "sub/deep"})
	})

	t.Run("非法正则", func(t *testing.T) {
		_, _, err := Scan(context.Background(), Options{
			SourcePath: root,
			Filters:    []config.Filter{{Kind: config.FilterKindInclude, Pattern: `(`}},
		})
		if err == nil {
			t.Fatal("非法正则应当返回错误")
		}
		if !strings.Contains(err.Error(), "过滤器正则无效") {
			t.Fatalf("错误信息 = %q, want 包含“过滤器正则无效”", err)
		}
	})

	t.Run("非法类型", func(t *testing.T) {
		_, _, err := Scan(context.Background(), Options{
			SourcePath: root,
			Filters:    []config.Filter{{Kind: "wild", Pattern: `.*`}},
		})
		if err == nil {
			t.Fatal("非法过滤器类型应当返回错误")
		}
	})
}

// TestScanExcludeDirFilters 覆盖 exclude_dir：命中目录不产生条目、不递归，
// 未命中目录正常记录，目录规则不影响同名文件。
func TestScanExcludeDirFilters(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"keep.txt",
		"map/top.txt",
		"map/nested/deep.txt",
		"a/map/inner.txt",
		"a/other.txt",
		"x/map",
	} {
		scanWriteFile(t, filepath.Join(root, filepath.FromSlash(rel)), rel)
	}

	all := []string{
		"a",
		"a/map",
		"a/map/inner.txt",
		"a/other.txt",
		"keep.txt",
		"map",
		"map/nested",
		"map/nested/deep.txt",
		"map/top.txt",
		"x",
		"x/map",
	}

	tests := []struct {
		name    string
		pattern string
		want    []string
	}{
		{
			name:    "根层目录整棵子树不产生条目",
			pattern: `^map$`,
			want: []string{
				"a",
				"a/map",
				"a/map/inner.txt",
				"a/other.txt",
				"keep.txt",
				"x",
				"x/map",
			},
		},
		{
			name:    "嵌套目录规则",
			pattern: `^a/map$`,
			want: []string{
				"a",
				"a/other.txt",
				"keep.txt",
				"map",
				"map/nested",
				"map/nested/deep.txt",
				"map/top.txt",
				"x",
				"x/map",
			},
		},
		{
			name:    "目录规则不影响同名文件",
			pattern: `^x/map$`,
			want:    all,
		},
		{
			name:    "源目录根不被排除",
			pattern: `^$`,
			want:    all,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			entries, warnings, err := Scan(context.Background(), Options{
				SourcePath: root,
				Filters: []config.Filter{
					{Kind: config.FilterKindExcludeDir, Pattern: test.pattern},
				},
			})
			if err != nil {
				t.Fatalf("Scan 失败: %v", err)
			}
			if len(warnings) != 0 {
				t.Fatalf("不应有 warning: %v", warnings)
			}
			scanAssertPaths(t, entries, test.want)
		})
	}
}

func TestScanDepth(t *testing.T) {
	root := t.TempDir()
	scanWriteFile(t, filepath.Join(root, "root.txt"), "root")
	scanWriteFile(t, filepath.Join(root, "d1", "f1.txt"), "f1")
	scanWriteFile(t, filepath.Join(root, "d1", "d2", "f2.txt"), "f2")
	scanWriteFile(t, filepath.Join(root, "d1", "d2", "d3", "f3.txt"), "f3")

	cases := []struct {
		depth int
		want  []string
	}{
		{1, []string{"d1", "root.txt"}},
		{2, []string{"d1", "d1/d2", "d1/f1.txt", "root.txt"}},
		{3, []string{"d1", "d1/d2", "d1/d2/d3", "d1/d2/f2.txt", "d1/f1.txt", "root.txt"}},
		{0, []string{"d1", "d1/d2", "d1/d2/d3", "d1/d2/d3/f3.txt", "d1/d2/f2.txt", "d1/f1.txt", "root.txt"}},
	}
	for _, tc := range cases {
		t.Run("depth="+strconv.Itoa(tc.depth), func(t *testing.T) {
			entries, warnings, err := Scan(context.Background(), Options{SourcePath: root, Depth: tc.depth})
			if err != nil {
				t.Fatalf("Scan 失败: %v", err)
			}
			if len(warnings) != 0 {
				t.Fatalf("不应有 warning: %v", warnings)
			}
			scanAssertPaths(t, entries, tc.want)
		})
	}

	t.Run("负数深度", func(t *testing.T) {
		if _, _, err := Scan(context.Background(), Options{SourcePath: root, Depth: -1}); err == nil {
			t.Fatal("负数深度应当返回错误")
		}
	})
}

func TestScanSymlinks(t *testing.T) {
	root := t.TempDir()
	scanWriteFile(t, filepath.Join(root, "target.txt"), "data")
	scanWriteFile(t, filepath.Join(root, "targetdir", "inner.txt"), "inner")

	if err := os.Symlink("target.txt", filepath.Join(root, "link.txt")); err != nil {
		t.Skipf("当前系统不支持创建符号链接: %v", err)
	}
	if err := os.Symlink("targetdir", filepath.Join(root, "linkdir")); err != nil {
		t.Skipf("当前系统不支持创建目录符号链接: %v", err)
	}
	if err := os.Symlink("missing", filepath.Join(root, "dangling")); err != nil {
		t.Skipf("当前系统不支持创建悬空符号链接: %v", err)
	}

	entries, warnings, err := Scan(context.Background(), Options{SourcePath: root})
	if err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("不应有 warning: %v", warnings)
	}

	// 不跟随链接：linkdir 内部的文件不能出现在结果中；悬空链接照常记录。
	scanAssertPaths(t, entries, []string{
		"dangling",
		"link.txt",
		"linkdir",
		"target.txt",
		"targetdir",
		"targetdir/inner.txt",
	})

	for path, target := range map[string]string{
		"link.txt": "target.txt",
		"linkdir":  "targetdir",
		"dangling": "missing",
	} {
		entry := scanEntryByPath(t, entries, path)
		if entry.Meta.Type != "symlink" {
			t.Fatalf("%q 类型 = %q, want symlink", path, entry.Meta.Type)
		}
		if entry.Meta.Size != 0 {
			t.Fatalf("%q Size = %d, want 0", path, entry.Meta.Size)
		}
		if entry.Meta.LinkTarget != target {
			t.Fatalf("%q LinkTarget = %q, want %q", path, entry.Meta.LinkTarget, target)
		}
		metaJSON, _, err := core.MetaJSON(entry.Meta)
		if err != nil || !strings.Contains(metaJSON, `"link_target":"`+target+`"`) {
			t.Fatalf("%q MetaJSON = %s, want link_target %q (err %v)", path, metaJSON, target, err)
		}
	}
}

func TestScanCancel(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 5; i++ {
		scanWriteFile(t, filepath.Join(root, "file"+strconv.Itoa(i)+".txt"), "x")
	}

	t.Run("开始前已取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		entries, _, err := Scan(ctx, Options{SourcePath: root})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if entries != nil {
			t.Fatalf("取消后不应返回条目: %v", scanEntryPaths(entries))
		}
	})

	t.Run("扫描中取消", func(t *testing.T) {
		// 前两次 ctx.Err 返回 nil（Scan 入口与 walkDir 入口），之后取消。
		ctx := &scanCancelAfterChecks{Context: context.Background(), checks: 2}
		entries, _, err := Scan(ctx, Options{SourcePath: root})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if entries != nil {
			t.Fatalf("取消后不应返回条目: %v", scanEntryPaths(entries))
		}
	})
}

// scanCancelAfterChecks 在指定次数的 Err 调用后返回 context.Canceled，
// 用于确定性地测试扫描中途取消（不依赖 goroutine 与 sleep）。
type scanCancelAfterChecks struct {
	context.Context
	checks int32
}

func (c *scanCancelAfterChecks) Err() error {
	c.checks--
	if c.checks < 0 {
		return context.Canceled
	}
	return nil
}

func TestScanErrors(t *testing.T) {
	t.Run("空源路径", func(t *testing.T) {
		if _, _, err := Scan(context.Background(), Options{}); err == nil {
			t.Fatal("空源路径应当返回错误")
		}
	})

	t.Run("源目录不存在", func(t *testing.T) {
		_, _, err := Scan(context.Background(), Options{
			SourcePath: filepath.Join(t.TempDir(), "missing"),
		})
		if err == nil {
			t.Fatal("源目录不存在应当返回错误")
		}
		if !strings.Contains(err.Error(), "读取源目录失败") {
			t.Fatalf("错误信息 = %q, want 包含“读取源目录失败”", err)
		}
	})
}

func TestScanLogsAndPreservesOtherActive(t *testing.T) {
	root := t.TempDir()
	scanWriteFile(t, filepath.Join(root, "only.txt"), "x")

	logDir := t.TempDir()
	logger, err := logfile.Open(logfile.Options{Dir: logDir})
	if err != nil {
		t.Fatalf("打开日志失败: %v", err)
	}

	bus := state.New(10)
	bus.UpdateActive(state.Active{TaskID: "other-task", Phase: "processing", FilesDone: 3})

	entries, warnings, err := Scan(context.Background(), Options{
		SourcePath: root,
		Log:        logger,
		Bus:        bus,
		TaskID:     "scan-task",
	})
	if err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "only.txt" {
		t.Fatalf("条目 = %v, want [only.txt]", scanEntryPaths(entries))
	}
	if len(warnings) != 0 {
		t.Fatalf("不应有 warning: %v", warnings)
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("关闭日志失败: %v", err)
	}

	// 扫描结束只移除本任务的 active，其他任务的进度保持不变。
	active := bus.Snapshot().Active
	if len(active) != 1 || active[0].TaskID != "other-task" || active[0].Phase != "processing" {
		t.Fatalf("active = %+v, want 仅保留 other-task/processing", active)
	}
	if active[0].FilesDone != 3 {
		t.Fatalf("other-task FilesDone = %d, want 3", active[0].FilesDone)
	}

	matches, err := filepath.Glob(filepath.Join(logDir, "*.log"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("日志文件 = %v, err = %v, want 恰好一个", matches, err)
	}
	data, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("读取日志失败: %v", err)
	}
	body := string(data)
	if !strings.Contains(body, "[扫描] 正在统计文件: "+root) {
		t.Fatalf("日志缺少扫描开始行: %s", body)
	}
	if !strings.Contains(body, "[扫描] 完成，共 1 个条目") {
		t.Fatalf("日志缺少扫描完成行: %s", body)
	}
}
