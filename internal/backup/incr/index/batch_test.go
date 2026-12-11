package index

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// versionDump 保存一张索引库里与版本提交相关的全部表内容，用于批量写入
// 与逐行写入的逐字节等价性比较。所有字段都用 Go 原生类型承载，ID 也参与
// 比较：两个全新库按相同顺序插入，AUTOINCREMENT 产生的 ID 必须一致。
type versionDump struct {
	volumes       []RemoteVolume
	blocks        []Block
	blockSets     []BlockSet
	blockSetEntry []BlockSetEntry
	blockListHash []BlockListHash
	lookups       []FileLookup
	fileSets      []FileSet
	fileSetEntry  [][2]int64
}

func dumpVersion(t *testing.T, d *DB) versionDump {
	t.Helper()
	ctx := context.Background()
	var out versionDump

	rows, err := d.db.QueryContext(ctx, `SELECT id, name, type, hash, state, created_at, size FROM remotevolume ORDER BY id`)
	if err != nil {
		t.Fatalf("查询 remotevolume 失败: %v", err)
	}
	for rows.Next() {
		var v RemoteVolume
		if err := rows.Scan(&v.ID, &v.Name, &v.Type, &v.Hash, &v.State, &v.CreatedAt, &v.Size); err != nil {
			_ = rows.Close()
			t.Fatalf("扫描 remotevolume 失败: %v", err)
		}
		out.volumes = append(out.volumes, v)
	}
	_ = rows.Close()

	rows, err = d.db.QueryContext(ctx, `SELECT id, hash, size, volume_id FROM block ORDER BY id`)
	if err != nil {
		t.Fatalf("查询 block 失败: %v", err)
	}
	for rows.Next() {
		var b Block
		if err := rows.Scan(&b.ID, &b.Hash, &b.Size, &b.VolumeID); err != nil {
			_ = rows.Close()
			t.Fatalf("扫描 block 失败: %v", err)
		}
		out.blocks = append(out.blocks, b)
	}
	_ = rows.Close()

	rows, err = d.db.QueryContext(ctx, `SELECT id, length, full_hash FROM blockset ORDER BY id`)
	if err != nil {
		t.Fatalf("查询 blockset 失败: %v", err)
	}
	for rows.Next() {
		var bs BlockSet
		if err := rows.Scan(&bs.ID, &bs.Length, &bs.FullHash); err != nil {
			_ = rows.Close()
			t.Fatalf("扫描 blockset 失败: %v", err)
		}
		out.blockSets = append(out.blockSets, bs)
	}
	_ = rows.Close()

	rows, err = d.db.QueryContext(ctx, `SELECT blockset_id, idx, block_id FROM blocksetentry ORDER BY blockset_id, idx`)
	if err != nil {
		t.Fatalf("查询 blocksetentry 失败: %v", err)
	}
	for rows.Next() {
		var e BlockSetEntry
		if err := rows.Scan(&e.BlockSetID, &e.Idx, &e.BlockID); err != nil {
			_ = rows.Close()
			t.Fatalf("扫描 blocksetentry 失败: %v", err)
		}
		out.blockSetEntry = append(out.blockSetEntry, e)
	}
	_ = rows.Close()

	rows, err = d.db.QueryContext(ctx, `SELECT blockset_id, idx, hash FROM blocklisthash ORDER BY blockset_id, idx`)
	if err != nil {
		t.Fatalf("查询 blocklisthash 失败: %v", err)
	}
	for rows.Next() {
		var h BlockListHash
		if err := rows.Scan(&h.BlockSetID, &h.Idx, &h.Hash); err != nil {
			_ = rows.Close()
			t.Fatalf("扫描 blocklisthash 失败: %v", err)
		}
		out.blockListHash = append(out.blockListHash, h)
	}
	_ = rows.Close()

	lookups, err := d.ListFileLookupsByFileSet(ctx, 1)
	if err != nil {
		t.Fatalf("查询 filelookup 失败: %v", err)
	}
	out.lookups = lookups

	fs, err := d.GetFileSet(ctx, 1)
	if err != nil {
		t.Fatalf("查询 fileset 失败: %v", err)
	}
	out.fileSets = []FileSet{*fs}

	rows, err = d.db.QueryContext(ctx, `SELECT fileset_id, file_id FROM filesetentry ORDER BY fileset_id, file_id`)
	if err != nil {
		t.Fatalf("查询 filesetentry 失败: %v", err)
	}
	for rows.Next() {
		var pair [2]int64
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			_ = rows.Close()
			t.Fatalf("扫描 filesetentry 失败: %v", err)
		}
		out.fileSetEntry = append(out.fileSetEntry, pair)
	}
	_ = rows.Close()

	return out
}

