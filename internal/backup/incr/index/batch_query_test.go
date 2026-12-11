package index

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// seedBatchQueryData 在库里写入一组包含特殊字符路径、空 blockset_id、
// 重复内容 blockset 的文件记录，返回全部写入的记录供逐条查询比对。
func seedBatchQueryData(t *testing.T, d *DB) []FileLookup {
	t.Helper()
	ctx := context.Background()

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	vol := &RemoteVolume{Name: "batch-query-block.zip", Type: "blocks", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z"}
	if err := tx.InsertVolume(ctx, vol); err != nil {
		t.Fatalf("插入卷失败: %v", err)
	}
	b := &Block{Hash: "batch-query-block", Size: 8, VolumeID: vol.ID}
	if err := tx.InsertBlock(ctx, b); err != nil {
		t.Fatalf("插入块失败: %v", err)
	}

	bs := &BlockSet{Length: 8, FullHash: "batch-query-full"}
	if err := tx.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("插入 blockset 失败: %v", err)
	}
	if err := tx.InsertBlockSetEntries(ctx, []BlockSetEntry{{BlockSetID: bs.ID, Idx: 0, BlockID: b.ID}}); err != nil {
		t.Fatalf("插入 blocksetentry 失败: %v", err)
	}

	// 路径覆盖：普通名、空格、Unicode、单引号（SQL 特殊字符）、反斜杠字面量。
	// BlocksetID=0 覆盖空文件/目录的 NULL 语义。
	lookups := []*FileLookup{
		{Path: "plain.txt", Type: "file", Size: 8, MtimeNS: 1, MetaHash: "m-plain", MetaJSON: `{}`, BlocksetID: bs.ID},
		{Path: "dir with space/中文 文件.txt", Type: "file", Size: 8, MtimeNS: 2, MetaHash: "m-space", MetaJSON: `{}`, BlocksetID: bs.ID},
		{Path: "quote'and\"double.txt", Type: "file", Size: 8, MtimeNS: 3, MetaHash: "m-quote", MetaJSON: `{}`, BlocksetID: bs.ID},
		{Path: "back\\slash.txt", Type: "file", Size: 8, MtimeNS: 4, MetaHash: "m-backslash", MetaJSON: `{}`, BlocksetID: bs.ID},
		{Path: "dir/", Type: "dir", Size: 0, MtimeNS: 5, MetaHash: "m-dir", MetaJSON: `{}`, BlocksetID: 0},
		{Path: "empty.txt", Type: "file", Size: 0, MtimeNS: 6, MetaHash: "m-empty", MetaJSON: `{}`, BlocksetID: 0},
		{Path: "link", Type: "symlink", Size: 0, MtimeNS: 7, MetaHash: "m-link", MetaJSON: `{}`, BlocksetID: 0, LinkTarget: "plain.txt"},
	}
	for _, f := range lookups {
		if err := tx.InsertFileLookup(ctx, f); err != nil {
			t.Fatalf("插入 filelookup %q 失败: %v", f.Path, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交失败: %v", err)
	}

	out := make([]FileLookup, 0, len(lookups))
	for _, f := range lookups {
		out = append(out, *f)
	}
	return out
}

// TestListFileLookupsByKeysMatchesFind 验证批量查询与逐条 FindFileLookup
// 在所有维度上等价：命中、未命中、特殊字符路径、空 blockset_id（NULL）。
func TestListFileLookupsByKeysMatchesFind(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	seeded := seedBatchQueryData(t, d)

	keys := make([]FileLookupKey, 0, len(seeded)+3)
	for _, f := range seeded {
		keys = append(keys, f.Key())
	}
	// 未命中：同路径但 meta_hash 不同；同路径不同类型；blockset_id 不一致。
	keys = append(keys,
		FileLookupKey{Path: "plain.txt", Type: "file", BlocksetID: seeded[0].BlocksetID, MetaHash: "missing-meta"},
		FileLookupKey{Path: "plain.txt", Type: "dir", BlocksetID: 0, MetaHash: seeded[0].MetaHash},
		FileLookupKey{Path: "not-exist.txt", Type: "file", BlocksetID: 0, MetaHash: "none"},
	)

	got, err := d.ListFileLookupsByKeys(ctx, keys)
	if err != nil {
		t.Fatalf("批量查询失败: %v", err)
	}
	if len(got) != len(seeded) {
		t.Fatalf("批量命中数 = %d, want %d", len(got), len(seeded))
	}

	// 逐条查询作为参考，逐字节比对每个字段（含 ID、MetaJSON、LinkTarget）。
	for _, want := range seeded {
		key := want.Key()
		batch := got[key]
		if batch == nil {
			t.Fatalf("批量查询缺少 key %+v", key)
		}
		row, err := d.FindFileLookup(ctx, key.Path, key.Type, key.BlocksetID, key.MetaHash)
		if err != nil {
			t.Fatalf("逐条查询失败: %v", err)
		}
		if !reflect.DeepEqual(*batch, *row) {
			t.Fatalf("key %+v 批量=%+v, 逐条=%+v", key, *batch, *row)
		}
	}

	// 未命中的 key 不应出现在结果中，且逐条查询应返回 ErrNotFound。
	for _, key := range keys[len(seeded):] {
		if _, ok := got[key]; ok {
			t.Fatalf("未命中的 key 出现在结果中: %+v", key)
		}
		if _, err := d.FindFileLookup(ctx, key.Path, key.Type, key.BlocksetID, key.MetaHash); !errors.Is(err, ErrNotFound) {
			t.Fatalf("未命中逐条查询应返回 ErrNotFound, got %v", err)
		}
	}
}

// TestListBlockSetsByKeysMatchesFind 验证批量 blockset 查询与逐条查询等价。
func TestListBlockSetsByKeysMatchesFind(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	vol := &RemoteVolume{Name: "bs-query.zip", Type: "blocks", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z"}
	if err := tx.InsertVolume(ctx, vol); err != nil {
		t.Fatalf("插入卷失败: %v", err)
	}
	sets := []*BlockSet{
		{Length: 4, FullHash: "h-1"},
		{Length: 8, FullHash: "h-2"},
		{Length: 0, FullHash: "h-empty"},
	}
	for _, bs := range sets {
		if err := tx.InsertBlockSet(ctx, bs); err != nil {
			t.Fatalf("插入 blockset 失败: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交失败: %v", err)
	}

	keys := make([]BlockSetKey, 0, len(sets)+2)
	for _, bs := range sets {
		keys = append(keys, bs.Key())
	}
	keys = append(keys,
		BlockSetKey{FullHash: "h-1", Length: 99}, // 同 hash 不同长度
		BlockSetKey{FullHash: "missing", Length: 4},
	)

	got, err := d.ListBlockSetsByKeys(ctx, keys)
	if err != nil {
		t.Fatalf("批量查询失败: %v", err)
	}
	if len(got) != len(sets) {
		t.Fatalf("批量命中数 = %d, want %d", len(got), len(sets))
	}
	for _, want := range sets {
		key := want.Key()
		batch := got[key]
		if batch == nil {
			t.Fatalf("批量查询缺少 key %+v", key)
		}
		row, err := d.FindBlockSet(ctx, key.FullHash, key.Length)
		if err != nil {
			t.Fatalf("逐条查询失败: %v", err)
		}
		if !reflect.DeepEqual(*batch, *row) {
			t.Fatalf("key %+v 批量=%+v, 逐条=%+v", key, *batch, *row)
		}
	}
	for _, key := range keys[len(sets):] {
		if _, ok := got[key]; ok {
			t.Fatalf("未命中的 key 出现在结果中: %+v", key)
		}
		if _, err := d.FindBlockSet(ctx, key.FullHash, key.Length); !errors.Is(err, ErrNotFound) {
			t.Fatalf("未命中逐条查询应返回 ErrNotFound, got %v", err)
		}
	}
}

// TestListByKeysEmptyAndDedup 覆盖空输入与重复 key：空输入返回空 map，
// 重复 key 只查询一次且结果仍以唯一 key 为条目。
func TestListByKeysEmptyAndDedup(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()
	seeded := seedBatchQueryData(t, d)

	emptyFL, err := d.ListFileLookupsByKeys(ctx, nil)
	if err != nil || len(emptyFL) != 0 {
		t.Fatalf("空 keys 应返回空 map, got %v, err %v", emptyFL, err)
	}
	emptyBS, err := d.ListBlockSetsByKeys(ctx, []BlockSetKey{})
	if err != nil || len(emptyBS) != 0 {
		t.Fatalf("空 keys 应返回空 map, got %v, err %v", emptyBS, err)
	}

	key := seeded[0].Key()
	got, err := d.ListFileLookupsByKeys(ctx, []FileLookupKey{key, key, key})
	if err != nil {
		t.Fatalf("批量查询失败: %v", err)
	}
	if len(got) != 1 || got[key] == nil {
		t.Fatalf("重复 key 查询结果 = %v, want 单条命中", got)
	}
}

// TestListByKeysLargeBatches 验证超过单批上限（500）时自动分批：
// 1203 个不同 key 全部命中，且分批后顺序/内容无损。
func TestListByKeysLargeBatches(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	vol := &RemoteVolume{Name: "large-query.zip", Type: "blocks", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z"}
	if err := tx.InsertVolume(ctx, vol); err != nil {
		t.Fatalf("插入卷失败: %v", err)
	}

	const total = 1203 // 500 + 500 + 203，恰好跨三批
	flKeys := make([]FileLookupKey, 0, total)
	bsKeys := make([]BlockSetKey, 0, total)
	for i := 0; i < total; i++ {
		bs := &BlockSet{Length: int64(i + 1), FullHash: fmt.Sprintf("full-%d", i)}
		if err := tx.InsertBlockSet(ctx, bs); err != nil {
			t.Fatalf("插入 blockset 失败: %v", err)
		}
		bsKeys = append(bsKeys, bs.Key())

		f := &FileLookup{
			Path: fmt.Sprintf("f%04d.txt", i), Type: "file", Size: int64(i),
			MtimeNS: int64(i), MetaHash: fmt.Sprintf("meta-%d", i), MetaJSON: `{}`,
		}
		if err := tx.InsertFileLookup(ctx, f); err != nil {
			t.Fatalf("插入 filelookup 失败: %v", err)
		}
		flKeys = append(flKeys, f.Key())
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交失败: %v", err)
	}

	flGot, err := d.ListFileLookupsByKeys(ctx, flKeys)
	if err != nil {
		t.Fatalf("批量查询 filelookup 失败: %v", err)
	}
	if len(flGot) != total {
		t.Fatalf("filelookup 命中数 = %d, want %d", len(flGot), total)
	}
	for _, key := range flKeys {
		if flGot[key] == nil {
			t.Fatalf("filelookup 缺少 key %+v", key)
		}
	}

	bsGot, err := d.ListBlockSetsByKeys(ctx, bsKeys)
	if err != nil {
		t.Fatalf("批量查询 blockset 失败: %v", err)
	}
	if len(bsGot) != total {
		t.Fatalf("blockset 命中数 = %d, want %d", len(bsGot), total)
	}
	for _, key := range bsKeys {
		if bsGot[key] == nil {
			t.Fatalf("blockset 缺少 key %+v", key)
		}
	}
}

// TestBatchQueryLimitIsAligned 固化“批量查询上限与批量插入一致”的约定。
func TestBatchQueryLimitIsAligned(t *testing.T) {
	if batchQueryLimit != batchInsertLimit {
		t.Fatalf("批量查询上限 %d 与批量插入上限 %d 不一致", batchQueryLimit, batchInsertLimit)
	}
}
