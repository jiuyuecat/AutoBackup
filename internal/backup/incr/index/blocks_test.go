package index

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestBlockSetCRUDAndUnique(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	bs := &BlockSet{Length: 100, FullHash: "full-hash"}
	if err := d.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("写入块序列失败: %v", err)
	}
	if bs.ID == 0 {
		t.Fatal("块序列未回填 ID")
	}

	found, err := d.FindBlockSet(ctx, "full-hash", 100)
	if err != nil {
		t.Fatalf("按内容查找块序列失败: %v", err)
	}
	if found.ID != bs.ID {
		t.Fatalf("查找到的块序列 ID = %d，期望 %d", found.ID, bs.ID)
	}
	if _, err := d.FindBlockSet(ctx, "full-hash", 101); !errors.Is(err, ErrNotFound) {
		t.Fatalf("长度不匹配时错误 = %v，期望 ErrNotFound", err)
	}

	got, err := d.GetBlockSet(ctx, bs.ID)
	if err != nil {
		t.Fatalf("按 ID 读取块序列失败: %v", err)
	}
	if got.FullHash != "full-hash" || got.Length != 100 {
		t.Fatalf("读取的块序列 = %+v", got)
	}

	if err := d.InsertBlockSet(ctx, &BlockSet{Length: 100, FullHash: "full-hash"}); err == nil {
		t.Fatal("重复 (full_hash,length) 应触发唯一约束")
	}
	if err := d.InsertBlockSet(ctx, &BlockSet{Length: 101, FullHash: "full-hash"}); err != nil {
		t.Fatalf("同 hash 不同长度应允许插入: %v", err)
	}

	if _, err := d.GetBlockSet(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetBlockSet 错误 = %v，期望 ErrNotFound", err)
	}
}

func TestBlockSetEntriesAndBlockListHashes(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volume := insertTestVolume(t, d, "dblock-1.zip", "blocks")
	blockA := insertTestBlock(t, d, "block-a", 32, volume.ID)
	blockB := insertTestBlock(t, d, "block-b", 32, volume.ID)
	bs := &BlockSet{Length: 64, FullHash: "full"}
	if err := d.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("写入块序列失败: %v", err)
	}

	// 故意逆序写入，验证按 idx 排序。
	if err := d.InsertBlockSetEntry(ctx, bs.ID, 1, blockB.ID); err != nil {
		t.Fatalf("写入块序列条目失败: %v", err)
	}
	if err := d.InsertBlockSetEntry(ctx, bs.ID, 0, blockA.ID); err != nil {
		t.Fatalf("写入块序列条目失败: %v", err)
	}
	if err := d.InsertBlockSetEntry(ctx, bs.ID, 0, blockB.ID); err == nil {
		t.Fatal("重复 (blockset_id,idx) 应触发主键约束")
	}

	entries, err := d.ListBlockSetEntries(ctx, bs.ID)
	if err != nil {
		t.Fatalf("读取块序列条目失败: %v", err)
	}
	if len(entries) != 2 || entries[0].Idx != 0 || entries[0].BlockID != blockA.ID ||
		entries[1].Idx != 1 || entries[1].BlockID != blockB.ID {
		t.Fatalf("块序列条目 = %+v", entries)
	}

	if err := d.InsertBlockListHash(ctx, bs.ID, 1, "list-b"); err != nil {
		t.Fatalf("写入 blocklist 哈希失败: %v", err)
	}
	if err := d.InsertBlockListHash(ctx, bs.ID, 0, "list-a"); err != nil {
		t.Fatalf("写入 blocklist 哈希失败: %v", err)
	}
	hashes, err := d.ListBlockListHashes(ctx, bs.ID)
	if err != nil {
		t.Fatalf("读取 blocklist 哈希失败: %v", err)
	}
	if len(hashes) != 2 || hashes[0].Idx != 0 || hashes[0].Hash != "list-a" ||
		hashes[1].Idx != 1 || hashes[1].Hash != "list-b" {
		t.Fatalf("blocklist 哈希 = %+v", hashes)
	}
}

