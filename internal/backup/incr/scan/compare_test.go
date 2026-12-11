package scan

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/fsutil"
)

// scanPrev 构造上一版本条目；fileID 参数为历史签名保留，已不参与比较。
func scanPrev(path, typ string, size int64, hash string, fileID int64) PreviousEntry {
	return PreviousEntry{Path: path, Type: typ, Size: size, MetaHash: hash}
}

// scanCur 构造本次扫描条目。
func scanCur(path, typ string, size int64, hash string) core.Entry {
	return core.Entry{
		Path:     path,
		Meta:     fsutil.Meta{Type: typ, Size: size},
		MetaHash: hash,
	}
}

// scanPreviousFromEntries 把扫描结果转换为上一版本条目（FileID 置 0）。
func scanPreviousFromEntries(entries []core.Entry) []PreviousEntry {
	out := make([]PreviousEntry, len(entries))
	for i, entry := range entries {
		out[i] = PreviousEntry{
			Path:     entry.Path,
			Type:     entry.Meta.Type,
			Size:     entry.Meta.Size,
			MetaHash: entry.MetaHash,
		}
	}
	return out
}

// scanPrevPaths 提取上一版本条目的路径。
func scanPrevPaths(entries []PreviousEntry) []string {
	paths := make([]string, len(entries))
	for i, entry := range entries {
		paths[i] = entry.Path
	}
	return paths
}

func TestCompareUnchanged(t *testing.T) {
	previous := []PreviousEntry{
		scanPrev("a/file.txt", "file", 3, "hash-file", 2),
		scanPrev("a", "dir", 0, "hash-dir", 1),
	}
	current := []core.Entry{
		scanCur("a", "dir", 0, "hash-dir"),
		scanCur("a/file.txt", "file", 3, "hash-file"),
	}
	sortCompareInputs(previous, current)

	changes := Compare(previous, current)
	if len(changes.Added) != 0 || len(changes.Changed) != 0 || len(changes.Deleted) != 0 {
		t.Fatalf("未变化时差异应为空: %+v", changes)
	}
	if changes.Added == nil || changes.Changed == nil || changes.Deleted == nil {
		t.Fatalf("返回切片不应为 nil: %+v", changes)
	}
}

func TestCompareChanged(t *testing.T) {
	cases := []struct {
		name string
		prev PreviousEntry
		cur  core.Entry
	}{
		{
			name: "大小变化",
			prev: scanPrev("x", "file", 3, "same-hash", 1),
			cur:  scanCur("x", "file", 4, "same-hash"),
		},
		{
			name: "meta_hash 变化",
			prev: scanPrev("x", "file", 3, "hash-old", 1),
			cur:  scanCur("x", "file", 3, "hash-new"),
		},
		{
			name: "类型变化",
			prev: scanPrev("x", "file", 3, "hash", 1),
			cur:  scanCur("x", "dir", 0, "hash"),
		},
		{
			name: "目录元数据变化",
			prev: scanPrev("x", "dir", 0, "hash-old", 1),
			cur:  scanCur("x", "dir", 0, "hash-new"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changes := Compare([]PreviousEntry{tc.prev}, []core.Entry{tc.cur})
			if len(changes.Changed) != 1 || changes.Changed[0].Path != "x" {
				t.Fatalf("Changed = %v, want [x]", scanEntryPaths(changes.Changed))
			}
			if len(changes.Added) != 0 || len(changes.Deleted) != 0 {
				t.Fatalf("不应有 Added/Deleted: %+v", changes)
			}
			if changes.Changed[0].MetaHash != tc.cur.MetaHash {
				t.Fatalf("Changed 应返回本次扫描条目")
			}
		})
	}
}

func TestCompareAddedDeletedAndSorting(t *testing.T) {
	previous := []PreviousEntry{
		scanPrev("z", "file", 1, "hz", 10),
		scanPrev("a", "file", 1, "ha", 11),
		scanPrev("c", "file", 1, "hc-old", 12),
		scanPrev("d", "dir", 0, "hd-old", 13),
		scanPrev("u", "file", 1, "hu", 14),
	}
	current := []core.Entry{
		scanCur("y", "file", 1, "hy"),
		scanCur("b", "file", 1, "hb"),
		scanCur("c", "file", 1, "hc-new"),
		scanCur("d", "dir", 0, "hd-new"),
		scanCur("u", "file", 1, "hu"),
	}
	sortCompareInputs(previous, current)

	changes := Compare(previous, current)
	if got := scanEntryPaths(changes.Added); !slices.Equal(got, []string{"b", "y"}) {
		t.Fatalf("Added = %v, want [b y]", got)
	}
	if got := scanEntryPaths(changes.Changed); !slices.Equal(got, []string{"c", "d"}) {
		t.Fatalf("Changed = %v, want [c d]", got)
	}
	if got := scanPrevPaths(changes.Deleted); !slices.Equal(got, []string{"a", "z"}) {
		t.Fatalf("Deleted = %v, want [a z]", got)
	}
}

func TestCompareDoesNotModifyInputs(t *testing.T) {
	previous := []PreviousEntry{
		scanPrev("z", "file", 1, "hz", 1),
		scanPrev("a", "dir", 0, "ha", 2),
	}
	current := []core.Entry{
		scanCur("y", "file", 1, "hy"),
		scanCur("b", "file", 1, "hb"),
	}
	prevCopy := slices.Clone(previous)
	curCopy := slices.Clone(current)

	Compare(previous, current)

	if !reflect.DeepEqual(previous, prevCopy) {
		t.Fatalf("Compare 修改了 previous: %+v, want %+v", previous, prevCopy)
	}
	if !reflect.DeepEqual(current, curCopy) {
		t.Fatalf("Compare 修改了 current: %+v, want %+v", current, curCopy)
	}
}

// TestCompareDetectsMtimeAndDirChange 用真实文件系统验证 mtime 变化会通过
// meta_hash 被识别为 Changed，目录 mtime 同理。
func TestCompareDetectsMtimeAndDirChange(t *testing.T) {
	root := t.TempDir()
	filePath := filepath.Join(root, "data.txt")
	dirPath := filepath.Join(root, "dir")
	scanWriteFile(t, filePath, "same content")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}

	first, warnings, err := Scan(context.Background(), Options{SourcePath: root})
	if err != nil {
		t.Fatalf("首次 Scan 失败: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("首次扫描不应有 warning: %v", warnings)
	}
	previous := scanPreviousFromEntries(first)

	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.Local)
	if err := os.Chtimes(filePath, old, old); err != nil {
		t.Fatalf("修改文件 mtime 失败: %v", err)
	}
	newer := old.Add(2 * time.Hour)
	if err := os.Chtimes(dirPath, newer, newer); err != nil {
		t.Fatalf("修改目录 mtime 失败: %v", err)
	}

	second, warnings, err := Scan(context.Background(), Options{SourcePath: root})
	if err != nil {
		t.Fatalf("二次 Scan 失败: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("二次扫描不应有 warning: %v", warnings)
	}

	changes := Compare(previous, second)
	if got := scanEntryPaths(changes.Changed); !slices.Equal(got, []string{"data.txt", "dir"}) {
		t.Fatalf("Changed = %v, want [data.txt dir]", got)
	}
	if len(changes.Added) != 0 || len(changes.Deleted) != 0 {
		t.Fatalf("不应有 Added/Deleted: %+v", changes)
	}
}