// writeVersion 把一份固定的版本数据写入库。useBatch=true 走优化后的
// 预编译 + 批量 INSERT 路径；false 走原来的逐行 DAO 路径。
func writeVersion(t *testing.T, d *DB, useBatch bool) {
	t.Helper()
	ctx := context.Background()
	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var stmts *CommitStmts
	if useBatch {
		stmts, err = PrepareCommitStmts(ctx, tx)
		if err != nil {
			t.Fatalf("预编译失败: %v", err)
		}
		defer func() { _ = stmts.Close() }()
	}

	v := &RemoteVolume{Name: "dlist-1.zip", Type: "files", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z", Size: 99}
	if err := tx.InsertVolume(ctx, v); err != nil {
		t.Fatalf("插入卷失败: %v", err)
	}
	blockVol := &RemoteVolume{Name: "dblock-1.zip", Type: "blocks", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z", Size: 1024}
	if err := tx.InsertVolume(ctx, blockVol); err != nil {
		t.Fatalf("插入块卷失败: %v", err)
	}
	b1 := &Block{Hash: "hash-b1", Size: 4, VolumeID: blockVol.ID}
	b2 := &Block{Hash: "hash-b2", Size: 4, VolumeID: blockVol.ID}
	for _, b := range []*Block{b1, b2} {
		if err := tx.InsertBlock(ctx, b); err != nil {
			t.Fatalf("插入块失败: %v", err)
		}
	}

	insertBlockSet := func(length int64, fullHash string, blockIDs []int64, hashes []string) int64 {
		bs := &BlockSet{Length: length, FullHash: fullHash}
		if useBatch {
			err = stmts.InsertBlockSet(ctx, bs)
		} else {
			err = tx.InsertBlockSet(ctx, bs)
		}
		if err != nil {
			t.Fatalf("插入 blockset 失败: %v", err)
		}
		entries := make([]BlockSetEntry, 0, len(blockIDs))
		for i, id := range blockIDs {
			entries = append(entries, BlockSetEntry{BlockSetID: bs.ID, Idx: i, BlockID: id})
		}
		listHashes := make([]BlockListHash, 0, len(hashes))
		for i, h := range hashes {
			listHashes = append(listHashes, BlockListHash{BlockSetID: bs.ID, Idx: i, Hash: h})
		}
		if useBatch {
			if err := tx.InsertBlockSetEntries(ctx, entries); err != nil {
				t.Fatalf("批量插入 blocksetentry 失败: %v", err)
			}
			if err := tx.InsertBlockListHashes(ctx, listHashes); err != nil {
				t.Fatalf("批量插入 blocklisthash 失败: %v", err)
			}
		} else {
			for _, e := range entries {
				if err := tx.InsertBlockSetEntry(ctx, e.BlockSetID, e.Idx, e.BlockID); err != nil {
					t.Fatalf("逐行插入 blocksetentry 失败: %v", err)
				}
			}
			for _, h := range listHashes {
				if err := tx.InsertBlockListHash(ctx, h.BlockSetID, h.Idx, h.Hash); err != nil {
					t.Fatalf("逐行插入 blocklisthash 失败: %v", err)
				}
			}
		}
		return bs.ID
	}

	bsA := insertBlockSet(8, "full-hash-A", []int64{b1.ID, b2.ID}, []string{"hash-list-A"})
	insertBlockSet(4, "full-hash-B", []int64{b2.ID}, nil)

	insertLookup := func(path, typ string, blocksetID int64, metaHash string) int64 {
		f := &FileLookup{
			Path: path, Type: typ, Size: 8, MtimeNS: 1765000000123000000,
			MetaHash: metaHash, MetaJSON: fmt.Sprintf(`{"type":%q}`, typ),
			BlocksetID: blocksetID, LinkTarget: "",
		}
		if useBatch {
			err = stmts.InsertFileLookup(ctx, f)
		} else {
			err = tx.InsertFileLookup(ctx, f)
		}
		if err != nil {
			t.Fatalf("插入 filelookup 失败: %v", err)
		}
		return f.ID
	}

	fA := insertLookup("a.txt", "file", bsA, "meta-a")
	fB := insertLookup("dir", "dir", 0, "meta-b")
	fC := insertLookup("empty.txt", "file", 0, "meta-c")

	fs := &FileSet{VolumeID: v.ID, Timestamp: "2026-12-08T00:00:00Z", FileCount: 3, TotalSize: 8, IsFull: true, SourceOS: "windows"}
	if err := tx.InsertFileSet(ctx, fs); err != nil {
		t.Fatalf("插入 fileset 失败: %v", err)
	}

	ids := []int64{fA, fB, fC}
	if useBatch {
		if err := tx.InsertFileSetEntries(ctx, fs.ID, ids); err != nil {
			t.Fatalf("批量插入 filesetentry 失败: %v", err)
		}
	} else {
		for _, id := range ids {
			if err := tx.InsertFileSetEntry(ctx, fs.ID, id); err != nil {
				t.Fatalf("逐行插入 filesetentry 失败: %v", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	committed = true
}

func TestBatchWriteMatchesRowByRow(t *testing.T) {
	rowDB := openTestDB(t)
	batchDB := openTestDB(t)

	writeVersion(t, rowDB, false)
	writeVersion(t, batchDB, true)

	want := dumpVersion(t, rowDB)
	got := dumpVersion(t, batchDB)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("批量写入与逐行写入的数据不一致:\n逐行 = %+v\n批量 = %+v", want, got)
	}
}

func TestPreparedStatementsMatchQueries(t *testing.T) {
	rowDB := openTestDB(t)
	stmtDB := openTestDB(t)

	// 用两种路径各写一份最小数据，然后交叉查询验证 Find* 语义一致。
	writeLookupPair := func(d *DB, batch bool) {
		ctx := context.Background()
		tx, err := d.Begin(ctx)
		if err != nil {
			t.Fatalf("开始事务失败: %v", err)
		}
		var stmts *CommitStmts
		if batch {
			stmts, err = PrepareCommitStmts(ctx, tx)
			if err != nil {
				t.Fatalf("预编译失败: %v", err)
			}
		}
		bs := &BlockSet{Length: 4, FullHash: "full-hash-c"}
		if batch {
			err = stmts.InsertBlockSet(ctx, bs)
		} else {
			err = tx.InsertBlockSet(ctx, bs)
		}
		if err != nil {
			t.Fatalf("插入 blockset 失败: %v", err)
		}
		f := &FileLookup{
			Path: "x.txt", Type: "file", Size: 4, MtimeNS: 1,
			MetaHash: "meta-x", MetaJSON: `{"type":"file"}`, BlocksetID: bs.ID,
		}
		if batch {
			err = stmts.InsertFileLookup(ctx, f)
		} else {
			err = tx.InsertFileLookup(ctx, f)
		}
		if err != nil {
			t.Fatalf("插入 filelookup 失败: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("提交失败: %v", err)
		}
		if stmts != nil {
			_ = stmts.Close()
		}
	}
	writeLookupPair(rowDB, false)
	writeLookupPair(stmtDB, true)

	ctx := context.Background()
	// 在 stmtDB 的新事务里用预编译查询，验证命中与 ErrNotFound 语义。
	tx, err := stmtDB.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmts, err := PrepareCommitStmts(ctx, tx)
	if err != nil {
		t.Fatalf("预编译失败: %v", err)
	}
	defer func() { _ = stmts.Close() }()

	got, err := stmts.FindFileLookup(ctx, "x.txt", "file", 1, "meta-x")
	if err != nil {
		t.Fatalf("预编译查询 filelookup 失败: %v", err)
	}
	want, err := rowDB.FindFileLookup(ctx, "x.txt", "file", 1, "meta-x")
	if err != nil {
		t.Fatalf("普通查询 filelookup 失败: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("预编译 filelookup 查询=%+v，普通查询=%+v", got, want)
	}

	if _, err := stmts.FindFileLookup(ctx, "missing.txt", "file", 0, "none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("预编译 FindFileLookup 未命中应返回 ErrNotFound，实际 %v", err)
	}
	if _, err := stmts.FindBlockSet(ctx, "missing-hash", 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("预编译 FindBlockSet 未命中应返回 ErrNotFound，实际 %v", err)
	}

	gotBS, err := stmts.FindBlockSet(ctx, "full-hash-c", 4)
	if err != nil {
		t.Fatalf("预编译查询 blockset 失败: %v", err)
	}
	wantBS, err := rowDB.FindBlockSet(ctx, "full-hash-c", 4)
	if err != nil {
		t.Fatalf("普通查询 blockset 失败: %v", err)
	}
	if !reflect.DeepEqual(gotBS, wantBS) {
		t.Fatalf("预编译 blockset 查询=%+v，普通查询=%+v", gotBS, wantBS)
	}
}

func TestBatchInsertRollbackOnPartialFailure(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	// 一个批次内的外键冲突必须让整个调用返回错误；事务回滚后
	// 本批次及其之前批次的插入都不能残留。
	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	v := &RemoteVolume{Name: "dlist-rb.zip", Type: "files", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z"}
	if err := tx.InsertVolume(ctx, v); err != nil {
		t.Fatalf("插入卷失败: %v", err)
	}
	fs := &FileSet{VolumeID: v.ID, Timestamp: "2026-12-08T00:00:00Z", IsFull: true}
	if err := tx.InsertFileSet(ctx, fs); err != nil {
		t.Fatalf("插入版本失败: %v", err)
	}
	ids := make([]int64, 0, 600)
	for i := 0; i < 600; i++ {
		ids = append(ids, int64(i+1)) // 1..600；第 550 号文件不存在
	}
	ids[549] = 999999
	if err := tx.InsertFileSetEntries(ctx, fs.ID, ids); err == nil {
		t.Fatal("批量插入含无效 file_id 应返回错误")
	} else if !strings.Contains(err.Error(), "批量把") {
		t.Fatalf("错误信息缺少中文上下文: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("回滚失败: %v", err)
	}

	if n := testCountRows(t, d, `SELECT COUNT(*) FROM filesetentry`); n != 0 {
		t.Fatalf("回滚后残留 %d 条 filesetentry", n)
	}
	if n := testCountRows(t, d, `SELECT COUNT(*) FROM fileset`); n != 0 {
		t.Fatalf("回滚后残留 %d 条 fileset", n)
	}
	if n := testCountRows(t, d, `SELECT COUNT(*) FROM remotevolume`); n != 0 {
		t.Fatalf("回滚后残留 %d 条 remotevolume", n)
	}
}

func TestBatchInsertLargeBatches(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatalf("开始事务失败: %v", err)
	}
	v := &RemoteVolume{Name: "dlist-large.zip", Type: "files", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z"}
	if err := tx.InsertVolume(ctx, v); err != nil {
		t.Fatalf("插入卷失败: %v", err)
	}
	fs := &FileSet{VolumeID: v.ID, Timestamp: "2026-12-08T00:00:00Z", IsFull: true}
	if err := tx.InsertFileSet(ctx, fs); err != nil {
		t.Fatalf("插入版本失败: %v", err)
	}
	blockVol := &RemoteVolume{Name: "dblock-large.zip", Type: "blocks", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z"}
	if err := tx.InsertVolume(ctx, blockVol); err != nil {
		t.Fatalf("插入块卷失败: %v", err)
	}

	const total = 1203 // 超过两批（500+500+203）
	ids := make([]int64, 0, total)
	for i := 0; i < total; i++ {
		ids = append(ids, int64(i+1))
	}
	// 先插入对应数量的 filelookup，避免外键冲突；同时验证 filelookup 批量插入。
	for i := 0; i < total; i++ {
		f := &FileLookup{
			Path: fmt.Sprintf("f%04d.txt", i), Type: "file", Size: 1,
			MtimeNS: int64(i), MetaHash: fmt.Sprintf("meta-%d", i), MetaJSON: `{}`,
		}
		if err := tx.InsertFileLookup(ctx, f); err != nil {
			t.Fatalf("插入 filelookup 失败: %v", err)
		}
		ids[i] = f.ID
	}

	// 构造一个超过 500 条的数据块 blockset。
	b := &Block{Hash: "large-block", Size: total, VolumeID: blockVol.ID}
	if err := tx.InsertBlock(ctx, b); err != nil {
		t.Fatalf("插入块失败: %v", err)
	}
	bs := &BlockSet{Length: total, FullHash: "large-full-hash"}
	if err := tx.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("插入 blockset 失败: %v", err)
	}
	entries := make([]BlockSetEntry, 0, total)
	listHashes := make([]BlockListHash, 0, total)
	for i := 0; i < total; i++ {
		entries = append(entries, BlockSetEntry{BlockSetID: bs.ID, Idx: i, BlockID: b.ID})
		listHashes = append(listHashes, BlockListHash{BlockSetID: bs.ID, Idx: i, Hash: fmt.Sprintf("list-%d", i)})
	}
	if err := tx.InsertBlockSetEntries(ctx, entries); err != nil {
		t.Fatalf("批量插入 blocksetentry 失败: %v", err)
	}
	if err := tx.InsertBlockListHashes(ctx, listHashes); err != nil {
		t.Fatalf("批量插入 blocklisthash 失败: %v", err)
	}
	if err := tx.InsertFileSetEntries(ctx, fs.ID, ids); err != nil {
		t.Fatalf("批量插入 filesetentry 失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交失败: %v", err)
	}

	if n := testCountRows(t, d, `SELECT COUNT(*) FROM filesetentry WHERE fileset_id = ?`, fs.ID); n != total {
		t.Fatalf("filesetentry 数量 = %d，期望 %d", n, total)
	}
	if n := testCountRows(t, d, `SELECT COUNT(*) FROM blocksetentry WHERE blockset_id = ?`, bs.ID); n != total {
		t.Fatalf("blocksetentry 数量 = %d，期望 %d", n, total)
	}
	if n := testCountRows(t, d, `SELECT COUNT(*) FROM blocklisthash WHERE blockset_id = ?`, bs.ID); n != total {
		t.Fatalf("blocklisthash 数量 = %d，期望 %d", n, total)
	}

	// 校验分批后顺序与 idx 完整：最后一条 idx 必须是 total-1。
	var maxIdx int
	if err := d.db.QueryRowContext(ctx, `SELECT MAX(idx) FROM blocksetentry WHERE blockset_id = ?`, bs.ID).Scan(&maxIdx); err != nil {
		t.Fatalf("读取 blocksetentry 最大 idx 失败: %v", err)
	}
	if maxIdx != total-1 {
		t.Fatalf("blocksetentry 最大 idx = %d，期望 %d", maxIdx, total-1)
	}
	if err := d.db.QueryRowContext(ctx, `SELECT MAX(idx) FROM blocklisthash WHERE blockset_id = ?`, bs.ID).Scan(&maxIdx); err != nil {
		t.Fatalf("读取 blocklisthash 最大 idx 失败: %v", err)
	}
	if maxIdx != total-1 {
		t.Fatalf("blocklisthash 最大 idx = %d，期望 %d", maxIdx, total-1)
	}
}
