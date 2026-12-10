package full

import (
	"context"
	"path/filepath"
	"testing"

	"autobackup/internal/config"
)

// TestFilterSemanticsSharedWithIncremental 使用与增量扫描
// （internal/backup/incr/scan/filter_shared_test.go）完全相同的目录树和规则，
// 断言全量 zip 的文件集合与增量扫描的文件集合一致，防止共享过滤器语义漂移。
// 两处 fixture、规则与期望必须保持同步。
func TestFilterSemanticsSharedWithIncremental(t *testing.T) {
	src := t.TempDir()
	for _, rel := range []string{
		"root.txt",
		"root.log",
		"map.txt",
		"sub/keep.txt",
		"sub/drop.log",
		"sub/deep/nested.txt",
		"cached/data.txt",
		"archive/upper.txt",
		"map/top.txt",
		"map/nested/deep.txt",
		"a/map/inner.txt",
		"a/other.txt",
	} {
		writeTestFile(t, filepath.Join(src, filepath.FromSlash(rel)), rel)
	}

	filters := []config.Filter{
		{Kind: config.FilterKindInclude, Pattern: `\.(txt|log)$`},
		{Kind: config.FilterKindExclude, Pattern: `^cached/`},
		{Kind: config.FilterKindExclude, Pattern: `drop\.log$`},
		{Kind: config.FilterKindExcludeDir, Pattern: `^map$`},
	}
	want := []string{
		"a/map/inner.txt",
		"a/other.txt",
		"archive/upper.txt",
		"map.txt",
		"root.log",
		"root.txt",
		"sub/deep/nested.txt",
		"sub/keep.txt",
	}

	tgt := t.TempDir()
	task := testTask(src, tgt)
	task.Filters = filters

	result, err := newTestEngine().Run(context.Background(), task)
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	entries := readZip(t, result.OutputPath)
	assertEntryNames(t, entries, want)
	if result.Files != int64(len(want)) {
		t.Fatalf("Files = %d, want %d", result.Files, len(want))
	}
}
