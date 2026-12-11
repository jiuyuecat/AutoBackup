package incr

import (
	"context"
	"fmt"
	"testing"

	"autobackup/internal/backup/incr/index"
)

// TestPreloadBlocksStreamFillsCache 直接验证 preloadBlocks 通过流式 API 把
// 索引库全部块填入内存缓存，且块的 ID、所在卷、大小与 key 均正确。
func TestPreloadBlocksStreamFillsCache(t *testing.T) {
	h := pipelineNewHarness(t)
	db := h.openIndex("preload-stream")
	vol := &index.RemoteVolume{
		Name:      "preload.dblock.zip",
		Type:      "blocks",
		Hash:      "h",
		State:     "uploaded",
		CreatedAt: "2026-12-12T00:00:00Z",
	}
	if err := db.InsertVolume(context.Background(), vol); err != nil {
		t.Fatalf("插入卷失败: %v", err)
	}

	const total = 200
	for i := 0; i < total; i++ {
		b := &index.Block{Hash: fmt.Sprintf("stream-preload-%03d", i), Size: int64(i + 1), VolumeID: vol.ID}
		if err := db.InsertBlock(context.Background(), b); err != nil {
			t.Fatalf("插入块 %d 失败: %v", i, err)
		}
	}

	r := &run{db: db, p: &Pipeline{}}
	if err := r.preloadBlocks(context.Background()); err != nil {
		t.Fatalf("preloadBlocks 失败: %v", err)
	}
	if len(r.blocks) != total {
		t.Fatalf("预加载块数 = %d，期望 %d", len(r.blocks), total)
	}
	for i := 0; i < total; i++ {
		key := blockKey{hash: fmt.Sprintf("stream-preload-%03d", i), size: int64(i + 1)}
		block, ok := r.blocks[key]
		if !ok {
			t.Fatalf("块 %s 未预加载", key.hash)
		}
		if block.id <= 0 || block.volumeID != vol.ID || block.newBlock {
			t.Fatalf("块 %s 预加载字段错误: %+v", key.hash, block)
		}
	}
}

// TestPreloadBlocksEmptyDB 验证空库时 preloadBlocks 得到空 map 且不报错。
func TestPreloadBlocksEmptyDB(t *testing.T) {
	h := pipelineNewHarness(t)
	db := h.openIndex("preload-empty")
	r := &run{db: db, p: &Pipeline{}}
	if err := r.preloadBlocks(context.Background()); err != nil {
		t.Fatalf("preloadBlocks 空库失败: %v", err)
	}
	if r.blocks == nil || len(r.blocks) != 0 {
		t.Fatalf("空库预加载应得到空 map，实际 %v", r.blocks)
	}
}
