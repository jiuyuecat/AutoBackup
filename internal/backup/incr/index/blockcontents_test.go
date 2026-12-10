package index

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"testing"
)

// countingQuerier 统计通过 Queries 发出的 SQL 条数，用于验证批量读取的
// 查询次数不随 blockset 数量增长。
type countingQuerier struct {
	inner   querier
	queries int
}

func (c *countingQuerier) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c.queries++
	return c.inner.ExecContext(ctx, query, args...)
}

func (c *countingQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.queries++
	return c.inner.QueryContext(ctx, query, args...)
}

func (c *countingQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.queries++
	return c.inner.QueryRowContext(ctx, query, args...)
}

func TestGetBlockSetContentsMatchesIndividualQueries(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volume := insertTestVolume(t, d, "dblock-1.zip", "blocks")
	blockA := insertTestBlock(t, d, "block-a", 32, volume.ID)
	blockB := insertTestBlock(t, d, "block-b", 32, volume.ID)
	blockC := insertTestBlock(t, d, "block-c", 16, volume.ID)

	single := &BlockSet{Length: 32, FullHash: "single"}
	multi := &BlockSet{Length: 48, FullHash: "multi"}
	empty := &BlockSet{Length: 0, FullHash: "empty"}
	for _, bs := range []*BlockSet{single, multi, empty} {
		if err := d.InsertBlockSet(ctx, bs); err != nil {
			t.Fatalf("写入块序列 %q 失败: %v", bs.FullHash, err)
		}
	}
	if err := d.InsertBlockSetEntry(ctx, single.ID, 0, blockA.ID); err != nil {
		t.Fatalf("写入单块序列条目失败: %v", err)
	}
	// 多块序列故意逆序写入，验证批量读取按 idx 升序返回。
	if err := d.InsertBlockSetEntry(ctx, multi.ID, 1, blockC.ID); err != nil {
		t.Fatalf("写入多块序列条目失败: %v", err)
	}
	if err := d.InsertBlockSetEntry(ctx, multi.ID, 0, blockB.ID); err != nil {
		t.Fatalf("写入多块序列条目失败: %v", err)
	}
	if err := d.InsertBlockListHash(ctx, multi.ID, 1, "list-b"); err != nil {
		t.Fatalf("写入 blocklist 哈希失败: %v", err)
	}
	if err := d.InsertBlockListHash(ctx, multi.ID, 0, "list-a"); err != nil {
		t.Fatalf("写入 blocklist 哈希失败: %v", err)
	}

	// 重复 ID、非正数 ID 与不存在的 ID 都应被安全忽略。
	contents, err := d.GetBlockSetContents(ctx,
		[]int64{single.ID, multi.ID, empty.ID, 9999, single.ID, 0, -1})
	if err != nil {
		t.Fatalf("批量读取块序列失败: %v", err)
	}
	if len(contents) != 3 {
		t.Fatalf("批量读取结果数 = %d, want 3", len(contents))
	}
	if _, ok := contents[9999]; ok {
		t.Fatal("不存在的 blockset 不应出现在结果中")
	}

	for _, want := range []*BlockSet{single, multi, empty} {
		content, ok := contents[want.ID]
		if !ok {
			t.Fatalf("结果缺少 blockset %d", want.ID)
		}
		got, err := d.GetBlockSet(ctx, want.ID)
		if err != nil {
			t.Fatalf("GetBlockSet(%d): %v", want.ID, err)
		}
		if !reflect.DeepEqual(content.BlockSet, *got) {
			t.Fatalf("blockset %d 批量结果 = %+v, 单条结果 = %+v", want.ID, content.BlockSet, *got)
		}
	}

	singleContent := contents[single.ID]
	if len(singleContent.ListHashes) != 0 {
		t.Fatalf("单块序列不应有 blocklist: %v", singleContent.ListHashes)
	}
	if len(singleContent.Entries) != 1 || singleContent.Entries[0].Idx != 0 {
		t.Fatalf("单块序列条目 = %+v, want 1 条 idx=0", singleContent.Entries)
	}
	singleBlock, err := d.GetBlock(ctx, singleContent.Entries[0].Block.ID)
	if err != nil {
		t.Fatalf("GetBlock: %v", err)
	}
	if !reflect.DeepEqual(singleContent.Entries[0].Block, *singleBlock) {
		t.Fatalf("单块序列块记录 = %+v, 单条结果 = %+v", singleContent.Entries[0].Block, *singleBlock)
	}

	multiContent := contents[multi.ID]
	listHashes, err := d.ListBlockListHashes(ctx, multi.ID)
	if err != nil {
		t.Fatalf("ListBlockListHashes: %v", err)
	}
	wantHashes := make([]string, len(listHashes))
	for i, item := range listHashes {
		wantHashes[i] = item.Hash
	}
	if !reflect.DeepEqual(multiContent.ListHashes, wantHashes) {
		t.Fatalf("blocklist 哈希 = %v, want %v", multiContent.ListHashes, wantHashes)
	}
	entries, err := d.ListBlockSetEntries(ctx, multi.ID)
	if err != nil {
		t.Fatalf("ListBlockSetEntries: %v", err)
	}
	if len(multiContent.Entries) != len(entries) {
		t.Fatalf("多块序列条目数 = %d, want %d", len(multiContent.Entries), len(entries))
	}
	for i, entry := range entries {
		got := multiContent.Entries[i]
		if got.Idx != entry.Idx || got.Block.ID != entry.BlockID {
			t.Fatalf("第 %d 个条目 = %+v, want idx=%d block_id=%d", i, got, entry.Idx, entry.BlockID)
		}
		block, err := d.GetBlock(ctx, entry.BlockID)
		if err != nil {
			t.Fatalf("GetBlock(%d): %v", entry.BlockID, err)
		}
		if !reflect.DeepEqual(got.Block, *block) {
			t.Fatalf("第 %d 个块记录 = %+v, 单条结果 = %+v", i, got.Block, *block)
		}
	}

	emptyContent := contents[empty.ID]
	if len(emptyContent.ListHashes) != 0 || len(emptyContent.Entries) != 0 {
		t.Fatalf("空块序列内容 = %+v, want 空", *emptyContent)
	}

	// 同一个批量方法在事务上也可用。
	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	txContents, err := tx.GetBlockSetContents(ctx, []int64{single.ID})
	if err != nil {
		t.Fatalf("事务内批量读取失败: %v", err)
	}
	if len(txContents) != 1 {
		t.Fatalf("事务内批量读取结果数 = %d, want 1", len(txContents))
	}
}

