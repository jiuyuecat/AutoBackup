package scan

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"

	"autobackup/internal/backup/incr/core"
)

// compareReference 是归并版 Compare 的对拍参考实现：用双 Map + 结尾排序，
// 与重构前的生产实现逐字段一致。只用于测试。
func compareReference(previous []PreviousEntry, current []core.Entry) Changes {
	changes := Changes{
		Added:   []core.Entry{},
		Changed: []core.Entry{},
		Deleted: []PreviousEntry{},
	}
	prevByPath := make(map[string]PreviousEntry, len(previous))
	for _, entry := range previous {
		prevByPath[entry.Path] = entry
	}
	curByPath := make(map[string]core.Entry, len(current))
	for _, entry := range current {
		curByPath[entry.Path] = entry
	}
	for path, cur := range curByPath {
		prev, ok := prevByPath[path]
		if !ok {
			changes.Added = append(changes.Added, cur)
			continue
		}
		if prev.Type != cur.Meta.Type || prev.Size != cur.Meta.Size || prev.MetaHash != cur.MetaHash {
			changes.Changed = append(changes.Changed, cur)
		}
	}
	for path, prev := range prevByPath {
		if _, ok := curByPath[path]; !ok {
			changes.Deleted = append(changes.Deleted, prev)
		}
	}
	sort.Slice(changes.Added, func(i, j int) bool { return changes.Added[i].Path < changes.Added[j].Path })
	sort.Slice(changes.Changed, func(i, j int) bool { return changes.Changed[i].Path < changes.Changed[j].Path })
	sort.Slice(changes.Deleted, func(i, j int) bool { return changes.Deleted[i].Path < changes.Deleted[j].Path })
	return changes
}

// sortCompareInputs 把测试输入按 Path 升序排列，模拟生产前置条件。
func sortCompareInputs(previous []PreviousEntry, current []core.Entry) {
	sort.Slice(previous, func(i, j int) bool { return previous[i].Path < previous[j].Path })
	sort.Slice(current, func(i, j int) bool { return current[i].Path < current[j].Path })
}

// assertChangesEqual 逐字节（逐字段）比较两份 Changes。
func assertChangesEqual(t *testing.T, got, want Changes) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("归并版与参考实现不一致:\n got=%+v\nwant=%+v", got, want)
	}
}

// TestCompareMergeMatchesReferenceRandom 用随机数据对拍归并版与旧 Map 版：
// 覆盖新增/删除/修改/混合、空输入、特殊字符路径。两份输入各自按 Path 排序
// 后传入，满足归并前置条件。
func TestCompareMergeMatchesReferenceRandom(t *testing.T) {
	specialPaths := []string{
		"中文 文件.txt",
		"空格 路径/a b.txt",
		"back\\slash.txt",
		"quote'and\"double.txt",
		"普通/子目录/文件.txt",
	}
	rng := rand.New(rand.NewSource(20261212))

	// 场景一：定向覆盖空输入与全部特殊字符路径。
	scenarios := []struct {
		name     string
		previous []PreviousEntry
		current  []core.Entry
	}{
		{"both-empty", nil, nil},
		{"previous-only", []PreviousEntry{
			scanPrev("中文 文件.txt", "file", 3, "h1", 1),
			scanPrev("back\\slash.txt", "dir", 0, "h2", 2),
		}, nil},
		{"current-only", nil, []core.Entry{
			scanCur("空格 路径/a b.txt", "file", 3, "h3"),
			scanCur("quote'and\"double.txt", "file", 3, "h4"),
		}},
		{"special-paths-mixed",
			[]PreviousEntry{
				scanPrev("中文 文件.txt", "file", 3, "h1", 1),
				scanPrev("back\\slash.txt", "dir", 0, "OLD", 2),
				scanPrev("only-old/删除.txt", "file", 7, "h5", 3),
			},
			[]core.Entry{
				scanCur("中文 文件.txt", "file", 3, "h1"),
				scanCur("back\\slash.txt", "dir", 0, "NEW"),
				scanCur("only-new/新增.txt", "file", 9, "h6"),
			}},
	}
	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			prev, cur := append([]PreviousEntry(nil), tc.previous...), append([]core.Entry(nil), tc.current...)
			sortCompareInputs(prev, cur)
			assertChangesEqual(t, Compare(prev, cur), compareReference(prev, cur))
		})
	}

	// 场景二：随机生成 200 轮。每轮随机决定路径集合（普通+特殊字符）、
	// 类型、大小、hash，保证覆盖新增/删除/修改/混合。
	const allPaths = 40
	pool := make([]string, 0, allPaths+len(specialPaths))
	for i := 0; i < allPaths; i++ {
		pool = append(pool, fmt.Sprintf("dir%02d/file%02d.txt", i%5, i))
	}
	pool = append(pool, specialPaths...)
	types := []string{"file", "dir", "symlink"}

	for round := 0; round < 200; round++ {
		var previous []PreviousEntry
		var current []core.Entry
		for _, path := range pool {
			inPrev, inCur := rng.Intn(3) > 0, rng.Intn(3) > 0
			typ := types[rng.Intn(len(types))]
			size := int64(rng.Intn(100))
			hash := fmt.Sprintf("hash-%d", rng.Intn(4))
			blocksetID := int64(rng.Intn(3))
			if inPrev {
				previous = append(previous, PreviousEntry{
					Path: path, Type: typ, Size: size, MetaHash: hash, BlocksetID: blocksetID,
				})
			}
			if inCur {
				curType, curSize, curHash := typ, size, hash
				// 约 1/3 概率制造元数据变化。
				if rng.Intn(3) == 0 {
					curType = types[rng.Intn(len(types))]
					curSize = int64(rng.Intn(100))
					curHash = fmt.Sprintf("hash-%d", rng.Intn(4))
				}
				current = append(current, scanCur(path, curType, curSize, curHash))
			}
		}
		sortCompareInputs(previous, current)
		got := Compare(previous, current)
		want := compareReference(previous, current)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("第 %d 轮不一致:\n got=%+v\nwant=%+v", round, got, want)
		}
	}
}
