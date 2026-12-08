package chunk

import (
	"bytes"
	"encoding/base64"
	"testing"

	"autobackup/internal/backup/incr/core"
)

func TestBuildBlockLists(t *testing.T) {
	cases := []struct {
		name      string
		blocks    int
		blocksize int64
		wantSizes []int
	}{
		{"3 块 blocksize=64", 3, 64, []int{64, 32}},
		{"4 块 blocksize=64", 4, 64, []int{64, 64}},
		{"2 块 blocksize=64 生成单个 blocklist", 2, 64, []int{64}},
		{"2 块 blocksize=128 生成单个 blocklist", 2, 128, []int{64}},
		{"4 块 blocksize=32 每块一个哈希", 4, 32, []int{32, 32, 32, 32}},
		{"2 块 blocksize=16 切分 16 字节", 2, 16, []int{16, 16, 16, 16}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payloads := make([][]byte, tc.blocks)
			for i := range payloads {
				payloads[i] = chunkPattern(64 + i)
			}
			// 用真实块哈希喂给 BuildBlockLists，保证内容来自实际哈希流。
			refs := chunkRefs(payloads...)
			lists, err := BuildBlockLists(refs, tc.blocksize)
			if err != nil {
				t.Fatalf("BuildBlockLists: %v", err)
			}
			if len(lists) != len(tc.wantSizes) {
				t.Fatalf("blocklist 数量 = %d，期望 %d", len(lists), len(tc.wantSizes))
			}

			raw := chunkRawHashes(t, refs)
			off := 0
			for i, lb := range lists {
				wantSize := tc.wantSizes[i]
				if len(lb.Data) != wantSize {
					t.Fatalf("第 %d 个 blocklist 长度 = %d，期望 %d", i, len(lb.Data), wantSize)
				}
				if lb.Ref.Size != int64(wantSize) {
					t.Fatalf("第 %d 个 blocklist Ref.Size = %d，期望 %d", i, lb.Ref.Size, wantSize)
				}
				if lb.Ref.Hash != core.HashBase64(lb.Data) {
					t.Fatalf("第 %d 个 blocklist 哈希不匹配", i)
				}
				if !bytes.Equal(lb.Data, raw[off:off+wantSize]) {
					t.Fatalf("第 %d 个 blocklist 内容不正确", i)
				}
				off += wantSize
			}
			if off != len(raw) {
				t.Fatalf("blocklist 覆盖长度 = %d，期望 %d", off, len(raw))
			}
		})
	}
}

func TestBuildBlockListsSingleOrEmpty(t *testing.T) {
	lists, err := BuildBlockLists(nil, 64)
	if err != nil {
		t.Fatalf("BuildBlockLists(nil): %v", err)
	}
	if lists != nil {
		t.Fatalf("空输入应返回 nil，实际 %d 个", len(lists))
	}

	one := chunkRefs(chunkPattern(10))
	lists, err = BuildBlockLists(one, 64)
	if err != nil {
		t.Fatalf("BuildBlockLists(单块): %v", err)
	}
	if lists != nil {
		t.Fatalf("单块输入应返回 nil，实际 %d 个", len(lists))
	}
}

func TestBuildBlockListsInvalid(t *testing.T) {
	refs := chunkRefs(chunkPattern(10), chunkPattern(20))

	for _, blocksize := range []int64{0, -1, -64} {
		if _, err := BuildBlockLists(refs, blocksize); err == nil {
			t.Fatalf("blocksize=%d 应返回错误", blocksize)
		}
	}

	badBase64 := []core.BlockRef{
		{Hash: "not-base64!!", Size: int64(chunkHashSize)},
		refs[0],
	}
	if _, err := BuildBlockLists(badBase64, 64); err == nil {
		t.Fatalf("非法 base64 哈希应返回错误")
	}

	shortHash := base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	badLength := []core.BlockRef{
		{Hash: shortHash, Size: 16},
		refs[0],
	}
	if _, err := BuildBlockLists(badLength, 64); err == nil {
		t.Fatalf("长度不为 32 字节的哈希应返回错误")
	}
}
