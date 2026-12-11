package incr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"autobackup/internal/backup/incr/index"
)

func TestCleanupCreatedBlocksVolumeKeepsBlockListReferences(t *testing.T) {
	ctx := context.Background()
	db, err := index.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	vol := &index.RemoteVolume{Name: "task_b0000000000000000000000000000000.dblock.zip", Type: "blocks", State: "uploaded", CreatedAt: "2026-01-01T00:00:00Z"}
	if err := db.InsertVolume(ctx, vol); err != nil {
		t.Fatalf("插入卷失败: %v", err)
	}
	listBlock := &index.Block{Hash: "list-only-block", Size: 8, VolumeID: vol.ID}
	if err := db.InsertBlock(ctx, listBlock); err != nil {
		t.Fatalf("插入 blocklist 块失败: %v", err)
	}
	orphan := &index.Block{Hash: "new-unreferenced", Size: 8, VolumeID: vol.ID}
	if err := db.InsertBlock(ctx, orphan); err != nil {
		t.Fatalf("插入新块失败: %v", err)
	}

	blockSet := &index.BlockSet{Length: 100, FullHash: "full-blocklist"}
	if err := db.InsertBlockSet(ctx, blockSet); err != nil {
		t.Fatalf("插入块序列失败: %v", err)
	}
	if err := db.InsertBlockListHash(ctx, blockSet.ID, 0, listBlock.Hash); err != nil {
		t.Fatalf("插入 blocklisthash 失败: %v", err)
	}

	volumePath := filepath.Join(t.TempDir(), "vol.dblock.zip")
	if err := os.WriteFile(volumePath, []byte("volume"), 0o644); err != nil {
		t.Fatalf("写入卷文件失败: %v", err)
	}

	r := &run{db: db}
	kept := make(map[int64]bool)
	volume := createdVolume{dbID: vol.ID, name: vol.Name, path: volumePath, kind: "blocks"}
	if err := r.cleanupCreatedVolume(ctx, volume, kept); err != nil {
		t.Fatalf("cleanupCreatedVolume: %v", err)
	}
	if !kept[vol.ID] {
		t.Error("仍被 blocklisthash 引用的卷应标记为保留")
	}
	if _, err := db.GetBlock(ctx, listBlock.ID); err != nil {
		t.Errorf("blocklist 引用块不应删除: %v", err)
	}
	if _, err := db.GetBlock(ctx, orphan.ID); !errors.Is(err, index.ErrNotFound) {
		t.Errorf("无引用新块应删除，实际错误 = %v", err)
	}
	if _, err := db.GetVolumeByName(ctx, vol.Name); err != nil {
		t.Errorf("卷记录应保留: %v", err)
	}
	if _, err := os.Stat(volumePath); err != nil {
		t.Errorf("卷文件应保留: %v", err)
	}
}

func TestCleanupCreatedBlocksVolumeDeletesWhenUnreferenced(t *testing.T) {
	ctx := context.Background()
	db, err := index.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	vol := &index.RemoteVolume{Name: "task_b1111111111111111111111111111111.dblock.zip", Type: "blocks", State: "uploaded", CreatedAt: "2026-01-01T00:00:00Z"}
	if err := db.InsertVolume(ctx, vol); err != nil {
		t.Fatalf("插入卷失败: %v", err)
	}
	block := &index.Block{Hash: "unreferenced", Size: 8, VolumeID: vol.ID}
	if err := db.InsertBlock(ctx, block); err != nil {
		t.Fatalf("插入块失败: %v", err)
	}
	volumePath := filepath.Join(t.TempDir(), "vol.dblock.zip")
	if err := os.WriteFile(volumePath, []byte("volume"), 0o644); err != nil {
		t.Fatalf("写入卷文件失败: %v", err)
	}

	r := &run{db: db}
	kept := make(map[int64]bool)
	volume := createdVolume{dbID: vol.ID, name: vol.Name, path: volumePath, kind: "blocks"}
	if err := r.cleanupCreatedVolume(ctx, volume, kept); err != nil {
		t.Fatalf("cleanupCreatedVolume: %v", err)
	}
	if kept[vol.ID] {
		t.Error("无引用块的卷不应标记为保留")
	}
	if _, err := db.GetBlock(ctx, block.ID); !errors.Is(err, index.ErrNotFound) {
		t.Errorf("块应删除，实际错误 = %v", err)
	}
	if _, err := db.GetVolumeByName(ctx, vol.Name); !errors.Is(err, index.ErrNotFound) {
		t.Errorf("卷记录应删除，实际错误 = %v", err)
	}
	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Errorf("卷文件应删除，实际错误 = %v", err)
	}
}
