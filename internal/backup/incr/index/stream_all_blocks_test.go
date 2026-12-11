package index

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// TestStreamAllBlocksMatchesListAllBlocks 验证流式 API 与 ListAllBlocks 的
// 结果逐字段等价（含顺序、无填充 hash、size、volume_id）。
func TestStreamAllBlocksMatchesListAllBlocks(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	vol := insertTestVolume(t, db, "stream-blocks.dblock.zip", "blocks")

	want := make([]Block, 0, 5)
	for i := 0; i < 5; i++ {
		b := insertTestBlock(t, db, fmt.Sprintf("stream-hash-%02d", i), int64(i+1), vol.ID)
		want = append(want, *b)
	}

	got := make([]Block, 0, 5)
	if err := db.StreamAllBlocks(ctx, func(b *Block) error {
		got = append(got, *b)
		return nil
	}); err != nil {
		t.Fatalf("StreamAllBlocks: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("StreamAllBlocks 与 ListAllBlocks 结果不一致:\n stream = %+v\n list   = %+v", got, want)
	}

	listed, err := db.ListAllBlocks(ctx)
	if err != nil {
		t.Fatalf("ListAllBlocks: %v", err)
	}
	if !reflect.DeepEqual(listed, want) {
		t.Fatalf("ListAllBlocks 结果改变: got %+v, want %+v", listed, want)
	}
}

// TestStreamAllBlocksEmpty 验证空库时回调一次也不执行且不报错。
func TestStreamAllBlocksEmpty(t *testing.T) {
	db := openTestDB(t)
	calls := 0
	if err := db.StreamAllBlocks(context.Background(), func(*Block) error {
		calls++
		return nil
	}); err != nil {
		t.Fatalf("StreamAllBlocks 空库: %v", err)
	}
	if calls != 0 {
		t.Fatalf("空库回调次数 = %d，期望 0", calls)
	}
}

// TestStreamAllBlocksStopsOnCallbackError 验证回调返回错误时原样中止遍历，
// 且不会继续调用后续行。
func TestStreamAllBlocksStopsOnCallbackError(t *testing.T) {
	db := openTestDB(t)
	vol := insertTestVolume(t, db, "stream-err.dblock.zip", "blocks")
	for i := 0; i < 5; i++ {
		insertTestBlock(t, db, fmt.Sprintf("err-hash-%02d", i), 8, vol.ID)
	}

	sentinel := errors.New("回调中止")
	calls := 0
	err := db.StreamAllBlocks(context.Background(), func(*Block) error {
		calls++
		if calls == 2 {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("错误未原样传递: got %v, want %v", err, sentinel)
	}
	if calls != 2 {
		t.Fatalf("回调次数 = %d，期望在第二次中止", calls)
	}
}

// TestStreamAllBlocksRespectsContext 验证遍历前已取消的 context 会返回错误，
// 且不会执行回调。
func TestStreamAllBlocksRespectsContext(t *testing.T) {
	db := openTestDB(t)
	vol := insertTestVolume(t, db, "stream-ctx.dblock.zip", "blocks")
	insertTestBlock(t, db, "ctx-hash", 8, vol.ID)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := db.StreamAllBlocks(ctx, func(*Block) error {
		calls++
		return nil
	})
	if err == nil {
		t.Fatal("已取消的 context 应返回错误")
	}
	if calls != 0 {
		t.Fatalf("已取消 context 不应执行回调，实际 %d 次", calls)
	}
}

// TestStreamAllBlocksLargeBatch 在库中插入 10 万块，验证流式遍历逐行回调、
// 次数与内容正确；行为等价于 ListAllBlocks，但不构建大 slice。这里只断言
// 行为等价与不丢行，不依赖 ReadMemStats 做易波动的绝对内存断言。
func TestStreamAllBlocksLargeBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("大批量测试在 -short 下跳过")
	}
	db := openTestDB(t)
	ctx := context.Background()
	vol := insertTestVolume(t, db, "stream-large.dblock.zip", "blocks")

	const total = 100_000
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	for i := 0; i < total; i++ {
		b := &Block{Hash: fmt.Sprintf("h-%06d", i), Size: int64(i), VolumeID: vol.ID}
		if err := tx.InsertBlock(ctx, b); err != nil {
			_ = tx.Rollback()
			t.Fatalf("插入块 %d 失败: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交失败: %v", err)
	}

	count := 0
	var first, last Block
	if err := db.StreamAllBlocks(ctx, func(b *Block) error {
		if count == 0 {
			first = *b
		}
		last = *b
		count++
		return nil
	}); err != nil {
		t.Fatalf("流式遍历 10 万块失败: %v", err)
	}
	if count != total {
		t.Fatalf("回调次数 = %d，期望 %d", count, total)
	}
	if first.Hash != "h-000000" || last.Hash != fmt.Sprintf("h-%06d", total-1) {
		t.Fatalf("流式顺序错误: first=%s last=%s", first.Hash, last.Hash)
	}

	listed, err := db.ListAllBlocks(ctx)
	if err != nil {
		t.Fatalf("ListAllBlocks 10 万块失败: %v", err)
	}
	if len(listed) != total || listed[0] != first || listed[total-1] != last {
		t.Fatalf("ListAllBlocks 与流式结果不一致: len=%d", len(listed))
	}
}
