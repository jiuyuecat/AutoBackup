package index

import (
	"context"
	"errors"
	"testing"
)

// 本文件覆盖 P4 新增的 retention/compact 查询与删除辅助。

func TestRetentionCountsAndOrphans(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	dlist := insertTestVolume(t, db, "task_20261208_000000.dlist.zip", "files")
	blocksVol := insertTestVolume(t, db, "task_b1.dblock.zip", "blocks")

	fs := insertTestFileSet(t, db, dlist.ID, "2026-12-08T00:00:00Z")
	bs := &BlockSet{Length: 4, FullHash: "full-hash"}
	if err := db.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("插入块序列失败: %v", err)
	}
	block := insertTestBlock(t, db, "block-hash", 4, blocksVol.ID)
	if err := db.InsertBlockSetEntry(ctx, bs.ID, 0, block.ID); err != nil {
		t.Fatalf("插入块序列条目失败: %v", err)
	}
	if err := db.InsertBlockListHash(ctx, bs.ID, 0, "list-hash"); err != nil {
		t.Fatalf("插入 blocklist 哈希失败: %v", err)
	}
	file := insertTestFile(t, db, "a.txt", "file", bs.ID, "meta-1")
	if err := db.InsertFileSetEntry(ctx, fs.ID, file.ID); err != nil {
		t.Fatalf("插入版本条目失败: %v", err)
	}

	// 一个完全无引用的块序列，以及一个没有任何版本引用的目录条目。
	orphanSet := &BlockSet{Length: 2, FullHash: "orphan-hash"}
	if err := db.InsertBlockSet(ctx, orphanSet); err != nil {
		t.Fatalf("插入孤儿块序列失败: %v", err)
	}
	orphanFile := insertTestFile(t, db, "orphan-dir", "dir", 0, "meta-2")

	if got, err := db.CountFileLookupRefs(ctx, file.ID); err != nil || got != 1 {
		t.Fatalf("CountFileLookupRefs = %d, %v；期望 1", got, err)
	}
	if got, err := db.CountFileLookupRefs(ctx, orphanFile.ID); err != nil || got != 0 {
		t.Fatalf("孤儿文件引用数 = %d, %v；期望 0", got, err)
	}
	if got, err := db.CountBlockSetRefs(ctx, bs.ID); err != nil || got != 1 {
		t.Fatalf("CountBlockSetRefs = %d, %v；期望 1", got, err)
	}
	if got, err := db.CountBlockRefs(ctx, block.ID); err != nil || got != 1 {
		t.Fatalf("CountBlockRefs = %d, %v；期望 1", got, err)
	}
	if got, err := db.CountBlockListHashRefs(ctx, "list-hash"); err != nil || got != 1 {
		t.Fatalf("CountBlockListHashRefs = %d, %v；期望 1", got, err)
	}
	if got, err := db.CountFileSetRefsByVolume(ctx, dlist.ID); err != nil || got != 1 {
		t.Fatalf("CountFileSetRefsByVolume = %d, %v；期望 1", got, err)
	}

	orphanFiles, err := db.ListOrphanFileLookups(ctx)
	if err != nil {
		t.Fatalf("ListOrphanFileLookups: %v", err)
	}
	if len(orphanFiles) != 1 || orphanFiles[0].ID != orphanFile.ID {
		t.Fatalf("孤儿文件 = %+v，期望仅 %d", orphanFiles, orphanFile.ID)
	}
	orphanSets, err := db.ListOrphanBlockSets(ctx)
	if err != nil {
		t.Fatalf("ListOrphanBlockSets: %v", err)
	}
	if len(orphanSets) != 1 || orphanSets[0].ID != orphanSet.ID {
		t.Fatalf("孤儿块序列 = %+v，期望仅 %d", orphanSets, orphanSet.ID)
	}
	if removed, err := db.DeleteOrphanBlockSets(ctx); err != nil || removed != 1 {
		t.Fatalf("DeleteOrphanBlockSets = %d, %v；期望 1", removed, err)
	}
	if _, err := db.GetBlockSet(ctx, orphanSet.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("孤儿块序列删除后仍可读取，err = %v", err)
	}

	if err := db.DeleteFileLookup(ctx, orphanFile.ID); err != nil {
		t.Fatalf("DeleteFileLookup: %v", err)
	}
	if err := db.DeleteFileLookup(ctx, orphanFile.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除应返回 ErrNotFound，实际 %v", err)
	}
	if err := db.DeleteFileSetEntry(ctx, fs.ID, file.ID); err != nil {
		t.Fatalf("DeleteFileSetEntry: %v", err)
	}
	if err := db.DeleteFileSetEntry(ctx, fs.ID, file.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除版本条目应返回 ErrNotFound，实际 %v", err)
	}
	if err := db.DeleteBlockSetEntry(ctx, bs.ID, 0); err != nil {
		t.Fatalf("DeleteBlockSetEntry: %v", err)
	}
	if err := db.DeleteBlockSetEntry(ctx, bs.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除块序列条目应返回 ErrNotFound，实际 %v", err)
	}
	if err := db.DeleteBlockListHash(ctx, bs.ID, 0); err != nil {
		t.Fatalf("DeleteBlockListHash: %v", err)
	}
	if err := db.DeleteBlockListHash(ctx, bs.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除 blocklist 应返回 ErrNotFound，实际 %v", err)
	}
}

