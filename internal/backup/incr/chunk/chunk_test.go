package chunk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"autobackup/internal/backup/incr/core"
)

// chunkPattern 返回一段可重复生成、彼此不同的测试数据。
func chunkPattern(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*31 + 7)
	}
	return data
}

// chunkWriteFile 把 data 写入 t.TempDir 下的文件并返回完整路径。
func chunkWriteFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	return path
}

// chunkRefs 根据数据内容构造等价的块引用列表。
func chunkRefs(payloads ...[]byte) []core.BlockRef {
	refs := make([]core.BlockRef, len(payloads))
	for i, p := range payloads {
		refs[i] = core.BlockRef{Hash: core.HashBase64(p), Size: int64(len(p))}
	}
	return refs
}

// chunkRawHashes 把块哈希解码后按顺序拼接，作为 blocklist 的期望内容。
func chunkRawHashes(t *testing.T, blocks []core.BlockRef) []byte {
	t.Helper()
	raw := make([]byte, 0, len(blocks)*chunkHashSize)
	for i, b := range blocks {
		sum, err := base64.RawURLEncoding.DecodeString(b.Hash)
		if err != nil {
			t.Fatalf("第 %d 个块哈希解码失败: %v", i, err)
		}
		if len(sum) != chunkHashSize {
			t.Fatalf("第 %d 个块哈希长度 = %d，期望 %d", i, len(sum), chunkHashSize)
		}
		raw = append(raw, sum...)
	}
	return raw
}

// chunkAssertBlockLists 校验 blocklist 的数量、边界、内容与哈希。
func chunkAssertBlockLists(t *testing.T, content core.FileContent, wantSizes []int) {
	t.Helper()
	if len(wantSizes) == 0 {
		if content.BlockLists != nil {
			t.Fatalf("BlockLists 应为 nil，实际 %d 个", len(content.BlockLists))
		}
		return
	}
	if len(content.BlockLists) != len(wantSizes) {
		t.Fatalf("BlockLists 数量 = %d，期望 %d", len(content.BlockLists), len(wantSizes))
	}
	raw := chunkRawHashes(t, content.Blocks)
	off := 0
	for i, lb := range content.BlockLists {
		wantSize := wantSizes[i]
		if len(lb.Data) != wantSize {
			t.Fatalf("第 %d 个 blocklist 块长度 = %d，期望 %d", i, len(lb.Data), wantSize)
		}
		if lb.Ref.Size != int64(wantSize) {
			t.Fatalf("第 %d 个 blocklist 块 Ref.Size = %d，期望 %d", i, lb.Ref.Size, wantSize)
		}
		if lb.Ref.Hash != core.HashBase64(lb.Data) {
			t.Fatalf("第 %d 个 blocklist 块哈希不匹配", i)
		}
		if off+wantSize > len(raw) {
			t.Fatalf("第 %d 个 blocklist 块越界: off=%d size=%d raw=%d", i, off, wantSize, len(raw))
		}
		if !bytes.Equal(lb.Data, raw[off:off+wantSize]) {
			t.Fatalf("第 %d 个 blocklist 块内容与数据块哈希流不一致", i)
		}
		off += wantSize
	}
	if off != len(raw) {
		t.Fatalf("blocklist 总长度 = %d，期望 %d", off, len(raw))
	}
}

func TestNewChunker(t *testing.T) {
	for _, blocksize := range []int64{0, -1, -1024} {
		if _, err := NewChunker(blocksize); err == nil {
			t.Fatalf("NewChunker(%d) 应返回错误", blocksize)
		}
	}
	c, err := NewChunker(42)
	if err != nil {
		t.Fatalf("NewChunker(42) 返回错误: %v", err)
	}
	if c.Blocksize != 42 {
		t.Fatalf("Blocksize = %d，期望 42", c.Blocksize)
	}
}

