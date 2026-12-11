// Package core 定义增量引擎各子模块共享的数据结构。
//
// 卷格式与索引表结构见 docs/DEVELOPMENT.md 第 6、7.2、9 节。
// volume/、scan/、chunk/、index/ 与 incr 包都依赖本包，避免包循环。
package core

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"

	"autobackup/internal/fsutil"
)

// 卷与清单的固定标识。
const (
	Format        = "autobackup/1"
	HashAlgorithm = "SHA256"
	Compression   = "zip"
)

// Entry 是扫描结果中的一个条目（文件、目录或符号链接）。
// Meta 保存平台元数据；MetaHash 是其规范化 JSON 的哈希，用于变化检测。
// MetaJSON 不随条目常驻：写索引库时由 Meta 现场调用 MetaJSON 重建。
type Entry struct {
	Path     string // 相对路径，'/' 分隔，不含前导分隔符
	Meta     fsutil.Meta
	MetaHash string
}

// BlockRef 是一个块的哈希与原始大小。Hash 为 base64url(SHA256)，无填充。
type BlockRef struct {
	Hash string
	Size int64
}

// BlockListBlock 是 blocklist 流切分后的一个块：Ref 是它的哈希/大小，
// Data 是原始字节（写入 dblock 与 dindex 的 list 条目时使用）。
type BlockListBlock struct {
	Ref  BlockRef
	Data []byte
}

// FileContent 是一次切块的结果。
//
//   - 单块文件（0 < size <= blocksize）：Blocks 一个元素，BlockLists 为空；
//     dlist 使用 blockhash。
//   - 多块文件：Blocks 为全部数据块，BlockLists 为 blocklist 块；
//     dlist 使用 blocklists（blocklist 块哈希列表）。
//   - 空文件：Length=0、FullHash=SHA256(空)、Blocks 为空。
type FileContent struct {
	Length     int64
	FullHash   string
	Blocks     []BlockRef
	BlockLists []BlockListBlock
}

// HashBase64 返回 data 的 SHA256，使用 base64url 无填充编码。
func HashBase64(data []byte) string {
	sum := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// MetaJSON 返回元数据的规范化 JSON 与 meta_hash。
// fsutil.Meta 的字段顺序固定（type,size,mtime_ns,mode,attrs,uid,gid,link_target），
// 平台不支持的字段为 0/空串，因此同一份元数据在两端编码稳定。
func MetaJSON(meta fsutil.Meta) (jsonText, hash string, err error) {
	data, err := json.Marshal(meta)
	if err != nil {
		return "", "", err
	}
	return string(data), HashBase64(data), nil
}
