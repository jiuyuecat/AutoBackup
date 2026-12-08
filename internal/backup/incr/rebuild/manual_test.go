package rebuild_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"autobackup/internal/backup/incr/chunk"
	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/rebuild"
	"autobackup/internal/backup/incr/volume"
)

// TestRunHandlesEveryEntryType 用手工构造的卷覆盖空文件、目录、符号链接、
// 单块、多块（两个 blocklist 块）与中文路径，直接核对 blockset.full_hash、
// 块顺序与元数据。
func TestRunHandlesEveryEntryType(t *testing.T) {
	const blocksize = 100
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	taskID := "manual"
	now := time.Date(2026, 12, 8, 4, 5, 6, 0, time.UTC)
	nowFunc := func() time.Time { return now }

	singleData := rebuildPattern(40, 1)
	multiData := rebuildPattern(420, 2)
	chineseData := rebuildPattern(20, 3)

	writer, err := volume.NewBlockWriter(volume.BlockWriterOptions{
		TargetDir:  target,
		TaskID:     taskID,
		Blocksize:  blocksize,
		DblockSize: 1 << 20,
		SourceOS:   "linux",
		Now:        nowFunc,
	})
	if err != nil {
		t.Fatalf("创建数据卷写入器失败: %v", err)
	}

	allRefs := make([]core.BlockRef, 0)
	listItems := make(map[string][]byte)
	addBlock := func(data []byte) core.BlockRef {
		ref := core.BlockRef{Hash: core.HashBase64(data), Size: int64(len(data))}
		if err := writer.Add(ref.Hash, data); err != nil {
			t.Fatalf("写入测试块失败: %v", err)
		}
		allRefs = append(allRefs, ref)
		return ref
	}

	singleRef := addBlock(singleData)
	chineseRef := addBlock(chineseData)

	multiRefs := make([]core.BlockRef, 0)
	for offset := 0; offset < len(multiData); offset += blocksize {
		end := offset + blocksize
		if end > len(multiData) {
			end = len(multiData)
		}
		multiRefs = append(multiRefs, addBlock(multiData[offset:end]))
	}
	blockLists, err := chunk.BuildBlockLists(multiRefs, blocksize)
	if err != nil {
		t.Fatalf("生成 blocklist 失败: %v", err)
	}
	if len(blockLists) != 2 {
		t.Fatalf("blocklist 数量 = %d，期望 2", len(blockLists))
	}
	listHashes := make([]string, 0, len(blockLists))
	for _, list := range blockLists {
		addBlock(list.Data)
		listItems[list.Ref.Hash] = list.Data
		listHashes = append(listHashes, list.Ref.Hash)
	}

	dblock, err := writer.Seal()
	if err != nil {
		t.Fatalf("封数据卷失败: %v", err)
	}
	if _, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
		TargetDir:   target,
		TaskID:      taskID,
		Blocksize:   blocksize,
		SourceOS:    "linux",
		Now:         nowFunc,
		BlockVolume: *dblock,
		Blocks:      allRefs,
		ListItems:   listItems,
	}); err != nil {
		t.Fatalf("写索引卷失败: %v", err)
	}

	records := []volume.FileListRecord{
		{Path: "single.bin", Type: "file", Size: int64(len(singleData)), MtimeNS: 100, Mode: 0o644, BlockHash: singleRef.Hash},
		{Path: "multi.bin", Type: "file", Size: int64(len(multiData)), MtimeNS: 200, Mode: 0o644, BlockLists: listHashes},
		{Path: "empty.txt", Type: "file", Size: 0, MtimeNS: 300, Mode: 0o644},
		{Path: "dir", Type: "dir", Size: 0, MtimeNS: 400, Mode: 0o755},
		{Path: "link", Type: "symlink", Size: 0, MtimeNS: 500, Mode: 0o777, LinkTarget: "single.bin"},
		{Path: "中文.bin", Type: "file", Size: int64(len(chineseData)), MtimeNS: 600, Mode: 0o644, BlockHash: chineseRef.Hash},
	}
	if _, err := volume.WriteFileList(volume.WriteFileListOptions{
		TargetDir: target,
		TaskID:    taskID,
		Timestamp: now,
		Blocksize: blocksize,
		SourceOS:  "linux",
		Now:       nowFunc,
		FileSet: volume.FileSetInfo{
			FileCount: 4,
			TotalSize: int64(len(singleData) + len(multiData) + len(chineseData)),
			IsFull:    true,
		},
		Files: records,
	}); err != nil {
		t.Fatalf("写清单卷失败: %v", err)
	}

	indexPath := filepath.Join(root, "rebuild", taskID+".db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: taskID, TargetDir: target, IndexPath: indexPath, Now: nowFunc,
	})
	if err != nil {
		t.Fatalf("重建失败: %v", err)
	}
	if report.Versions != 1 || report.Files != 4 {
		t.Fatalf("Report = %+v，期望 1 个版本、4 个文件", report)
	}

	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开重建库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	fileset, err := db.LatestFileSet(ctx)
	if err != nil {
		t.Fatalf("读取版本失败: %v", err)
	}
	lookups, err := db.ListFileLookupsByFileSet(ctx, fileset.ID)
	if err != nil {
		t.Fatalf("读取文件记录失败: %v", err)
	}
	byPath := make(map[string]index.FileLookup, len(lookups))
	for _, lookup := range lookups {
		byPath[lookup.Path] = lookup
	}

	if link := byPath["link"]; link.Type != "symlink" || link.Size != 0 ||
		link.LinkTarget != "single.bin" || link.BlocksetID != 0 {
		t.Fatalf("符号链接记录不正确: %+v", link)
	}
	if dir := byPath["dir"]; dir.Type != "dir" || dir.Size != 0 || dir.BlocksetID != 0 {
		t.Fatalf("目录记录不正确: %+v", dir)
	}
	if empty := byPath["empty.txt"]; empty.Type != "file" || empty.Size != 0 || empty.BlocksetID != 0 {
		t.Fatalf("空文件记录不正确: %+v", empty)
	}

	checkSingle := func(path string, data []byte, ref core.BlockRef) {
		t.Helper()
		lookup := byPath[path]
		blockSet, err := db.GetBlockSet(ctx, lookup.BlocksetID)
		if err != nil {
			t.Fatalf("读取 %s 的块序列失败: %v", path, err)
		}
		if blockSet.Length != int64(len(data)) || blockSet.FullHash != ref.Hash {
			t.Fatalf("%s 块序列 = %+v，期望长度 %d、full_hash %s",
				path, blockSet, len(data), ref.Hash)
		}
		entries, err := db.ListBlockSetEntries(ctx, blockSet.ID)
		if err != nil || len(entries) != 1 {
			t.Fatalf("%s 块序列条目 = %v, err = %v", path, entries, err)
		}
	}
	checkSingle("single.bin", singleData, singleRef)
	checkSingle("中文.bin", chineseData, chineseRef)

	multi := byPath["multi.bin"]
	blockSet, err := db.GetBlockSet(ctx, multi.BlocksetID)
	if err != nil {
		t.Fatalf("读取多块文件块序列失败: %v", err)
	}
	if blockSet.Length != int64(len(multiData)) {
		t.Fatalf("多块文件长度 = %d，期望 %d", blockSet.Length, len(multiData))
	}
	if want := core.HashBase64(multiData); blockSet.FullHash != want {
		t.Fatalf("多块文件 full_hash = %s，期望 %s", blockSet.FullHash, want)
	}
	entries, err := db.ListBlockSetEntries(ctx, blockSet.ID)
	if err != nil {
		t.Fatalf("读取多块文件块顺序失败: %v", err)
	}
	if len(entries) != len(multiRefs) {
		t.Fatalf("多块文件数据块数 = %d，期望 %d", len(entries), len(multiRefs))
	}
	for i, entry := range entries {
		block, err := db.GetBlock(ctx, entry.BlockID)
		if err != nil {
			t.Fatalf("读取第 %d 个块失败: %v", i, err)
		}
		if block.Hash != multiRefs[i].Hash || block.Size != multiRefs[i].Size {
			t.Fatalf("第 %d 个块 = %s/%d，期望 %s/%d",
				i, block.Hash, block.Size, multiRefs[i].Hash, multiRefs[i].Size)
		}
	}
	hashes, err := db.ListBlockListHashes(ctx, blockSet.ID)
	if err != nil {
		t.Fatalf("读取 blocklist 记录失败: %v", err)
	}
	if len(hashes) != len(listHashes) {
		t.Fatalf("blocklist 数 = %d，期望 %d", len(hashes), len(listHashes))
	}
	for i, hash := range hashes {
		if hash.Hash != listHashes[i] {
			t.Fatalf("第 %d 个 blocklist = %s，期望 %s", i, hash.Hash, listHashes[i])
		}
	}
}

// TestRunCancelledDuringWrite 在索引库创建后取消 ctx，验证清理逻辑。
func TestRunCancelledDuringWrite(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("a.txt", rebuildPattern(1000, 1))
	h.run()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := true
	indexPath := filepath.Join(h.root, "cancel-during.db")
	_, err := rebuild.Run(ctx, rebuild.Options{
		TaskID:    h.task.ID,
		TargetDir: h.target,
		IndexPath: indexPath,
		Now: func() time.Time {
			if first {
				first = false
				cancel()
			}
			return rebuildTestNow()
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("预期 context.Canceled，实际 err = %v", err)
	}
	rebuildAssertIndexRemoved(t, indexPath)
}
