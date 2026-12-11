package incr

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"

	_ "modernc.org/sqlite"
)

// pipelineSetupBatchQueryScenario 构造一个包含重复内容、空文件、目录、多块
// 文件的源目录，返回期望的内容映射。
func pipelineSetupBatchQueryScenario(t *testing.T, h *pipelineHarness) map[string][]byte {
	t.Helper()
	shared := pipelinePattern(300*1024, 41)
	files := map[string][]byte{
		"single.txt":            []byte("hello batch query"),
		"shared-a.bin":          shared,
		"shared-b.bin":          shared,
		"empty.txt":             nil,
		"multi.bin":             pipelinePattern(2*1024*1024+1234, 42),
		"dir with space/中文.txt": pipelinePattern(4096, 43),
	}
	for path, data := range files {
		h.write(path, data)
	}
	h.mkdir("empty-dir")
	// 固定 mtime：两次运行用不同的临时目录，但必须产生完全相同的元数据
	// 指纹，才能逐字节比较 filelookup。
	fixed := time.Date(2026, 12, 9, 10, 11, 12, 0, time.UTC)
	for path := range files {
		if err := os.Chtimes(h.source+string(os.PathSeparator)+path, fixed, fixed); err != nil {
			t.Fatalf("固定 %s 的 mtime 失败: %v", path, err)
		}
	}
	for _, dir := range []string{"empty-dir", "dir with space"} {
		if err := os.Chtimes(h.source+string(os.PathSeparator)+dir, fixed, fixed); err != nil {
			t.Fatalf("固定 %s 的 mtime 失败: %v", dir, err)
		}
	}
	return files
}

// pipelineOpenRawDB 用标准 database/sql 直接打开测试索引库，供逐表比对使用
// （测试位于 incr 包，无法访问 index.DB 的私有连接）。
func pipelineOpenRawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// pipelineQueryRows 执行查询并把每行的各列转为字符串，逐字节比较用。
func pipelineQueryRows(t *testing.T, db *sql.DB, query string) [][]string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("查询失败 %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("读取列名失败: %v", err)
	}
	var out [][]string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("扫描行失败: %v", err)
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			row[i] = fmt.Sprintf("%v", v)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历结果失败: %v", err)
	}
	return out
}

// TestCommitFileSetBatchMatchesSerial 验证批量预加载路径与禁用预加载的
// 串行路径产出的索引库完全一致（含 ID、blockset/filelookup 关系、清单）。
func TestCommitFileSetBatchMatchesSerial(t *testing.T) {
	build := func(t *testing.T, id string, disable bool) (*pipelineHarness, map[string][]byte, string) {
		t.Helper()
		h := pipelineNewHarness(t)
		task := h.task(id)
		want := pipelineSetupBatchQueryScenario(t, h)

		old := commitPreloadDisabledForTest
		SetCommitPreloadDisabledForTest(disable)
		t.Cleanup(func() { SetCommitPreloadDisabledForTest(old) })
		h.mustRun(task)
		return h, want, h.dbPath(id)
	}

	serialH, serialWant, serialPath := build(t, "batch-query-serial", true)
	batchH, batchWant, batchPath := build(t, "batch-query-batch", false)
	if !reflect.DeepEqual(batchWant, serialWant) {
		t.Fatal("两次运行的输入不一致")
	}

	serialDB := pipelineOpenRawDB(t, serialPath)
	batchDB := pipelineOpenRawDB(t, batchPath)

	// 逐表比对所有与版本提交相关的记录（含 AUTOINCREMENT 产生的 ID）。
	compare := func(table, query string) {
		t.Helper()
		serialRows := pipelineQueryRows(t, serialDB, query)
		batchRows := pipelineQueryRows(t, batchDB, query)
		if !reflect.DeepEqual(batchRows, serialRows) {
			t.Fatalf("表 %s 批量与串行结果不一致:\n串行=%v\n批量=%v", table, serialRows, batchRows)
		}
	}

	compare("filelookup", `SELECT id, path, type, size, mtime_ns, meta_hash, meta_json, ifnull(blockset_id,0), ifnull(link_target,'') FROM filelookup ORDER BY id`)
	compare("blockset", `SELECT id, length, full_hash FROM blockset ORDER BY id`)
	compare("blocksetentry", `SELECT blockset_id, idx, block_id FROM blocksetentry ORDER BY blockset_id, idx`)
	compare("blocklisthash", `SELECT blockset_id, idx, hash FROM blocklisthash ORDER BY blockset_id, idx`)
	compare("filesetentry", `SELECT fileset_id, file_id FROM filesetentry ORDER BY fileset_id, file_id`)
	compare("fileset", `SELECT id, volume_id, timestamp, file_count, total_size, is_full, source_os FROM fileset ORDER BY id`)

	// 批量路径应能正确恢复全部内容。
	idxDB := batchH.openIndex("batch-query-batch")
	_, dlist := pipelineFileSetAt(t, idxDB, batchH.target, 0)
	pipelineVerifyVersion(t, idxDB, batchH.target, dlist, batchH.task("x").Blocksize, batchWant)
	_ = serialH
}

