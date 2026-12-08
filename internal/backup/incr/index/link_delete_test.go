package index

import (
	"context"
	"errors"
	"testing"
)

func TestDeleteIndexBlockLinks(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	indexVol := insertTestVolume(t, db, "task_i1.dindex.zip", "index")
	blockVol1 := insertTestVolume(t, db, "task_b1.dblock.zip", "blocks")
	blockVol2 := insertTestVolume(t, db, "task_b2.dblock.zip", "blocks")

	if err := db.InsertIndexBlockLink(ctx, indexVol.ID, blockVol1.ID); err != nil {
		t.Fatalf("插入关联失败: %v", err)
	}
	if _, err := db.ListIndexBlockLinks(ctx, indexVol.ID); err != nil {
		t.Fatalf("查询关联失败: %v", err)
	}
	if err := db.DeleteIndexBlockLink(ctx, indexVol.ID, blockVol1.ID); err != nil {
		t.Fatalf("删除关联失败: %v", err)
	}
	if err := db.DeleteIndexBlockLink(ctx, indexVol.ID, blockVol1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除应返回 ErrNotFound，实际 %v", err)
	}

	if err := db.InsertIndexBlockLink(ctx, indexVol.ID, blockVol1.ID); err != nil {
		t.Fatalf("重新插入关联失败: %v", err)
	}
	if err := db.InsertIndexBlockLink(ctx, indexVol.ID, blockVol2.ID); err != nil {
		t.Fatalf("插入第二条关联失败: %v", err)
	}
	removed, err := db.DeleteIndexBlockLinksByVolume(ctx, blockVol1.ID)
	if err != nil {
		t.Fatalf("按块卷删除关联失败: %v", err)
	}
	if removed != 1 {
		t.Fatalf("删除关联数 = %d, 期望 1", removed)
	}
	links, err := db.ListIndexBlockLinks(ctx, indexVol.ID)
	if err != nil {
		t.Fatalf("查询剩余关联失败: %v", err)
	}
	if len(links) != 1 || links[0].BlockVolumeID != blockVol2.ID {
		t.Fatalf("剩余关联 = %+v，期望只保留块卷 %d", links, blockVol2.ID)
	}
}
