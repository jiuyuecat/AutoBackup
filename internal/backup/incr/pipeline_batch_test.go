package incr

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/index"
)

// pipelineLookupsByFileSet 返回版本内的 filelookup，按路径索引。
func pipelineLookupsByFileSet(t *testing.T, db *index.DB, filesetID int64) map[string]index.FileLookup {
	t.Helper()
	lookups, err := db.ListFileLookupsByFileSet(context.Background(), filesetID)
	if err != nil {
		t.Fatalf("读取版本 %d 的文件记录失败: %v", filesetID, err)
	}
	byPath := make(map[string]index.FileLookup, len(lookups))
	for _, lookup := range lookups {
		byPath[lookup.Path] = lookup
	}
	return byPath
}

// TestPipelineBatchRebuildsUnchangedRecordsIdentically 覆盖第二次备份中批量
// 预取 blockset 的路径：10 个未变化文件（单块、多块、空文件、共享 blockset）
// 必须生成与上一版本完全相同的 dlist 记录，并复用同一批 filelookup。
func TestPipelineBatchRebuildsUnchangedRecordsIdentically(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("batch")

	shared := pipelinePattern(200*1024, 21)
	unchanged := map[string][]byte{
		"single.txt":              []byte("hello"),
		"nested/single2.bin":      pipelinePattern(4096, 22),
		"empty.txt":               nil,
		"empty-nested/empty2.txt": {},
		"multi-a.bin":             pipelinePattern(2*1024*1024+512*1024, 23),
		"multi-b.bin":             pipelinePattern(3*1024*1024+17, 24),
		"shared-a.bin":            shared,
		"shared-b.bin":            shared,
		"shared-c.bin":            shared,
		"small-c.txt":             []byte("abc"),
	}
	for path, data := range unchanged {
		h.write(path, data)
	}
	h.write("mutable.txt", []byte("first version"))

	first := h.mustRun(task)
	if !first.NewVersion {
		t.Fatal("首次运行应创建新版本")
	}
	if want := int64(len(unchanged) + 1); first.Files != want {
		t.Fatalf("首次运行文件数 = %d, want %d", first.Files, want)
	}

	db := h.openIndex(task.ID)
	firstSet, firstDList := pipelineFileSetAt(t, db, h.target, 0)
	firstLookups := pipelineLookupsByFileSet(t, db, firstSet.ID)
	firstByPath := pipelineDListMap(firstDList)
	for path := range unchanged {
		if _, ok := firstByPath[path]; !ok {
			t.Fatalf("首次版本缺少文件 %s", path)
		}
	}

	beforeBlocks := len(pipelineVolumeFiles(t, h.target, ".dblock.zip"))

	// 修改一个文件触发新版本，其余 10 个文件保持未变化。
	modified := []byte("second version!")
	h.write("mutable.txt", modified)
	later := time.Date(2030, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(h.source, "mutable.txt"), later, later); err != nil {
		t.Fatalf("修改 mutable.txt mtime 失败: %v", err)
	}

	second := h.mustRun(task)
	if !second.NewVersion {
		t.Fatal("修改文件后应创建新版本")
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dblock.zip")); got <= beforeBlocks {
		t.Fatalf("修改文件后应写出新 dblock: %d -> %d", beforeBlocks, got)
	}

	secondSet, secondDList := pipelineFileSetAt(t, db, h.target, 0)
	secondLookups := pipelineLookupsByFileSet(t, db, secondSet.ID)
	secondByPath := pipelineDListMap(secondDList)

	// 未变化文件的 dlist 记录必须与上一版本逐字段一致。
	for path := range unchanged {
		firstRecord, ok := firstByPath[path]
		if !ok {
			t.Fatalf("首次版本缺少文件 %s", path)
		}
		secondRecord, ok := secondByPath[path]
		if !ok {
			t.Fatalf("新版本缺少文件 %s", path)
		}
		if !reflect.DeepEqual(firstRecord, secondRecord) {
			t.Fatalf("未变化文件 %s 的记录发生变化:\nfirst  = %+v\nsecond = %+v",
				path, firstRecord, secondRecord)
		}
	}

	// 共享 blockset：内容相同的文件在两次版本中都记录同一个 blockhash。
	sharedHash := firstByPath["shared-a.bin"].BlockHash
	if sharedHash == "" {
		t.Fatalf("shared-a.bin 应以 blockhash 记录: %+v", firstByPath["shared-a.bin"])
	}
	for _, path := range []string{"shared-a.bin", "shared-b.bin", "shared-c.bin"} {
		if got := secondByPath[path].BlockHash; got != sharedHash {
			t.Fatalf("%s 的 blockhash = %q, want %q", path, got, sharedHash)
		}
	}
	if firstLookups["shared-a.bin"].BlocksetID == 0 ||
		firstLookups["shared-a.bin"].BlocksetID != firstLookups["shared-b.bin"].BlocksetID ||
		firstLookups["shared-a.bin"].BlocksetID != firstLookups["shared-c.bin"].BlocksetID {
		t.Fatalf("共享内容文件应使用同一 blockset: a=%d b=%d c=%d",
			firstLookups["shared-a.bin"].BlocksetID,
			firstLookups["shared-b.bin"].BlocksetID,
			firstLookups["shared-c.bin"].BlocksetID)
	}

	// 未变化文件复用同一批 filelookup，不因二次备份产生新行。
	for path := range unchanged {
		firstLookup := firstLookups[path]
		secondLookup := secondLookups[path]
		if secondLookup.ID != firstLookup.ID {
			t.Fatalf("未变化文件 %s 的 filelookup ID 变化: %d -> %d",
				path, firstLookup.ID, secondLookup.ID)
		}
		if secondLookup.BlocksetID != firstLookup.BlocksetID || secondLookup.MetaHash != firstLookup.MetaHash {
			t.Fatalf("未变化文件 %s 的索引指纹变化: %+v -> %+v", path, firstLookup, secondLookup)
		}
	}

	want := make(map[string][]byte, len(unchanged)+1)
	for path, data := range unchanged {
		want[path] = data
	}
	want["mutable.txt"] = modified
	pipelineVerifyVersion(t, db, h.target, secondDList, task.Blocksize, want)
}