func TestChunkerChunkLayout(t *testing.T) {
	const bs = 64
	cases := []struct {
		name       string
		size       int
		wantBlocks []int
		wantLists  []int
	}{
		{"空文件", 0, nil, nil},
		{"1 字节", 1, []int{1}, nil},
		{"blocksize-1", bs - 1, []int{bs - 1}, nil},
		{"恰好 blocksize", bs, []int{bs}, nil},
		{"blocksize+1", bs + 1, []int{bs, 1}, []int{64}},
		{"恰好两块", bs * 2, []int{bs, bs}, []int{64}},
		{"3.5 块", bs*3 + bs/2, []int{bs, bs, bs, bs / 2}, []int{64, 64}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := chunkPattern(tc.size)
			path := chunkWriteFile(t, t.TempDir(), "data.bin", data)
			c, err := NewChunker(bs)
			if err != nil {
				t.Fatalf("NewChunker: %v", err)
			}

			content, err := c.Stream(context.Background(), path, nil)
			if err != nil {
				t.Fatalf("Chunk: %v", err)
			}
			if content.Length != int64(len(data)) {
				t.Fatalf("Length = %d，期望 %d", content.Length, len(data))
			}
			if content.FullHash != core.HashBase64(data) {
				t.Fatalf("FullHash 不匹配: %s", content.FullHash)
			}
			if len(content.Blocks) != len(tc.wantBlocks) {
				t.Fatalf("Blocks 数量 = %d，期望 %d", len(content.Blocks), len(tc.wantBlocks))
			}
			off := 0
			for i, ref := range content.Blocks {
				wantSize := tc.wantBlocks[i]
				if ref.Size != int64(wantSize) {
					t.Fatalf("第 %d 块大小 = %d，期望 %d", i, ref.Size, wantSize)
				}
				want := data[off : off+wantSize]
				if ref.Hash != core.HashBase64(want) {
					t.Fatalf("第 %d 块哈希不匹配", i)
				}
				off += wantSize
			}
			if off != len(data) {
				t.Fatalf("块总长度 = %d，期望 %d", off, len(data))
			}
			chunkAssertBlockLists(t, content, tc.wantLists)
		})
	}
}

func TestChunkerEmptyFile(t *testing.T) {
	// SHA256("") 的 base64url 无填充形式。
	const emptyHash = "47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU"
	path := chunkWriteFile(t, t.TempDir(), "empty.bin", nil)
	c, err := NewChunker(1024)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	content, err := c.Stream(context.Background(), path, nil)
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if content.Length != 0 {
		t.Fatalf("Length = %d，期望 0", content.Length)
	}
	if content.FullHash != emptyHash {
		t.Fatalf("FullHash = %s，期望 %s", content.FullHash, emptyHash)
	}
	if content.FullHash != core.HashBase64(nil) {
		t.Fatalf("FullHash 与 core.HashBase64(nil) 不一致")
	}
	if len(content.Blocks) != 0 {
		t.Fatalf("Blocks 数量 = %d，期望 0", len(content.Blocks))
	}
	if content.BlockLists != nil {
		t.Fatalf("空文件 BlockLists 应为 nil")
	}
}

func TestChunkerSingleBlockBlockListsNil(t *testing.T) {
	path := chunkWriteFile(t, t.TempDir(), "one.bin", chunkPattern(10))
	c, err := NewChunker(10)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}
	content, err := c.Stream(context.Background(), path, nil)
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if len(content.Blocks) != 1 {
		t.Fatalf("Blocks 数量 = %d，期望 1", len(content.Blocks))
	}
	if content.BlockLists != nil {
		t.Fatalf("单块文件 BlockLists 应为 nil")
	}
}

func TestChunkerSmallBlocksize(t *testing.T) {
	const bs = 16
	data := chunkPattern(40) // 16 + 16 + 8
	path := chunkWriteFile(t, t.TempDir(), "small.bin", data)
	c, err := NewChunker(bs)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}
	content, err := c.Stream(context.Background(), path, nil)
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	// 3 个数据块 -> 96 字节原始哈希 -> blocksize=16 时为 6 个 blocklist 块。
	chunkAssertBlockLists(t, content, []int{16, 16, 16, 16, 16, 16})
	if len(content.Blocks) != 3 || content.Blocks[2].Size != 8 {
		t.Fatalf("数据块切分不符合预期: %+v", content.Blocks)
	}
}

