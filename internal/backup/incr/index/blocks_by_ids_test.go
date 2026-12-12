package index

import (
	"context"
	"reflect"
	"testing"
)

// TestListBlocksByIDsMatchesGetBlock 验证批量按 ID 查询与逐条 GetBlock
// 在所有维度上等价：命中、未命中、重复 ID、非正数 ID、超过 batchQueryLimit
// 的分批。
func TestListBlocksByIDsMatchesGetBlock(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	vol := insertTestVolume(t, d, "blocks-by-ids.dblock.zip", "blocks")
	const total = batchQueryLimit + 7
	blocks := make([]*Block, 0, total)
	ids := make([]int64, 0, total+3)
	for i := 0; i < total; i++ {
		b := insertTestBlock(t, d, "by-ids-"+string(rune('a'+i%26)), int64(i+1), vol.ID)
		blocks = append(blocks, b)
		ids = append(ids, b.ID)
	}
	// 重复 ID、非正数 ID 与不存在的 ID。
	ids = append(ids, blocks[0].ID, 0, -1, 999999)

	got, err := d.ListBlocksByIDs(ctx, ids)
	if err != nil {
		t.Fatalf("批量查询块失败: %v", err)
	}
	if len(got) != total {
		t.Fatalf("批量命中数 = %d, want %d", len(got), total)
	}
	for _, want := range blocks {
		batch := got[want.ID]
		if batch == nil {
			t.Fatalf("批量查询缺少块 ID %d", want.ID)
		}
		row, err := d.GetBlock(ctx, want.ID)
		if err != nil {
			t.Fatalf("逐条查询块 %d 失败: %v", want.ID, err)
		}
		if !reflect.DeepEqual(*batch, *row) {
			t.Fatalf("块 %d 批量=%+v, 逐条=%+v", want.ID, *batch, *row)
		}
	}
	for _, id := range []int64{0, -1, 999999} {
		if _, ok := got[id]; ok {
			t.Fatalf("未命中/非正数 ID %d 出现在结果中", id)
		}
	}
}

// TestListBlocksByIDsEmpty 验证空输入返回空 map，不执行查询。
func TestListBlocksByIDsEmpty(t *testing.T) {
	d := openTestDB(t)
	got, err := d.ListBlocksByIDs(context.Background(), nil)
	if err != nil {
		t.Fatalf("空输入批量查询失败: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("空输入结果 = %d, want 0", len(got))
	}
}