func TestReferencedAndUnreferencedBlocksByVolume(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	vol1 := insertTestVolume(t, db, "task_b1.dblock.zip", "blocks")
	vol2 := insertTestVolume(t, db, "task_b2.dblock.zip", "blocks")

	bs := &BlockSet{Length: 8, FullHash: "hash-1"}
	if err := db.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("插入块序列失败: %v", err)
	}
	live := insertTestBlock(t, db, "live", 4, vol1.ID)
	dead := insertTestBlock(t, db, "dead", 4, vol1.ID)
	listBlock := insertTestBlock(t, db, "list-block", 4, vol2.ID)
	other := insertTestBlock(t, db, "other", 4, vol2.ID)
	if err := db.InsertBlockSetEntry(ctx, bs.ID, 0, live.ID); err != nil {
		t.Fatalf("插入块序列条目失败: %v", err)
	}
	// blocklisthash 按哈希引用 vol2 的块，无需 blocksetentry。
	if err := db.InsertBlockListHash(ctx, bs.ID, 0, listBlock.Hash); err != nil {
		t.Fatalf("插入 blocklist 哈希失败: %v", err)
	}

	ids, err := db.ListReferencedBlockIDs(ctx)
	if err != nil {
		t.Fatalf("ListReferencedBlockIDs: %v", err)
	}
	if len(ids) != 1 || ids[0] != live.ID {
		t.Fatalf("被引用块 ID = %v，期望 [%d]", ids, live.ID)
	}

	ref1, err := db.ListReferencedBlocksByVolume(ctx, vol1.ID)
	if err != nil {
		t.Fatalf("ListReferencedBlocksByVolume(v1): %v", err)
	}
	if len(ref1) != 1 || ref1[0].ID != live.ID {
		t.Fatalf("卷 1 引用块 = %+v，期望仅 %d", ref1, live.ID)
	}
	unref1, err := db.ListUnreferencedBlocksByVolume(ctx, vol1.ID)
	if err != nil {
		t.Fatalf("ListUnreferencedBlocksByVolume(v1): %v", err)
	}
	if len(unref1) != 1 || unref1[0].ID != dead.ID {
		t.Fatalf("卷 1 未引用块 = %+v，期望仅 %d", unref1, dead.ID)
	}

	ref2, err := db.ListReferencedBlocksByVolume(ctx, vol2.ID)
	if err != nil {
		t.Fatalf("ListReferencedBlocksByVolume(v2): %v", err)
	}
	if len(ref2) != 1 || ref2[0].ID != listBlock.ID {
		t.Fatalf("卷 2 引用块 = %+v，期望仅 %d（blocklist 引用）", ref2, listBlock.ID)
	}
	unref2, err := db.ListUnreferencedBlocksByVolume(ctx, vol2.ID)
	if err != nil {
		t.Fatalf("ListUnreferencedBlocksByVolume(v2): %v", err)
	}
	if len(unref2) != 1 || unref2[0].ID != other.ID {
		t.Fatalf("卷 2 未引用块 = %+v，期望仅 %d", unref2, other.ID)
	}
}

func TestInsertDeletedBlockIgnoreIsIdempotent(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	vol := insertTestVolume(t, db, "task_b1.dblock.zip", "blocks")

	first := &DeletedBlock{Hash: "h", Size: 4, VolumeID: vol.ID}
	if err := db.InsertDeletedBlockIgnore(ctx, first); err != nil {
		t.Fatalf("首次写入失败: %v", err)
	}
	second := &DeletedBlock{Hash: "h", Size: 4, VolumeID: vol.ID}
	if err := db.InsertDeletedBlockIgnore(ctx, second); err != nil {
		t.Fatalf("重复写入应忽略，实际 %v", err)
	}
	rows, err := db.ListDeletedBlocksByVolume(ctx, vol.ID)
	if err != nil {
		t.Fatalf("ListDeletedBlocksByVolume: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("deletedblock 行数 = %d，期望 1", len(rows))
	}
	if removed, err := db.DeleteDeletedBlocksByVolume(ctx, vol.ID); err != nil || removed != 1 {
		t.Fatalf("DeleteDeletedBlocksByVolume = %d, %v；期望 1", removed, err)
	}
}

func TestDeleteBlocksByVolumeAndIndexLinks(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	blockVol := insertTestVolume(t, db, "task_b1.dblock.zip", "blocks")
	indexVol := insertTestVolume(t, db, "task_i1.dindex.zip", "index")
	otherIndex := insertTestVolume(t, db, "task_i2.dindex.zip", "index")
	if err := db.InsertIndexBlockLink(ctx, indexVol.ID, blockVol.ID); err != nil {
		t.Fatalf("插入关联失败: %v", err)
	}
	if err := db.InsertIndexBlockLink(ctx, otherIndex.ID, blockVol.ID); err != nil {
		t.Fatalf("插入第二条关联失败: %v", err)
	}

	links, err := db.ListIndexBlockLinksByBlockVolume(ctx, blockVol.ID)
	if err != nil {
		t.Fatalf("ListIndexBlockLinksByBlockVolume: %v", err)
	}
	if len(links) != 2 {
		t.Fatalf("块卷关联数 = %d，期望 2", len(links))
	}

	insertTestBlock(t, db, "a", 4, blockVol.ID)
	insertTestBlock(t, db, "b", 4, blockVol.ID)
	removed, err := db.DeleteBlocksByVolume(ctx, blockVol.ID)
	if err != nil {
		t.Fatalf("DeleteBlocksByVolume: %v", err)
	}
	if removed != 2 {
		t.Fatalf("删除块数 = %d，期望 2", removed)
	}
	blocks, err := db.ListBlocksByVolume(ctx, blockVol.ID)
	if err != nil {
		t.Fatalf("ListBlocksByVolume: %v", err)
	}
	if len(blocks) != 0 {
		t.Fatalf("删除后仍有 %d 个块", len(blocks))
	}
	if removed, err := db.DeleteBlocksByVolume(ctx, blockVol.ID); err != nil || removed != 0 {
		t.Fatalf("空卷删除块 = %d, %v；期望 0, nil", removed, err)
	}
}
