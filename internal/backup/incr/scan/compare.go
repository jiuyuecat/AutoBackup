package scan

import (
	"sort"

	"autobackup/internal/backup/incr/core"
)

// PreviousEntry 是上一版本（fileset）中的一个条目，由索引库读出。
// FileID 是 filelookup 主键，未变化条目可复用该 id；Compare 不修改它。
type PreviousEntry struct {
	Path     string
	Type     string // file | dir | symlink
	Size     int64
	MetaHash string
	FileID   int64
}

// Changes 是前后两个版本的差异，三个切片均按 Path 升序排列。
type Changes struct {
	Added   []core.Entry
	Changed []core.Entry
	Deleted []PreviousEntry
}

// Compare 对比上一版本与本次扫描结果。
//
// 以 Path 为键；Type、Size、MetaHash 全部相同视为未变化，不返回。
// Changed 返回本次扫描的条目（新元数据），由调用方写入新版本。
// 目录的 mtime/mode 变化也会导致 MetaHash 变化，从而被识别为 Changed。
// 输入切片不会被修改。
func Compare(previous []PreviousEntry, current []core.Entry) Changes {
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
