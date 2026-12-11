// Package chunk 实现增量备份的切块与哈希：按块大小顺序切分文件、
// 计算块哈希与完整文件哈希，并构造 blocklist 流。
//
// 算法见 docs/DEVELOPMENT.md 第 7.3 节。本包不读写卷与索引库，
// 是否已存在相同块由 pipeline 查询索引库决定。
package chunk

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"autobackup/internal/backup/incr/core"
)

// chunkHashSize 是 SHA256 摘要的字节长度，也是 blocklist 流中每个
// 数据块哈希占用的原始字节数。
const chunkHashSize = sha256.Size

// Chunker 按固定块大小顺序切分文件。
//
// 块大小来自任务配置；NewChunker 会校验参数，Stream 还会再次校验字段，
// 避免直接构造出零块大小的 Chunker 后陷入读循环。
type Chunker struct {
	Blocksize int64
	bufs      sync.Pool // 复用 blocksize 大小的读缓冲，避免每个文件重新分配/清零
}

// NewChunker 创建切块器。blocksize 必须大于 0，否则返回错误。
func NewChunker(blocksize int64) (*Chunker, error) {
	if blocksize <= 0 {
		return nil, fmt.Errorf("块大小必须大于 0，当前为 %d", blocksize)
	}
	return &Chunker{Blocksize: blocksize}, nil
}

// getBuf 从池中取一个容量足够当前 blocksize 的缓冲。
func (c *Chunker) getBuf() []byte {
	if value := c.bufs.Get(); value != nil {
		buf, ok := value.([]byte)
		if ok && int64(cap(buf)) >= c.Blocksize {
			return buf[:c.Blocksize]
		}
	}
	return make([]byte, c.Blocksize)
}

// putBuf 把缓冲放回池中；保留完整容量，便于 blocksize 变化后继续复用。
func (c *Chunker) putBuf(buf []byte) {
	c.bufs.Put(buf[:cap(buf)])
}

// Stream 单遍读取文件：每读满一块调用一次 fn(块哈希/大小, 块原始字节)，
// 同时计算完整文件 SHA256，返回块哈希/大小与 blocklist。
//
// fn 可以为 nil，用于只读切块场景；需要块内容时由调用方在 fn 中写入目标。
//
// data 复用同一个内部缓冲，只在本次回调期间有效；fn 不得保存该切片
// 或修改其内容，需要保留时自行复制。
func (c *Chunker) Stream(ctx context.Context, path string, fn func(core.BlockRef, []byte) error) (core.FileContent, error) {
	return c.read(ctx, path, fn)
}

// read 是 Stream 的实际实现。
func (c *Chunker) read(ctx context.Context, path string, fn func(core.BlockRef, []byte) error) (core.FileContent, error) {
	if ctx == nil {
		return core.FileContent{}, errors.New("context 不能为 nil")
	}
	if c == nil || c.Blocksize <= 0 {
		var blocksize int64
		if c != nil {
			blocksize = c.Blocksize
		}
		return core.FileContent{}, fmt.Errorf("块大小必须大于 0，当前为 %d", blocksize)
	}
	if err := ctx.Err(); err != nil {
		return core.FileContent{}, err
	}

	f, err := os.Open(path)
	if err != nil {
		return core.FileContent{}, fmt.Errorf("打开文件 %s 失败: %w", path, err)
	}
	defer f.Close()

	// 单块缓冲 + 读循环：无论文件多大，固定只占一个块大小的内存。缓冲从
	// 池中复用，避免大量小文件反复分配并清零 1 MiB。
	buf := c.getBuf()
	defer c.putBuf(buf)
	full := sha256.New()
	var blocks []core.BlockRef
	var total int64

	for {
		if err := ctx.Err(); err != nil {
			return core.FileContent{}, err
		}

		n, rerr := io.ReadFull(f, buf)
		if n > 0 {
			data := buf[:n]
			// 完整哈希与块哈希都基于原始字节，且在本轮回调前算完，
			// 即使回调修改了 data 也不影响结果。
			full.Write(data)
			ref := core.BlockRef{Hash: core.HashBase64(data), Size: int64(n)}
			blocks = append(blocks, ref)
			total += int64(n)
			if fn != nil {
				if ferr := fn(ref, data); ferr != nil {
					return core.FileContent{}, ferr
				}
			}
		}
		if rerr != nil {
			// 最后一块可以短于块大小，ReadFull 以 ErrUnexpectedEOF 表示。
			if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
				break
			}
			return core.FileContent{}, fmt.Errorf("读取文件 %s 失败: %w", path, rerr)
		}
	}

	content := core.FileContent{
		Length:   total,
		FullHash: base64.RawURLEncoding.EncodeToString(full.Sum(nil)),
	}
	if len(blocks) > 0 {
		content.Blocks = blocks
	}
	if len(blocks) > 1 {
		lists, lerr := BuildBlockLists(blocks, c.Blocksize)
		if lerr != nil {
			return core.FileContent{}, lerr
		}
		content.BlockLists = lists
	}
	return content, nil
}

// BuildBlockLists 把数据块哈希的原始 32 字节按顺序拼接，再按 blocksize
// 切分成 blocklist 块；每段计算 SHA256 并作为 BlockListBlock 返回。
//
// 空输入或只有一个数据块时返回 nil（单块文件不需要 blocklist）。
// 段内容是原始字节的副本，可安全写入 dblock。
func BuildBlockLists(blocks []core.BlockRef, blocksize int64) ([]core.BlockListBlock, error) {
	if blocksize <= 0 {
		return nil, fmt.Errorf("块大小必须大于 0，当前为 %d", blocksize)
	}
	if len(blocks) <= 1 {
		return nil, nil
	}

	raw := make([]byte, 0, len(blocks)*chunkHashSize)
	for i, b := range blocks {
		sum, err := base64.RawURLEncoding.DecodeString(b.Hash)
		if err != nil {
			return nil, fmt.Errorf("第 %d 个块哈希无效: %w", i, err)
		}
		if len(sum) != chunkHashSize {
			return nil, fmt.Errorf("第 %d 个块哈希长度应为 %d 字节，实际 %d 字节", i, chunkHashSize, len(sum))
		}
		raw = append(raw, sum...)
	}

	var lists []core.BlockListBlock
	for off := 0; off < len(raw); {
		take := blocksize
		if remaining := int64(len(raw) - off); take > remaining {
			take = remaining
		}
		// 复制出独立段，避免 blocklist 块持有整条哈希流。
		seg := make([]byte, take)
		copy(seg, raw[off:off+int(take)])
		lists = append(lists, core.BlockListBlock{
			Ref:  core.BlockRef{Hash: core.HashBase64(seg), Size: int64(len(seg))},
			Data: seg,
		})
		off += int(take)
	}
	return lists, nil
}