// TestRecordFromPreviousErrorSemantics 锁定批量预取后未变化文件的记录语义与
// 错误文案，确保与原先逐条调用 GetBlockSet/ListBlockListHashes/
// ListBlockSetEntries/GetBlock 的行为一致。
func TestRecordFromPreviousErrorSemantics(t *testing.T) {
	base := index.FileLookup{
		Path:       "a.txt",
		Type:       "file",
		Size:       100,
		MtimeNS:    123,
		MetaJSON:   `{}`,
		BlocksetID: 7,
	}
	content := func(bs index.BlockSet) map[int64]*index.BlockSetContent {
		return map[int64]*index.BlockSetContent{bs.ID: {BlockSet: bs}}
	}

	t.Run("缺少块序列", func(t *testing.T) {
		_, err := recordFromPrevious(base, map[int64]*index.BlockSetContent{})
		if err == nil || !strings.Contains(err.Error(),
			"读取文件 a.txt 的块序列失败: 块序列 7: 记录不存在") {
			t.Fatalf("错误 = %v", err)
		}
	})

	t.Run("大小不一致", func(t *testing.T) {
		_, err := recordFromPrevious(base, content(index.BlockSet{ID: 7, Length: 50}))
		if err == nil || !strings.Contains(err.Error(),
			"索引库中文件 a.txt 的大小 100 与块序列长度 50 不一致") {
			t.Fatalf("错误 = %v", err)
		}
	})

	t.Run("没有块记录", func(t *testing.T) {
		_, err := recordFromPrevious(base, content(index.BlockSet{ID: 7, Length: 100}))
		if err == nil || !strings.Contains(err.Error(),
			"索引库中文件 a.txt 的块序列长度为 100 但没有块记录") {
			t.Fatalf("错误 = %v", err)
		}
	})

	t.Run("多块缺少 blocklist", func(t *testing.T) {
		blocksets := content(index.BlockSet{ID: 7, Length: 100})
		blocksets[7].Entries = []index.BlockSetBlock{
			{Idx: 0, Block: index.Block{ID: 1, Hash: "b1", Size: 50}},
			{Idx: 1, Block: index.Block{ID: 2, Hash: "b2", Size: 50}},
		}
		_, err := recordFromPrevious(base, blocksets)
		if err == nil || !strings.Contains(err.Error(),
			"索引库中文件 a.txt 有 2 个数据块但缺少 blocklist") {
			t.Fatalf("错误 = %v", err)
		}
	})

	t.Run("单块写 blockhash", func(t *testing.T) {
		blocksets := content(index.BlockSet{ID: 7, Length: 100})
		blocksets[7].Entries = []index.BlockSetBlock{
			{Idx: 0, Block: index.Block{ID: 1, Hash: "single", Size: 100}},
		}
		record, err := recordFromPrevious(base, blocksets)
		if err != nil {
			t.Fatalf("recordFromPrevious: %v", err)
		}
		if record.BlockHash != "single" || len(record.BlockLists) != 0 {
			t.Fatalf("记录 = %+v, want blockhash=single 且无 blocklists", record)
		}
	})

	t.Run("blocklist 优先且保持顺序", func(t *testing.T) {
		blocksets := content(index.BlockSet{ID: 7, Length: 100})
		blocksets[7].ListHashes = []string{"list-0", "list-1"}
		// 存在 blocklist 时不再使用数据块明细，与旧逻辑一致。
		blocksets[7].Entries = []index.BlockSetBlock{
			{Idx: 0, Block: index.Block{ID: 1, Hash: "b1", Size: 50}},
			{Idx: 1, Block: index.Block{ID: 2, Hash: "b2", Size: 50}},
		}
		record, err := recordFromPrevious(base, blocksets)
		if err != nil {
			t.Fatalf("recordFromPrevious: %v", err)
		}
		if record.BlockHash != "" || !reflect.DeepEqual(record.BlockLists, []string{"list-0", "list-1"}) {
			t.Fatalf("记录 = %+v, want blocklists=[list-0 list-1]", record)
		}
	})

	t.Run("非空文件缺少 blockset", func(t *testing.T) {
		lookup := base
		lookup.BlocksetID = 0
		_, err := recordFromPrevious(lookup, nil)
		if err == nil || !strings.Contains(err.Error(),
			"索引库中非空文件 a.txt（100 字节）缺少 blockset") {
			t.Fatalf("错误 = %v", err)
		}
	})

	t.Run("空文件不查询块序列", func(t *testing.T) {
		lookup := base
		lookup.Size = 0
		lookup.BlocksetID = 0
		record, err := recordFromPrevious(lookup, nil)
		if err != nil {
			t.Fatalf("recordFromPrevious: %v", err)
		}
		if record.Size != 0 || record.BlockHash != "" || len(record.BlockLists) != 0 {
			t.Fatalf("记录 = %+v, want 空文件记录", record)
		}
	})
}
