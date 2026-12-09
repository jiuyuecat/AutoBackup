package full

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"autobackup/internal/config"
)

func TestRunFiltersAndDepth(t *testing.T) {
	src := t.TempDir()
	files := []string{
		"root.txt",
		"root.log",
		"sub/keep.txt",
		"sub/skip.tmp",
		"sub/deep/nested.txt",
		"中文/文件.txt",
	}
	for _, rel := range files {
		writeTestFile(t, filepath.Join(src, filepath.FromSlash(rel)), rel)
	}

	include := func(patterns ...string) []config.Filter {
		filters := make([]config.Filter, 0, len(patterns))
		for _, pattern := range patterns {
			filters = append(filters, config.Filter{Kind: config.FilterKindInclude, Pattern: pattern})
		}
		return filters
	}
	exclude := func(patterns ...string) []config.Filter {
		filters := make([]config.Filter, 0, len(patterns))
		for _, pattern := range patterns {
			filters = append(filters, config.Filter{Kind: config.FilterKindExclude, Pattern: pattern})
		}
		return filters
	}

	tests := []struct {
		name    string
		depth   int
		filters []config.Filter
		want    []string
	}{
		{
			name:    "无过滤不限深度",
			depth:   0,
			filters: nil,
			want:    files,
		},
		{
			name:    "include 后缀匹配相对路径",
			depth:   0,
			filters: include(`\.txt$`),
			want:    []string{"root.txt", "sub/keep.txt", "sub/deep/nested.txt", "中文/文件.txt"},
		},
		{
			name:    "exclude 后缀排除",
			depth:   0,
			filters: exclude(`\.tmp$`),
			want:    []string{"root.txt", "root.log", "sub/keep.txt", "sub/deep/nested.txt", "中文/文件.txt"},
		},
		{
			name:    "include 与 exclude 组合",
			depth:   0,
			filters: append(include(`^sub/`), exclude(`deep`)...),
			want:    []string{"sub/keep.txt", "sub/skip.tmp"},
		},
		{
			name:    "正则为查找且区分大小写",
			depth:   0,
			filters: include(`ROOT\.TXT$`),
			want:    nil,
		},
		{
			name:    "目录本身不参与过滤",
			depth:   0,
			filters: exclude(`^sub$`),
			want:    files,
		},
		{
			name:    "深度 1 只含根目录文件",
			depth:   1,
			filters: nil,
			want:    []string{"root.txt", "root.log"},
		},
		{
			name:    "深度 2 含一层子目录",
			depth:   2,
			filters: nil,
			want:    []string{"root.txt", "root.log", "sub/keep.txt", "sub/skip.tmp", "中文/文件.txt"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tgt := t.TempDir()
			task := testTask(src, tgt)
			task.Depth = test.depth
			task.Filters = test.filters

			result, err := newTestEngine().Run(context.Background(), task)
			if err != nil {
				t.Fatalf("Run 失败: %v", err)
			}
			entries := readZip(t, result.OutputPath)
			assertEntryNames(t, entries, test.want)
			if result.Files != int64(len(test.want)) {
				t.Fatalf("Files = %d, want %d", result.Files, len(test.want))
			}
		})
	}
}

func TestCompileFiltersInvalidKind(t *testing.T) {
	if _, err := compileFilters([]config.Filter{{Kind: "skip", Pattern: "x"}}); err == nil {
		t.Fatal("非法过滤器类型应返回错误")
	}
}

// TestRunExcludeDirFilters 覆盖 exclude_dir：命中目录整棵子树不扫描，
// 只作用于目录且源目录根不可排除。
func TestRunExcludeDirFilters(t *testing.T) {
	src := t.TempDir()
	for _, rel := range []string{
		"root.txt",
		"map/top.txt",
		"map/nested/deep.txt",
		"a/map/inner.txt",
		"a/other.txt",
		"x/map",
	} {
		writeTestFile(t, filepath.Join(src, filepath.FromSlash(rel)), rel)
	}

	excludeDir := func(patterns ...string) []config.Filter {
		filters := make([]config.Filter, 0, len(patterns))
		for _, pattern := range patterns {
			filters = append(filters, config.Filter{Kind: config.FilterKindExcludeDir, Pattern: pattern})
		}
		return filters
	}
	all := []string{
		"a/map/inner.txt",
		"a/other.txt",
		"map/nested/deep.txt",
		"map/top.txt",
		"root.txt",
		"x/map",
	}

	tests := []struct {
		name    string
		filters []config.Filter
		want    []string
	}{
		{
			name:    "根层目录排除整棵子树",
			filters: excludeDir(`^map$`),
			want:    []string{"a/map/inner.txt", "a/other.txt", "root.txt", "x/map"},
		},
		{
			name:    "嵌套目录规则",
			filters: excludeDir(`^a/map$`),
			want:    []string{"a/other.txt", "map/nested/deep.txt", "map/top.txt", "root.txt", "x/map"},
		},
		{
			name:    "目录规则不影响同名文件",
			filters: excludeDir(`^x/map$`),
			want:    all,
		},
		{
			name:    "源目录根不被排除",
			filters: excludeDir(`^$`),
			want:    all,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tgt := t.TempDir()
			task := testTask(src, tgt)
			task.Filters = test.filters

			result, err := newTestEngine().Run(context.Background(), task)
			if err != nil {
				t.Fatalf("Run 失败: %v", err)
			}
			entries := readZip(t, result.OutputPath)
			assertEntryNames(t, entries, test.want)
			if result.Files != int64(len(test.want)) {
				t.Fatalf("Files = %d, want %d", result.Files, len(test.want))
			}
		})
	}
}

func TestFilterSetMatchEmptyPattern(t *testing.T) {
	// 空正则在 Python 与 Go 中都能匹配任意字符串；exclude 空模式应排除所有文件。
	set, err := compileFilters([]config.Filter{{Kind: config.FilterKindExclude, Pattern: ""}})
	if err != nil {
		t.Fatalf("compileFilters 失败: %v", err)
	}
	if set.match("a.txt") {
		t.Fatal("空 exclude 模式应排除所有路径")
	}

	set, err = compileFilters([]config.Filter{{Kind: config.FilterKindInclude, Pattern: ""}})
	if err != nil {
		t.Fatalf("compileFilters 失败: %v", err)
	}
	if !set.match("a.txt") {
		t.Fatal("空 include 模式应包含所有路径")
	}
}

func TestRunDepthZeroIsUnlimited(t *testing.T) {
	src := t.TempDir()
	deep := filepath.Join(src, "a", "b", "c", "d", "e")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatalf("创建深层目录失败: %v", err)
	}
	writeTestFile(t, filepath.Join(deep, "deep.txt"), "deep")

	tgt := t.TempDir()
	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	entries := readZip(t, result.OutputPath)
	assertEntryNames(t, entries, []string{"a/b/c/d/e/deep.txt"})
}
