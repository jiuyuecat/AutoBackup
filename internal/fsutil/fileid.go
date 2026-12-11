package fsutil

// FileKey 是文件系统内的稳定文件标识，由 FileID(path) 返回，用于检测同一
// 真实文件/目录被重复遍历。
//
// Linux 为 (st_dev, st_ino)；Windows 为卷序列号 + 文件索引。不同平台或文件
// 系统可能复用 ID，但仅在单次遍历的生命周期内用于 visited 集合。
type FileKey struct {
	Volume uint64
	Index  uint64
}