// TestCommitFileSetUsesBatchQueries 统计单条 DAO 查询次数：在第二次备份中，
// 所有变化文件都命中已有 blockset 与 filelookup，批量预加载后单条查询次数
// 必须保持为 0（禁用预加载的同场景会随文件数增长）。
func TestCommitFileSetUsesBatchQueries(t *testing.T) {
	runSecond := func(t *testing.T, disable bool) int64 {
		t.Helper()
		h := pipelineNewHarness(t)
		task := h.task("batch-query-count")
		const fileCount = 12
		for i := 0; i < fileCount; i++ {
			h.write(fmt.Sprintf("f%02d.txt", i), pipelinePattern(2048, 50+i))
		}
		h.mustRun(task) // 首次：全部新建，不统计

		var flCount, bsCount int64
		index.SetFindFileLookupHookForTest(func() { atomic.AddInt64(&flCount, 1) })
		index.SetFindBlockSetHookForTest(func() { atomic.AddInt64(&bsCount, 1) })
		t.Cleanup(func() {
			index.SetFindFileLookupHookForTest(nil)
			index.SetFindBlockSetHookForTest(nil)
		})

		old := commitPreloadDisabledForTest
		SetCommitPreloadDisabledForTest(disable)
		t.Cleanup(func() { SetCommitPreloadDisabledForTest(old) })

		// 修改全部文件的 mtime 触发新一轮备份；内容仍与首次相同，因此
		// blockset/filelookup 都在批量预加载中命中。
		for i := 0; i < fileCount; i++ {
			path := fmt.Sprintf("f%02d.txt", i)
			later := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
			if err := os.Chtimes(h.source+string(os.PathSeparator)+path, later, later); err != nil {
				t.Fatalf("修改 mtime 失败: %v", err)
			}
		}
		h.mustRun(task)
		return flCount + bsCount
	}

	serial := runSecond(t, true)
	if serial == 0 {
		t.Fatal("禁用预加载时应至少发生一次单条查询")
	}
	batch := runSecond(t, false)
	if batch != 0 {
		t.Fatalf("批量预加载后单条查询次数 = %d, want 0（禁用时 %d）", batch, serial)
	}
}

// TestCommitFileSetUniqueConflictRollback 验证唯一约束冲突时整个事务回滚：
// 两条 processed 记录共享相同的 filelookup 唯一键，第二次插入触发
// ux_filelookup 冲突，事务回滚后索引库不留任何新增记录。
func TestCommitFileSetUniqueConflictRollback(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("conflict-rollback")
	h.write("a.txt", []byte("conflict content"))
	h.mustRun(task)

	db := h.openIndex(task.ID)
	rawDB := pipelineOpenRawDB(t, h.dbPath(task.ID))
	beforeLookups := pipelineQueryRows(t, rawDB, `SELECT COUNT(*) FROM filelookup`)
	beforeSets := pipelineQueryRows(t, rawDB, `SELECT COUNT(*) FROM blockset`)
	beforeEntries := pipelineQueryRows(t, rawDB, `SELECT COUNT(*) FROM blocksetentry`)

	// 直接构造最小 run：两条记录路径/元信息完全一致，但内容不同，
	// 因此 blockset 会是两个不同的新行，而 filelookup key 相同。
	content := func(fullHash string, data []byte) core.FileContent {
		return core.FileContent{
			Length:   int64(len(data)),
			FullHash: fullHash,
			Blocks:   []core.BlockRef{{Hash: fullHash, Size: int64(len(data))}},
		}
	}
	entry := core.Entry{Path: "dup.txt", Meta: fsutil.Meta{Type: "file", Size: 4}, MetaHash: "same-meta"}

	r := &run{
		p:         h.p,
		task:      task,
		source:    h.source,
		target:    h.target,
		startedAt: pipelineTestClock().Add(time.Hour),
		db:        db,
		fileIDs:   make(map[string]int64),
		journal:   newPendingJournal(h.target, task.ID, nil),
		blocks:    make(map[blockKey]*pendingBlock),
		processed: []*pendingFile{
			{entry: entry, content: content("hash-A", []byte("aaaa"))},
			{entry: entry, content: content("hash-B", []byte("bbbb"))},
		},
	}
	sealed := &volume.SealedVolume{Name: "conflict.dlist.zip", Path: "conflict.dlist.zip", Hash: "h", Size: 1}
	if err := r.commitFileSet(nil, 0, 0, sealed); err == nil {
		t.Fatal("重复 filelookup key 应触发唯一冲突并返回错误")
	}

	if got := pipelineQueryRows(t, rawDB, `SELECT COUNT(*) FROM filelookup`); !reflect.DeepEqual(got, beforeLookups) {
		t.Fatalf("回滚后 filelookup 数量变化: %v -> %v", beforeLookups, got)
	}
	if got := pipelineQueryRows(t, rawDB, `SELECT COUNT(*) FROM blockset`); !reflect.DeepEqual(got, beforeSets) {
		t.Fatalf("回滚后 blockset 数量变化: %v -> %v", beforeSets, got)
	}
	if got := pipelineQueryRows(t, rawDB, `SELECT COUNT(*) FROM blocksetentry`); !reflect.DeepEqual(got, beforeEntries) {
		t.Fatalf("回滚后 blocksetentry 数量变化: %v -> %v", beforeEntries, got)
	}
}
