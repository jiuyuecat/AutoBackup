package incr

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"sort"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/scan"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

// TestFindProcessedAndIsChangedPath 覆盖去掉 added/changed/staged map 后，
// 用 r.processed 二分查找替代的语义：存在、不存在、读取失败被跳过（不在
// processed 中）三种情况。
func TestFindProcessedAndIsChangedPath(t *testing.T) {
	paths := []string{"a.txt", "b.txt", "dir/c.txt", "中文 文件.txt", "z.txt"}
	processed := make([]*pendingFile, 0, len(paths))
	for _, p := range paths {
		processed = append(processed, &pendingFile{entry: core.Entry{Path: p}})
	}
	// 按 Path 升序（processChanges 的保障）。
	sort.Slice(processed, func(i, j int) bool { return processed[i].entry.Path < processed[j].entry.Path })
	r := &run{
		processed: processed,
		changes: scan.Changes{
			Added:   []core.Entry{{Path: "b.txt"}, {Path: "new.txt"}},
			Changed: []core.Entry{{Path: "dir/c.txt"}},
		},
	}
	sort.Slice(r.changes.Added, func(i, j int) bool { return r.changes.Added[i].Path < r.changes.Added[j].Path })
	sort.Slice(r.changes.Changed, func(i, j int) bool { return r.changes.Changed[i].Path < r.changes.Changed[j].Path })

	for _, p := range paths {
		pf := r.findProcessed(p)
		if pf == nil || pf.entry.Path != p {
			t.Fatalf("findProcessed(%q) = %v, want 命中", p, pf)
		}
	}
	for _, p := range []string{"", "a", "a.txt0", "b.txt ", "zz.txt", "中文"} {
		if pf := r.findProcessed(p); pf != nil {
			t.Fatalf("findProcessed(%q) 误命中 %s", p, pf.entry.Path)
		}
	}

	for _, p := range []string{"b.txt", "new.txt", "dir/c.txt"} {
		if !r.isChangedPath(p) {
			t.Fatalf("isChangedPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"a.txt", "z.txt", "中文 文件.txt", "missing.txt"} {
		if r.isChangedPath(p) {
			t.Fatalf("isChangedPath(%q) = true, want false", p)
		}
	}

	// 读取失败被跳过的变化文件：在 changes 中但不在 processed 中。
	if pf := r.findProcessed("new.txt"); pf != nil {
		t.Fatal("读取失败跳过的文件不应出现在 processed 中")
	}
	if !r.isChangedPath("new.txt") {
		t.Fatal("读取失败跳过的文件仍属于变化条目")
	}
}

// TestUnchangedLookupKeys 验证从 old 清单抽取未变化键的正确性：按 Path 升序、
// 排除 Added/Changed/Deleted、携带 BlocksetID 供批量回查。
func TestUnchangedLookupKeys(t *testing.T) {
	previous := []scan.PreviousEntry{
		{Path: "a", Type: "file", Size: 1, MetaHash: "h1", BlocksetID: 10},
		{Path: "b", Type: "file", Size: 2, MetaHash: "h2", BlocksetID: 20},
		{Path: "c", Type: "dir", Size: 0, MetaHash: "h3", BlocksetID: 0},
		{Path: "d", Type: "file", Size: 4, MetaHash: "h4", BlocksetID: 40},
	}
	changes := scan.Changes{
		Added:   []core.Entry{{Path: "e"}},
		Changed: []core.Entry{{Path: "b"}},
		Deleted: []scan.PreviousEntry{{Path: "c", Type: "dir", MetaHash: "h3"}},
	}
	got := unchangedLookupKeys(previous, changes)
	want := []index.FileLookupKey{
		{Path: "a", Type: "file", BlocksetID: 10, MetaHash: "h1"},
		{Path: "d", Type: "file", BlocksetID: 40, MetaHash: "h4"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unchangedLookupKeys = %+v, want %+v", got, want)
	}
}

// TestBuildFileListBatchOver500 覆盖大批次未变化文件（>500）：首次备份 1200 个
// 文件，第二次只改一个文件，新版本的 dlist 必须包含全部文件且内容逐字节一致，
// 验证 ListFileLookupsByKeys 的 500 分批回查正确。
func TestBuildFileListBatchOver500(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("batch-over-500")
	const total = 1200
	want := make(map[string][]byte, total)
	for i := 0; i < total; i++ {
		path := fmt.Sprintf("files/f%04d.txt", i)
		want[path] = pipelinePattern(64, i)
		h.write(path, want[path])
	}

	h.mustRun(task) // 首次：全部新增
	changedPath := "files/f0000.txt"
	want[changedPath] = pipelinePattern(64, 9999)
	h.write(changedPath, want[changedPath])
	// 固定一个与首次不同的 mtime，确保 MetaHash 变化、该文件被识别为 Changed。
	later := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(h.source+string(os.PathSeparator)+changedPath, later, later); err != nil {
		t.Fatalf("修改 mtime 失败: %v", err)
	}
	h.mustRun(task) // 第二次：1199 个未变化文件需分批回查

	db := h.openIndex(task.ID)
	// ListFileSets 按 timestamp DESC 排序，position 0 是最新版本。
	_, dlist := pipelineFileSetAt(t, db, h.target, 0)
	// dlist 记录含 1 个 files/ 目录 + 1200 个文件。
	if len(dlist.Files) != total+1 {
		t.Fatalf("新版本 dlist 记录数 = %d, want %d", len(dlist.Files), total+1)
	}
	// pipelineVerifyVersion 同时校验 FileSet.FileCount/TotalSize 与每个文件
	// 的逐字节内容，等价于恢复后的逐字节一致检查。
	pipelineVerifyVersion(t, db, h.target, dlist, task.Blocksize, want)
}

// TestBuildFileListMatchesStagedReference 用直接构造的 run 对拍：生产实现
// （processed 二分 + 批量回查）与保留 staged/added map 的参考实现生成的
// FileListRecord 逐字节一致。覆盖未变化文件、特殊字符路径、多块文件。
func TestBuildFileListMatchesStagedReference(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("dlist-reference")
	files := map[string][]byte{
		"plain.txt": pipelinePattern(10, 1),
		"中文 空格.txt": pipelinePattern(20, 2),
		"dir/a.txt": pipelinePattern(30, 3),
		"empty.txt": {},
		"multi.bin": pipelinePattern(2*1024*1024+7, 4),
	}
	for p, d := range files {
		h.write(p, d)
	}
	h.mkdir("empty-dir")
	h.mustRun(task)

	// 第二次：一个新文件、一个修改、一个删除，确保 r.changes 与上一版本齐全。
	files["new.txt"] = pipelinePattern(40, 5)
	files["plain.txt"] = pipelinePattern(10, 6)
	delete(files, "dir/a.txt")
	for p, d := range files {
		h.write(p, d)
	}
	if err := os.Remove(h.source + string(os.PathSeparator) + "dir" + string(os.PathSeparator) + "a.txt"); err != nil {
		t.Fatalf("删除文件失败: %v", err)
	}
	h.mustRun(task)

	db := h.openIndex(task.ID)
	ctx := context.Background()
	// ListFileSets 按 timestamp DESC 排序，position 1 是上一版本。
	filesets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(filesets) < 2 {
		t.Fatalf("应有至少两个版本，实际 %d", len(filesets))
	}
	lookups, err := db.ListFileLookupsByFileSet(ctx, filesets[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]index.FileLookupKey, 0, len(lookups))
	byPath := make(map[string]index.FileLookup, len(lookups))
	for _, l := range lookups {
		keys = append(keys, l.Key())
		byPath[l.Path] = l
	}
	batch, err := db.ListFileLookupsByKeys(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}

	blocksetIDs := make([]int64, 0, len(lookups))
	for _, l := range lookups {
		if l.BlocksetID != 0 {
			blocksetIDs = append(blocksetIDs, l.BlocksetID)
		}
	}
	blocksets, err := db.GetBlockSetContents(ctx, blocksetIDs)
	if err != nil {
		t.Fatal(err)
	}

	// 参考实现：保留 staged map，逐条用 recordFromPrevious 生成记录。
	wantRecords := make([]volume.FileListRecord, 0, len(lookups))
	for _, l := range lookups {
		rec, err := recordFromPrevious(*batch[l.Key()], blocksets)
		if err != nil {
			t.Fatal(err)
		}
		wantRecords = append(wantRecords, rec)
	}

	// 生产实现：当前路径集合就是上一版本路径集合（全部视为未变化），
	// processed 为空；验证 buildFileList 输出与参考实现逐字节一致。
	current := make([]core.Entry, 0, len(lookups))
	for _, l := range lookups {
		current = append(current, core.Entry{Path: l.Path})
	}
	r := &run{
		p:             h.p,
		task:          task,
		target:        h.target,
		db:            db,
		current:       current,
		unchangedKeys: keys,
	}
	gotRecords, _, _, err := r.buildFileList(ctx)
	if err != nil {
		t.Fatalf("buildFileList 失败: %v", err)
	}
	if !reflect.DeepEqual(gotRecords, wantRecords) {
		t.Fatalf("buildFileList 与参考实现不一致:\n got=%+v\nwant=%+v", gotRecords, wantRecords)
	}
}

// TestMetaHashMatchesOnTheFlyMetaJSON 验证写库时现场生成的 MetaJSON 的哈希
// 等于扫描阶段存的 MetaHash（core.MetaJSON 的契约）。
func TestMetaHashMatchesOnTheFlyMetaJSON(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("meta-hash-consistency")
	h.write("a.txt", []byte("hello"))
	h.mkdir("dir")
	h.mustRun(task)

	raw := pipelineOpenRawDB(t, h.dbPath(task.ID))
	rows := pipelineQueryRows(t, raw, `SELECT path, meta_hash, meta_json FROM filelookup`)
	if len(rows) == 0 {
		t.Fatal("库中没有 filelookup 记录")
	}
	for _, row := range rows {
		metaHash, metaJSON := row[1], row[2]
		if got := core.HashBase64([]byte(metaJSON)); got != metaHash {
			t.Fatalf("文件 %s 的 MetaHash=%s 与现场 MetaJSON 哈希=%s 不一致",
				row[0], metaHash, got)
		}
	}

	// 系统元数据参与序列化后也必须一致。
	meta := fsutil.Meta{Type: "file", Size: 5, MtimeNS: 12345, Mode: 0o644, UID: 1000, GID: 1000}
	jsonText, hash, err := core.MetaJSON(meta)
	if err != nil {
		t.Fatal(err)
	}
	if core.HashBase64([]byte(jsonText)) != hash {
		t.Fatal("core.MetaJSON 的 json/hash 不一致")
	}
}
