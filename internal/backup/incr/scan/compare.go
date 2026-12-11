package scan

import (
	"autobackup/internal/backup/incr/core"
)

// PreviousEntry 是上一版本（fileset）中的一个条目，由索引库读出。
type PreviousEntry struct {
	Path     string
	Type     string // file | dir | symlink
	Size     int64
	MetaHash string

	// BlocksetID 是上一版本记录的内容块序列 ID，供新版本 dlist 生成时按
	// (path, type, blockset_id, meta_hash) 批量回查完整 filelookup。它不参与
	// 变化检测；0 表示空文件/目录/符号链接（与数据库 NULL 等价）。
	BlocksetID int64
}

// Changes 是前后两个版本的差异，三个切片均按 Path 升序排列。
type Changes struct {
	Added   []core.Entry
	Changed []core.Entry
	Deleted []PreviousEntry
}

// Compare 对比上一版本与本次扫描结果。
//
// 前置条件：previous 与 current 必须各自按 Path 升序排列，且路径唯一。
// previous 来自 ListFileLookupsByFileSet 的 ORDER BY path；current 来自
// Scan（内部已按 Path 排序）。调用方若手工构造输入，须先排序。
//
// 实现为双指针线性归并：两个有序序列各扫一遍，路径相同比元数据、只在旧=
// Deleted、只在新=Added。与旧的双 Map 实现相比，不额外持有两份 map，输出
// 天然按 Path 有序，也省掉结尾的 sort。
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

	i, j := 0, 0
	for i < len(previous) && j < len(current) {
		prev, cur := previous[i], current[j]
		switch {
		case prev.Path < cur.Path:
			changes.Deleted = append(changes.Deleted, prev)
			i++
		case prev.Path > cur.Path:
			changes.Added = append(changes.Added, cur)
			j++
		default:
			if prev.Type != cur.Meta.Type || prev.Size != cur.Meta.Size || prev.MetaHash != cur.MetaHash {
				changes.Changed = append(changes.Changed, cur)
			}
			i++
			j++
		}
	}
	for ; i < len(previous); i++ {
		changes.Deleted = append(changes.Deleted, previous[i])
	}
	for ; j < len(current); j++ {
		changes.Added = append(changes.Added, current[j])
	}

	return changes
}