func TestGetBlockSetContentsEmptyInput(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	for _, ids := range [][]int64{nil, {}, {0, -1, 0}} {
		contents, err := d.GetBlockSetContents(ctx, ids)
		if err != nil {
			t.Fatalf("ids=%v 批量读取失败: %v", ids, err)
		}
		if len(contents) != 0 {
			t.Fatalf("ids=%v 结果 = %+v, want 空 map", ids, contents)
		}
	}
}

func TestGetBlockSetContentsBatchesAndCountsQueries(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	// 在一个事务里写入 501 个 blockset，覆盖 500 的批次边界。
	const total = blockSetBatchLimit + 1
	ids := make([]int64, 0, total)
	fullHashes := make(map[int64]string, total)
	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	for i := 0; i < total; i++ {
		bs := &BlockSet{Length: int64(i%10) + 1, FullHash: fmt.Sprintf("bulk-%03d", i)}
		if err := tx.InsertBlockSet(ctx, bs); err != nil {
			_ = tx.Rollback()
			t.Fatalf("写入第 %d 个块序列失败: %v", i, err)
		}
		ids = append(ids, bs.ID)
		fullHashes[bs.ID] = bs.FullHash
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交事务失败: %v", err)
	}

	// 逆序并夹杂重复 ID，确认结果完整且去重。
	queryIDs := make([]int64, 0, len(ids)*2)
	for i := len(ids) - 1; i >= 0; i-- {
		queryIDs = append(queryIDs, ids[i], ids[i])
	}

	counter := &countingQuerier{inner: d.Queries.q}
	q := &Queries{q: counter}
	contents, err := q.GetBlockSetContents(ctx, queryIDs)
	if err != nil {
		t.Fatalf("批量读取 %d 个块序列失败: %v", total, err)
	}
	if len(contents) != total {
		t.Fatalf("批量读取结果数 = %d, want %d", len(contents), total)
	}
	for id, hash := range fullHashes {
		content, ok := contents[id]
		if !ok {
			t.Fatalf("结果缺少 blockset %d", id)
		}
		if content.BlockSet.FullHash != hash {
			t.Fatalf("blockset %d full_hash = %q, want %q", id, content.BlockSet.FullHash, hash)
		}
	}
	// 501 个 ID 分 2 批，每批 3 条查询（blockset/blocklisthash/blocksetentry）。
	if want := 6; counter.queries != want {
		t.Fatalf("501 个 blockset 的查询数 = %d, want %d", counter.queries, want)
	}

	// 单批内查询数固定为 3，与 blockset 数量无关。
	counter.queries = 0
	if _, err := q.GetBlockSetContents(ctx, ids[:10]); err != nil {
		t.Fatalf("批量读取 10 个块序列失败: %v", err)
	}
	if want := 3; counter.queries != want {
		t.Fatalf("10 个 blockset 的查询数 = %d, want %d", counter.queries, want)
	}
}