func TestChunkerStreamMatchesChunk(t *testing.T) {
	const bs = 64
	data := chunkPattern(bs*3 + 13)
	path := chunkWriteFile(t, t.TempDir(), "stream.bin", data)
	c, err := NewChunker(bs)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	chunked, err := c.Stream(context.Background(), path, nil)
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}

	var refs []core.BlockRef
	var offset int64
	streamed, err := c.Stream(context.Background(), path, func(ref core.BlockRef, block []byte) error {
		if ref.Size != int64(len(block)) {
			t.Fatalf("回调块大小 = %d，数据长度 = %d", ref.Size, len(block))
		}
		if ref.Hash != core.HashBase64(block) {
			t.Fatalf("回调块哈希与内容不匹配")
		}
		end := offset + int64(len(block))
		if end > int64(len(data)) {
			t.Fatalf("回调数据越界: off=%d end=%d len=%d", offset, end, len(data))
		}
		if !bytes.Equal(block, data[offset:end]) {
			t.Fatalf("回调数据与源文件区间 [%d,%d) 不一致", offset, end)
		}
		refs = append(refs, ref)
		offset = end
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if offset != int64(len(data)) {
		t.Fatalf("回调总字节数 = %d，期望 %d", offset, len(data))
	}
	if !reflect.DeepEqual(refs, chunked.Blocks) {
		t.Fatalf("Stream 回调块序列与 Chunk 不一致")
	}
	if !reflect.DeepEqual(streamed, chunked) {
		t.Fatalf("Stream 结果与 Chunk 不一致:\n stream=%+v\n chunk=%+v", streamed, chunked)
	}
}

func TestChunkerStreamCallbackError(t *testing.T) {
	sentinel := errors.New("写入 dblock 失败")
	path := chunkWriteFile(t, t.TempDir(), "callback.bin", chunkPattern(64*4))
	c, err := NewChunker(64)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	calls := 0
	_, err = c.Stream(context.Background(), path, func(core.BlockRef, []byte) error {
		calls++
		return sentinel
	})
	if err != sentinel {
		t.Fatalf("回调错误应原样返回，实际 %v", err)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("errors.Is 无法识别回调错误: %v", err)
	}
	if calls != 1 {
		t.Fatalf("回调调用次数 = %d，期望 1", calls)
	}
}

func TestChunkerContextCanceled(t *testing.T) {
	path := chunkWriteFile(t, t.TempDir(), "cancel.bin", chunkPattern(256))
	c, err := NewChunker(64)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := c.Stream(ctx, path, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Chunk 取消错误 = %v，期望 context.Canceled", err)
	}
	called := false
	if _, err := c.Stream(ctx, path, func(core.BlockRef, []byte) error {
		called = true
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stream 取消错误 = %v，期望 context.Canceled", err)
	}
	if called {
		t.Fatalf("已取消的上下文不应触发回调")
	}
}

func TestChunkerStreamCancelDuringRead(t *testing.T) {
	path := chunkWriteFile(t, t.TempDir(), "midcancel.bin", chunkPattern(64*5))
	c, err := NewChunker(64)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := 0
	_, err = c.Stream(ctx, path, func(core.BlockRef, []byte) error {
		calls++
		if calls == 2 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("中途取消错误 = %v，期望 context.Canceled", err)
	}
	if calls != 2 {
		t.Fatalf("取消后仍继续回调，调用次数 = %d，期望 2", calls)
	}
}

func TestChunkerChunkErrors(t *testing.T) {
	c, err := NewChunker(16)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	missing := filepath.Join(t.TempDir(), "missing.bin")
	_, err = c.Stream(context.Background(), missing, nil)
	if err == nil {
		t.Fatalf("读取不存在的文件应返回错误")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("错误未保留 fs.ErrNotExist: %v", err)
	}
	if !strings.Contains(err.Error(), "打开文件") {
		t.Fatalf("错误信息应包含中文包装: %v", err)
	}

	var zero Chunker
	if _, err := zero.Stream(context.Background(), missing, nil); err == nil {
		t.Fatalf("零值 Chunker 应返回错误")
	}
}

func TestChunkerStreamLargeFile(t *testing.T) {
	const bs = 1 << 20
	size := 9<<20 + 12345
	dir := t.TempDir()
	path := filepath.Join(dir, "large.bin")

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("创建大文件失败: %v", err)
	}
	full := sha256.New()
	w := io.MultiWriter(f, full)
	pattern := chunkPattern(64 << 10)
	for remaining := size; remaining > 0; {
		n := len(pattern)
		if n > remaining {
			n = remaining
		}
		if _, err := w.Write(pattern[:n]); err != nil {
			f.Close()
			t.Fatalf("写入大文件失败: %v", err)
		}
		remaining -= n
	}
	if err := f.Close(); err != nil {
		t.Fatalf("关闭大文件失败: %v", err)
	}
	wantFullHash := base64.RawURLEncoding.EncodeToString(full.Sum(nil))

	c, err := NewChunker(bs)
	if err != nil {
		t.Fatalf("NewChunker: %v", err)
	}

	var total int64
	var blocks int
	content, err := c.Stream(context.Background(), path, func(ref core.BlockRef, block []byte) error {
		if ref.Size != int64(len(block)) {
			t.Fatalf("块大小与数据长度不一致: %d vs %d", ref.Size, len(block))
		}
		if ref.Hash != core.HashBase64(block) {
			t.Fatalf("块哈希与内容不一致")
		}
		total += int64(len(block))
		blocks++
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	wantBlocks := (size + bs - 1) / bs
	if blocks != wantBlocks {
		t.Fatalf("块数量 = %d，期望 %d", blocks, wantBlocks)
	}
	if total != int64(size) {
		t.Fatalf("总字节数 = %d，期望 %d", total, size)
	}
	if content.Length != int64(size) {
		t.Fatalf("Length = %d，期望 %d", content.Length, size)
	}
	if content.FullHash != wantFullHash {
		t.Fatalf("FullHash = %s，期望 %s", content.FullHash, wantFullHash)
	}
	if len(content.Blocks) != wantBlocks {
		t.Fatalf("Blocks 数量 = %d，期望 %d", len(content.Blocks), wantBlocks)
	}
	if len(content.BlockLists) == 0 {
		t.Fatalf("多块大文件应生成 blocklist")
	}
}
