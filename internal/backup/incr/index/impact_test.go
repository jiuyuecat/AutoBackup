package index

import (
	"context"
	"testing"
)

// TestListFilesByVolumeIncludesBlockListReferences 验证坏卷影响文件统计覆盖
// 只被 blocklisthash 引用的块（没有 blocksetentry）。
func TestListFilesByVolumeIncludesBlockListReferences(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	blockVol := &RemoteVolume{Name: "task_b0000000000000000000000000000000.dblock.zip", Type: "blocks", State: "uploaded", CreatedAt: "2026-01-01T00:00:00Z"}
	if err := d.InsertVolume(ctx, blockVol); err != nil {
		t.Fatalf("插入数据卷失败: %v", err)
	}
	listBlock := &Block{Hash: "list-only-hash", Size: 10, VolumeID: blockVol.ID}
	if err := d.InsertBlock(ctx, listBlock); err != nil {
		t.Fatalf("插入块失败: %v", err)
	}

	blockSet := &BlockSet{Length: 100, FullHash: "full-hash"}
	if err := d.InsertBlockSet(ctx, blockSet); err != nil {
		t.Fatalf("插入块序列失败: %v", err)
	}
	if err := d.InsertBlockListHash(ctx, blockSet.ID, 0, listBlock.Hash); err != nil {
		t.Fatalf("插入 blocklisthash 失败: %v", err)
	}

	fileVol := &RemoteVolume{Name: "task_20260101_000000.dlist.zip", Type: "files", State: "uploaded", CreatedAt: "2026-01-01T00:00:00Z"}
	if err := d.InsertVolume(ctx, fileVol); err != nil {
		t.Fatalf("插入清单卷失败: %v", err)
	}
	fileSet := &FileSet{VolumeID: fileVol.ID, Timestamp: "2026-01-01T00:00:00Z", FileCount: 1, TotalSize: 100, IsFull: true}
	if err := d.InsertFileSet(ctx, fileSet); err != nil {
		t.Fatalf("插入版本失败: %v", err)
	}
	lookup := &FileLookup{
		Path: "large.bin", Type: "file", Size: 100, MtimeNS: 1,
		MetaHash: "meta", MetaJSON: "{}", BlocksetID: blockSet.ID,
	}
	if err := d.InsertFileLookup(ctx, lookup); err != nil {
		t.Fatalf("插入文件记录失败: %v", err)
	}
	if err := d.InsertFileSetEntry(ctx, fileSet.ID, lookup.ID); err != nil {
		t.Fatalf("插入版本条目失败: %v", err)
	}

	refs, err := d.ListFilesByVolume(ctx, blockVol.ID)
	if err != nil {
		t.Fatalf("ListFilesByVolume 失败: %v", err)
	}
	if len(refs) != 1 || refs[0].Path != "large.bin" || refs[0].BlockID != listBlock.ID {
		t.Fatalf("ListFilesByVolume = %+v，期望包含 large.bin 与 blocklist 块", refs)
	}

	refs, err = d.ListFilesByBlock(ctx, listBlock.ID)
	if err != nil {
		t.Fatalf("ListFilesByBlock 失败: %v", err)
	}
	if len(refs) != 1 || refs[0].Path != "large.bin" {
		t.Fatalf("ListFilesByBlock = %+v，期望包含 large.bin", refs)
	}
}
