package scan

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"autobackup/internal/config"
)

// TestFilterSemanticsSharedWithFull 使用与全量备份
// （internal/backup/full/filter_shared_test.go）完全相同的目录树和规则，断言
// 增量扫描的文件集合与全量 zip 的文件集合一致，并确认 exclude_dir 只剪枝
// 目录、文件规则只作用于文件。两处 fixture、规则与期望必须保持同步。
func TestFilterSemanticsSharedWithFull(t *testing.T) {
	root := t.TempDir()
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
		scanWriteFile(t, filepath.Join(root, filepath.FromSlash(rel)), rel)
	}

	entries, warnings, err := Scan(context.Background(), Options{
		SourcePath: root,
		Filters: []config.Filter{
			{Kind: config.FilterKindInclude, Pattern: `\.(txt|log)$`},
			{Kind: config.FilterKindExclude, Pattern: `^cached/`},
			{Kind: config.FilterKindExclude, Pattern: `drop\.log$`},
			{Kind: config.FilterKindExcludeDir, Pattern: `^map$`},
		},
	})
	if err != nil {
		t.Fatalf("Scan 失败: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("不应有 warning: %v", warnings)
	}

	// 目录始终记录（include/exclude 只作用于文件）；根层 map 整棵子树不产生条目。
	scanAssertPaths(t, entries, []string{
		"a",
		"a/map",
		"a/map/inner.txt",
		"a/other.txt",
		"archive",
		"archive/upper.txt",
		"cached",
		"map.txt",
		"root.log",
		"root.txt",
		"sub",
		"sub/deep",
		"sub/deep/nested.txt",
		"sub/keep.txt",
	})

	// 文件集合必须与全量 zip 的条目一致。
	wantFiles := []string{
		"a/map/inner.txt",
		"a/other.txt",
		"archive/upper.txt",
		"map.txt",
		"root.log",
		"root.txt",
		"sub/deep/nested.txt",
		"sub/keep.txt",
	}
	var gotFiles []string
	for _, entry := range entries {
		if entry.Meta.Type == "file" {
			gotFiles = append(gotFiles, entry.Path)
		}
	}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Fatalf("文件集合 = %v, want %v", gotFiles, wantFiles)
	}
}
