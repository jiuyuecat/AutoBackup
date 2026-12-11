package index

// 本文件的类型与 docs/DEVELOPMENT.md 第 6 节的表一一对应。
//
// 约定：
//   - BlocksetID 为 0 表示数据库中的 NULL（目录、符号链接、空文件）；
//     读写时统一转换，调用方无需关心 NULL。
//   - 时间字段是原始字符串（UTC RFC3339），本包只做存取，不做解析或转换。
//   - 哈希字符串是 base64url(SHA256) 无填充编码，本包不校验格式。

// RemoteVolume 是远程卷记录（dblock/dindex/dlist）。
type RemoteVolume struct {
	ID        int64
	Name      string
	Type      string
	Hash      string
	State     string
	CreatedAt string
	Size      int64
}

// FileSet 是一个备份版本（完整快照）。
type FileSet struct {
	ID        int64
	VolumeID  int64
	Timestamp string
	FileCount int64
	TotalSize int64
	IsFull    bool
	SourceOS  string
}

// FileLookup 是一个文件的路径与内容/元数据指纹。
type FileLookup struct {
	ID         int64
	Path       string
	Type       string
	Size       int64
	MtimeNS    int64
	MetaHash   string
	MetaJSON   string
	BlocksetID int64
	LinkTarget string
}

// Key 返回 FileLookup 的唯一键，供批量查询结果建内存 map 使用。
// BlocksetID=0 与数据库 NULL 等价，key 中统一用 0 表示。
func (f FileLookup) Key() FileLookupKey {
	return FileLookupKey{
		Path: f.Path, Type: f.Type, BlocksetID: f.BlocksetID, MetaHash: f.MetaHash,
	}
}

// FileLookupKey 是 filelookup 的唯一键，与 ux_filelookup 的
// (path, type, ifnull(blockset_id,0), meta_hash) 一一对应。
type FileLookupKey struct {
	Path       string
	Type       string
	BlocksetID int64
	MetaHash   string
}

// BlockSet 是文件内容的块序列（按 full_hash + length 去重）。
type BlockSet struct {
	ID       int64
	Length   int64
	FullHash string
}

// Key 返回 BlockSet 的唯一键，供批量查询结果建内存 map 使用。
func (b BlockSet) Key() BlockSetKey {
	return BlockSetKey{FullHash: b.FullHash, Length: b.Length}
}

// BlockSetKey 是 blockset 的唯一键 (full_hash, length)。
type BlockSetKey struct {
	FullHash string
	Length   int64
}

// BlockSetEntry 是 blockset 中第 idx 个数据块。
type BlockSetEntry struct {
	BlockSetID int64
	Idx        int
	BlockID    int64
}

// Block 是一个数据块或 blocklist 块的索引记录。
type Block struct {
	ID       int64
	Hash     string
	Size     int64
	VolumeID int64
}

// BlockListHash 记录文件 blockset 与 blocklist 块的顺序关系。
type BlockListHash struct {
	BlockSetID int64
	Idx        int
	Hash       string
}

// BlockSetContent 是一个块序列的完整只读快照，供批量重建文件清单使用。
//
// ListHashes 按 idx 升序；Entries 按 idx 升序，空块序列没有 Entries。
// 同时加载两者是为了与 GetBlockSet/ListBlockListHashes/ListBlockSetEntries
// 的单条读取语义保持一致。
type BlockSetContent struct {
	BlockSet   BlockSet
	ListHashes []string
	Entries    []BlockSetBlock
}

// BlockSetBlock 是块序列中的一个数据块及其完整块记录。
type BlockSetBlock struct {
	Idx   int
	Block Block
}

// DeletedBlock 记录已从 block 表移除、仍存在于旧卷中的块。
type DeletedBlock struct {
	Hash     string
	Size     int64
	VolumeID int64
}

// IndexBlockLink 记录 dindex 卷覆盖的 dblock 卷。
type IndexBlockLink struct {
	IndexVolumeID int64
	BlockVolumeID int64
}