func TestBlockCRUD(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volume1 := insertTestVolume(t, d, "dblock-1.zip", "blocks")
	volume2 := insertTestVolume(t, d, "dblock-2.zip", "blocks")

	blockA := insertTestBlock(t, d, "hash-a", 10, volume1.ID)
	blockB := insertTestBlock(t, d, "hash-b", 10, volume1.ID)
	// 同 hash 不同 size 是合法的（blocklist 与数据块理论上可能同前缀）。
	blockC := insertTestBlock(t, d, "hash-a", 11, volume1.ID)

	if err := d.InsertBlock(ctx, &Block{Hash: "hash-a", Size: 10, VolumeID: volume1.ID}); err == nil {
		t.Fatal("重复 (hash,size) 应触发唯一约束")
	}

	found, err := d.FindBlock(ctx, "hash-a", 11)
	if err != nil {
		t.Fatalf("按 hash/size 查找块失败: %v", err)
	}
	if found.ID != blockC.ID {
		t.Fatalf("查找到的块 ID = %d，期望 %d", found.ID, blockC.ID)
	}
	if _, err := d.FindBlock(ctx, "hash-a", 12); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FindBlock 错误 = %v，期望 ErrNotFound", err)
	}
	if _, err := d.GetBlock(ctx, blockB.ID); err != nil {
		t.Fatalf("按 ID 读取块失败: %v", err)
	}

	blocks, err := d.ListBlocksByVolume(ctx, volume1.ID)
	if err != nil {
		t.Fatalf("读取卷内块失败: %v", err)
	}
	if len(blocks) != 3 || blocks[0].ID != blockA.ID || blocks[2].ID != blockC.ID {
		t.Fatalf("卷内块列表 = %+v", blocks)
	}

	if err := d.UpdateBlockVolume(ctx, blockA.ID, volume2.ID); err != nil {
		t.Fatalf("迁移块到新卷失败: %v", err)
	}
	got, err := d.GetBlock(ctx, blockA.ID)
	if err != nil {
		t.Fatalf("读取迁移后的块失败: %v", err)
	}
	if got.VolumeID != volume2.ID {
		t.Fatalf("块卷 ID = %d，期望 %d", got.VolumeID, volume2.ID)
	}
	blocks, err = d.ListBlocksByVolume(ctx, volume1.ID)
	if err != nil {
		t.Fatalf("读取卷内块失败: %v", err)
	}
	if len(blocks) != 2 {
		t.Fatalf("卷 1 剩余块数量 = %d，期望 2", len(blocks))
	}
	if err := d.UpdateBlockVolume(ctx, 999, volume2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("迁移不存在的块错误 = %v，期望 ErrNotFound", err)
	}

	if err := d.DeleteBlock(ctx, blockB.ID); err != nil {
		t.Fatalf("删除块失败: %v", err)
	}
	if _, err := d.GetBlock(ctx, blockB.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后读取块错误 = %v，期望 ErrNotFound", err)
	}
	if err := d.DeleteBlock(ctx, blockB.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除块错误 = %v，期望 ErrNotFound", err)
	}
}

func TestUpdateBlockVolumesInTransaction(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	src := insertTestVolume(t, d, "src.dblock.zip", "blocks")
	dst := insertTestVolume(t, d, "dst.dblock.zip", "blocks")
	blocks := []*Block{
		insertTestBlock(t, d, "batch-a", 32, src.ID),
		insertTestBlock(t, d, "batch-b", 32, src.ID),
		insertTestBlock(t, d, "batch-c", 32, src.ID),
	}

	// 空切片（nil 与空字面量）都应为无副作用的成功调用。
	if err := d.UpdateBlockVolumes(ctx, nil); err != nil {
		t.Fatalf("nil 批量更新失败: %v", err)
	}
	if err := d.UpdateBlockVolumes(ctx, []BlockVolumeUpdate{}); err != nil {
		t.Fatalf("空切片批量更新失败: %v", err)
	}
	for _, b := range blocks {
		got, err := d.GetBlock(ctx, b.ID)
		if err != nil {
			t.Fatalf("空更新后读取块失败: %v", err)
		}
		if got.VolumeID != src.ID {
			t.Fatalf("空更新改变了块 %d 的卷: %d", b.ID, got.VolumeID)
		}
	}

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	updates := []BlockVolumeUpdate{
		{BlockID: blocks[0].ID, VolumeID: dst.ID},
		{BlockID: blocks[1].ID, VolumeID: dst.ID},
		{BlockID: blocks[2].ID, VolumeID: dst.ID},
	}
	if err := tx.UpdateBlockVolumes(ctx, updates); err != nil {
		t.Fatalf("事务内批量迁移块失败: %v", err)
	}
	// 事务内即可看到更新结果。
	for _, b := range blocks {
		got, err := tx.GetBlock(ctx, b.ID)
		if err != nil {
			t.Fatalf("事务内读取块失败: %v", err)
		}
		if got.VolumeID != dst.ID {
			t.Fatalf("事务内块 %d 卷 ID = %d，期望 %d", b.ID, got.VolumeID, dst.ID)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交事务失败: %v", err)
	}
	// 提交后从 DB 读取仍然生效。
	for _, b := range blocks {
		got, err := d.GetBlock(ctx, b.ID)
		if err != nil {
			t.Fatalf("提交后读取块失败: %v", err)
		}
		if got.VolumeID != dst.ID {
			t.Fatalf("提交后块 %d 卷 ID = %d，期望 %d", b.ID, got.VolumeID, dst.ID)
		}
	}
	if list, err := d.ListBlocksByVolume(ctx, src.ID); err != nil || len(list) != 0 {
		t.Fatalf("源卷剩余块 = %v，错误 = %v，期望空", list, err)
	}
	if list, err := d.ListBlocksByVolume(ctx, dst.ID); err != nil || len(list) != len(blocks) {
		t.Fatalf("目标卷块数 = %d，错误 = %v，期望 %d", len(list), err, len(blocks))
	}
}

func TestUpdateBlockVolumesNotFoundRollsBack(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	src := insertTestVolume(t, d, "src.dblock.zip", "blocks")
	dst := insertTestVolume(t, d, "dst.dblock.zip", "blocks")
	first := insertTestBlock(t, d, "rollback-a", 32, src.ID)
	second := insertTestBlock(t, d, "rollback-b", 32, src.ID)

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	// 先成功迁移一块，再遇到不存在的块，验证整批可回滚。
	err = tx.UpdateBlockVolumes(ctx, []BlockVolumeUpdate{
		{BlockID: first.ID, VolumeID: dst.ID},
		{BlockID: 999999, VolumeID: dst.ID},
		{BlockID: second.ID, VolumeID: dst.ID},
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的块错误 = %v，期望 ErrNotFound", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("回滚事务失败: %v", err)
	}
	for _, b := range []*Block{first, second} {
		got, err := d.GetBlock(ctx, b.ID)
		if err != nil {
			t.Fatalf("回滚后读取块失败: %v", err)
		}
		if got.VolumeID != src.ID {
			t.Fatalf("回滚后块 %d 卷 ID = %d，期望 %d", b.ID, got.VolumeID, src.ID)
		}
	}
}

func TestListUnreferencedBlocks(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volume := insertTestVolume(t, d, "dblock-1.zip", "blocks")
	referenced := insertTestBlock(t, d, "hash-ref", 32, volume.ID)
	unreferenced := insertTestBlock(t, d, "hash-orphan", 32, volume.ID)
	blockList := insertTestBlock(t, d, "list-hash", 32, volume.ID)
	// 与 blocklisthash 同 hash、不同 size：第 12 节按 hash 判断存活，
	// 因此也不应列为未引用。
	blockListTwin := insertTestBlock(t, d, "list-hash", 64, volume.ID)

	bs := &BlockSet{Length: 32, FullHash: "full"}
	if err := d.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("写入块序列失败: %v", err)
	}
	if err := d.InsertBlockSetEntry(ctx, bs.ID, 0, referenced.ID); err != nil {
		t.Fatalf("写入块序列条目失败: %v", err)
	}
	if err := d.InsertBlockListHash(ctx, bs.ID, 0, "list-hash"); err != nil {
		t.Fatalf("写入 blocklist 哈希失败: %v", err)
	}

	blocks, err := d.ListUnreferencedBlocks(ctx)
	if err != nil {
		t.Fatalf("查询未引用块失败: %v", err)
	}
	if len(blocks) != 1 {
		t.Fatalf("未引用块 = %+v，期望只有 %q", blocks, "hash-orphan")
	}
	if blocks[0].ID != unreferenced.ID {
		t.Fatalf("未引用块 ID = %d，期望 %d", blocks[0].ID, unreferenced.ID)
	}
	for _, b := range blocks {
		if b.ID == referenced.ID || b.ID == blockList.ID || b.ID == blockListTwin.ID {
			t.Fatalf("被引用的块被误报为未引用: %+v", b)
		}
	}

	// 空库返回空切片。
	fresh := openTestDB(t)
	empty, err := fresh.ListUnreferencedBlocks(ctx)
	if err != nil {
		t.Fatalf("空库查询未引用块失败: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("空库未引用块 = %+v", empty)
	}
}

func TestListBlockVolumeNamesByFileSet(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volA := insertTestVolume(t, d, "a.dblock.zip", "blocks")
	volB := insertTestVolume(t, d, "b.dblock.zip", "blocks")
	volIndex := insertTestVolume(t, d, "c.dindex.zip", "index")
	filesVol := insertTestVolume(t, d, "d.dlist.zip", "files")

	dataA := insertTestBlock(t, d, "data-a", 10, volA.ID)
	dataB := insertTestBlock(t, d, "data-b", 10, volB.ID)
	listB := insertTestBlock(t, d, "list-b", 10, volB.ID)
	// 指向非 blocks 卷的块即使被 blocksetentry 引用也不能出现在结果中。
	wrongType := insertTestBlock(t, d, "data-index-volume", 10, volIndex.ID)

	bs1 := &BlockSet{Length: 30, FullHash: "full-1"}
	if err := d.InsertBlockSet(ctx, bs1); err != nil {
		t.Fatalf("写入块序列失败: %v", err)
	}
	if err := d.InsertBlockSetEntry(ctx, bs1.ID, 0, dataA.ID); err != nil {
		t.Fatalf("写入块序列条目失败: %v", err)
	}
	if err := d.InsertBlockSetEntry(ctx, bs1.ID, 1, wrongType.ID); err != nil {
		t.Fatalf("写入块序列条目失败: %v", err)
	}
	// 同一 blocklist 哈希在两个 idx 出现，验证去重；它同时存在于数据块列表之外。
	if err := d.InsertBlockListHash(ctx, bs1.ID, 0, listB.Hash); err != nil {
		t.Fatalf("写入 blocklist 哈希失败: %v", err)
	}
	if err := d.InsertBlockListHash(ctx, bs1.ID, 1, listB.Hash); err != nil {
		t.Fatalf("写入 blocklist 哈希失败: %v", err)
	}

	// 第二个块序列重复引用 dataA/dataB，验证跨文件去重。
	bs2 := &BlockSet{Length: 20, FullHash: "full-2"}
	if err := d.InsertBlockSet(ctx, bs2); err != nil {
		t.Fatalf("写入块序列失败: %v", err)
	}
	if err := d.InsertBlockSetEntry(ctx, bs2.ID, 0, dataB.ID); err != nil {
		t.Fatalf("写入块序列条目失败: %v", err)
	}
	if err := d.InsertBlockSetEntry(ctx, bs2.ID, 1, dataA.ID); err != nil {
		t.Fatalf("写入块序列条目失败: %v", err)
	}

	file1 := insertTestFile(t, d, "one.bin", "file", bs1.ID, "meta-1")
	file2 := insertTestFile(t, d, "two.bin", "file", bs2.ID, "meta-2")
	fs := insertTestFileSet(t, d, filesVol.ID, "2026-12-08T03:04:05Z")
	if err := d.InsertFileSetEntry(ctx, fs.ID, file1.ID); err != nil {
		t.Fatalf("写入版本条目失败: %v", err)
	}
	if err := d.InsertFileSetEntry(ctx, fs.ID, file2.ID); err != nil {
		t.Fatalf("写入版本条目失败: %v", err)
	}

	names, err := d.ListBlockVolumeNamesByFileSet(ctx, fs.ID)
	if err != nil {
		t.Fatalf("查询版本依赖的数据卷失败: %v", err)
	}
	want := []string{"a.dblock.zip", "b.dblock.zip"}
	if len(names) != len(want) {
		t.Fatalf("卷名 = %v，期望 %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("卷名 = %v，期望按名称升序 %v", names, want)
		}
	}

	// 没有条目的版本返回空切片。
	emptySet := insertTestFileSet(t, d, filesVol.ID, "2026-12-09T03:04:05Z")
	empty, err := d.ListBlockVolumeNamesByFileSet(ctx, emptySet.ID)
	if err != nil {
		t.Fatalf("查询空版本依赖的数据卷失败: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("空版本依赖的卷 = %v，期望空", empty)
	}
}

// TestInsertBlocksMatchesRowByRow 验证批量插入返回的 ID 与逐条 InsertBlock
// 完全一致：两个全新库按相同顺序插入，AUTOINCREMENT 产生的 ID 必须相同，
// 且返回切片的顺序与输入顺序一一对应。
func TestInsertBlocksMatchesRowByRow(t *testing.T) {
	ctx := context.Background()

	build := func() []Block {
		blocks := make([]Block, 0, 1301) // 跨 3 批（500+500+301）
		for i := 0; i < 1301; i++ {
			blocks = append(blocks, Block{
				Hash:     fmt.Sprintf("hash-%04d", i),
				Size:     int64(i%17 + 1),
				VolumeID: 0, // 下面按卷 ID 回填
			})
		}
		return blocks
	}

	rowDB := openTestDB(t)
	batchDB := openTestDB(t)
	rowVol := insertTestVolume(t, rowDB, "dblock-row.zip", "blocks")
	batchVol := insertTestVolume(t, batchDB, "dblock-batch.zip", "blocks")

	rowBlocks := build()
	for i := range rowBlocks {
		rowBlocks[i].VolumeID = rowVol.ID
		if err := rowDB.InsertBlock(ctx, &rowBlocks[i]); err != nil {
			t.Fatalf("逐条插入第 %d 个块失败: %v", i, err)
		}
	}

	batchBlocks := build()
	for i := range batchBlocks {
		batchBlocks[i].VolumeID = batchVol.ID
	}
	ids, err := batchDB.InsertBlocks(ctx, batchBlocks)
	if err != nil {
		t.Fatalf("批量插入块失败: %v", err)
	}
	if len(ids) != len(batchBlocks) {
		t.Fatalf("返回 ID 数 = %d，期望 %d", len(ids), len(batchBlocks))
	}

	for i := range batchBlocks {
		if ids[i] != rowBlocks[i].ID {
			t.Fatalf("第 %d 个块 ID = %d，逐条版 = %d", i, ids[i], rowBlocks[i].ID)
		}
		if batchBlocks[i].ID != ids[i] {
			t.Fatalf("第 %d 个块未回填 ID：字段 %d，返回值 %d", i, batchBlocks[i].ID, ids[i])
		}
	}

	// 落库结果逐条一致：ID/hash/size/volume 全字段对拍。
	rowList, err := rowDB.ListAllBlocks(ctx)
	if err != nil {
		t.Fatalf("读取逐条版全部块失败: %v", err)
	}
	batchList, err := batchDB.ListAllBlocks(ctx)
	if err != nil {
		t.Fatalf("读取批量版全部块失败: %v", err)
	}
	if len(rowList) != len(batchList) {
		t.Fatalf("块数量 = %d，期望 %d", len(batchList), len(rowList))
	}
	for i := range rowList {
		if rowList[i] != batchList[i] {
			t.Fatalf("第 %d 个块记录不一致：逐条 %+v，批量 %+v", i, rowList[i], batchList[i])
		}
	}
}

// TestInsertBlocksEmpty 验证空输入返回空切片且不报错。
func TestInsertBlocksEmpty(t *testing.T) {
	d := openTestDB(t)
	ids, err := d.InsertBlocks(context.Background(), nil)
	if err != nil {
		t.Fatalf("空批量插入应成功: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("空批量插入返回 %d 个 ID，期望 0", len(ids))
	}
}

// TestInsertBlocksDuplicateRollsBack 验证唯一键冲突时整批失败（与逐条语义
// 一致），且调用方事务回滚后无残留。
func TestInsertBlocksDuplicateRollsBack(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	vol := insertTestVolume(t, d, "dblock-dup.zip", "blocks")

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	blocks := []Block{
		{Hash: "dup", Size: 4, VolumeID: vol.ID},
		{Hash: "dup", Size: 4, VolumeID: vol.ID},
	}
	if _, err := tx.InsertBlocks(ctx, blocks); err == nil {
		t.Fatal("批内重复 (hash,size) 应返回错误")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("回滚失败: %v", err)
	}
	if n := testCountRows(t, d, `SELECT COUNT(*) FROM block`); n != 0 {
		t.Fatalf("回滚后残留 %d 个块", n)
	}
}
