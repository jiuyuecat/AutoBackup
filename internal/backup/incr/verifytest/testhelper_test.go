package verifytest

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
)

const (
	verifyTestTaskID    = "vtask"
	verifyTestBlocksize = 64 * 1024
)

var verifyTestNow = time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)

func verifyTestNowFunc() time.Time { return verifyTestNow }

// verifyTestEnv 是一个手工构造的合法增量版本。
type verifyTestEnv struct {
	task          config.Task
	indexPath     string
	target        string
	dblock        *volume.SealedVolume
	dindex        *volume.SealedVolume
	dlist         *volume.SealedVolume
	dataBlocks    []core.BlockRef
	blockListHash string
	totalBlocks   int
	filesetID     int64
}

type verifyTestOptions struct {
	extraBlocks [][]byte // 只写入 dblock/block 表、不被任何块序列引用的块
}

// verifyBuildEnv 用 index/volume 的公开 API 构造一个合法版本：
// 单块文件、多块文件、空文件、目录、符号链接，以及一个 dblock/dindex/dlist。
func verifyBuildEnv(t *testing.T, opts verifyTestOptions) *verifyTestEnv {
	t.Helper()

	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	indexDir := filepath.Join(root, "index")
	task := config.Task{ID: verifyTestTaskID, TargetPath: target}

	singleData := []byte("hello single block content")
	multiData := make([]byte, 0, 2*verifyTestBlocksize+1000)
	multiData = append(multiData, verifyBlockData(1, verifyTestBlocksize)...)
	multiData = append(multiData, verifyBlockData(2, verifyTestBlocksize)...)
	multiData = append(multiData, verifyBlockData(3, 1000)...)

	writer, err := volume.NewBlockWriter(volume.BlockWriterOptions{
		TargetDir:  target,
		TaskID:     task.ID,
		Blocksize:  verifyTestBlocksize,
		DblockSize: 1 << 30,
		SourceOS:   "linux",
		Now:        verifyTestNowFunc,
	})
	if err != nil {
		t.Fatalf("创建数据卷写入器失败: %v", err)
	}

	added := make(map[string]bool)
	allRefs := make([]core.BlockRef, 0)
	addBlock := func(data []byte) core.BlockRef {
		ref := core.BlockRef{Hash: core.HashBase64(data), Size: int64(len(data))}
		if !added[ref.Hash] {
			if err := writer.Add(ref.Hash, data); err != nil {
				t.Fatalf("写入测试块失败: %v", err)
			}
			added[ref.Hash] = true
			allRefs = append(allRefs, ref)
		}
		return ref
	}

	singleBlocks := []core.BlockRef{addBlock(singleData)}
	multiBlocks := make([]core.BlockRef, 0, 3)
	for _, chunk := range verifyChunkData(multiData, verifyTestBlocksize) {
		multiBlocks = append(multiBlocks, addBlock(chunk))
	}
	blockListData := verifyBlockListData(t, multiBlocks)
	blockListRef := addBlock(blockListData)
	for _, data := range opts.extraBlocks {
		addBlock(data)
	}

	dblock, err := writer.Seal()
	if err != nil {
		t.Fatalf("封数据卷失败: %v", err)
	}

	dindex, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
		TargetDir:   target,
		TaskID:      task.ID,
		Blocksize:   verifyTestBlocksize,
		SourceOS:    "linux",
		Now:         verifyTestNowFunc,
		BlockVolume: *dblock,
		Blocks:      allRefs,
		ListItems:   map[string][]byte{blockListRef.Hash: blockListData},
	})
	if err != nil {
		t.Fatalf("写索引卷失败: %v", err)
	}

	totalSize := int64(len(singleData) + len(multiData))
	records := []volume.FileListRecord{
		{
			Path: "single.txt", Type: "file", Size: int64(len(singleData)),
			MtimeNS: 1765000000123000000, Mode: 0o644, UID: 1000, GID: 1000,
			BlockHash: singleBlocks[0].Hash,
		},
		{
			Path: "multi.bin", Type: "file", Size: int64(len(multiData)),
			MtimeNS: 1765000000123000000, Mode: 0o644, UID: 1000, GID: 1000,
			BlockLists: []string{blockListRef.Hash},
		},
		{
			Path: "empty.txt", Type: "file", Size: 0,
			MtimeNS: 1765000000123000000, Mode: 0o644, UID: 1000, GID: 1000,
		},
		{
			Path: "empty-blockset.txt", Type: "file", Size: 0,
			MtimeNS: 1765000000123000000, Mode: 0o644, UID: 1000, GID: 1000,
		},
		{
			Path: "dir", Type: "dir", Size: 0,
			MtimeNS: 1765000000123000000, Mode: 0o755, UID: 1000, GID: 1000,
		},
		{
			Path: "link", Type: "symlink", Size: 0,
			MtimeNS: 1765000000123000000, Mode: 0o777, UID: 1000, GID: 1000,
			LinkTarget: "single.txt",
		},
	}
	// 与 pipeline 一致：file_count/total_size 只统计普通文件；目录与符号链接
	// 仍各占一条 filelist/filelookup 记录。
	fileCount := int64(4)
	dlist, err := volume.WriteFileList(volume.WriteFileListOptions{
		TargetDir: target,
		TaskID:    task.ID,
		Timestamp: verifyTestNow,
		Blocksize: verifyTestBlocksize,
		SourceOS:  "linux",
		Now:       verifyTestNowFunc,
		FileSet: volume.FileSetInfo{
			FileCount: fileCount,
			TotalSize: totalSize,
			IsFull:    true,
		},
		Files: records,
	})
	if err != nil {
		t.Fatalf("写清单卷失败: %v", err)
	}

	indexPath := filepath.Join(indexDir, task.ID+".db")
	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = db.Close()
		}
	})
	ctx := context.Background()

	for key, value := range map[string]string{
		"format_version": "1",
		"task_id":        task.ID,
		"blocksize":      fmt.Sprintf("%d", verifyTestBlocksize),
		"hash_algorithm": core.HashAlgorithm,
		"compression":    core.Compression,
		"created_at":     verifyTestNow.UTC().Format(time.RFC3339),
	} {
		if err := db.SetConfig(ctx, key, value); err != nil {
			t.Fatalf("写入配置 %s 失败: %v", key, err)
		}
	}

	createdAt := verifyTestNow.UTC().Format(time.RFC3339)
	dblockVol := &index.RemoteVolume{
		Name: dblock.Name, Type: "blocks", Size: dblock.Size, Hash: dblock.Hash,
		State: "uploaded", CreatedAt: createdAt,
	}
	dindexVol := &index.RemoteVolume{
		Name: dindex.Name, Type: "index", Size: dindex.Size, Hash: dindex.Hash,
		State: "uploaded", CreatedAt: createdAt,
	}
	dlistVol := &index.RemoteVolume{
		Name: dlist.Name, Type: "files", Size: dlist.Size, Hash: dlist.Hash,
		State: "uploaded", CreatedAt: createdAt,
	}
	for _, vol := range []*index.RemoteVolume{dblockVol, dindexVol, dlistVol} {
		if err := db.InsertVolume(ctx, vol); err != nil {
			t.Fatalf("写入卷记录 %s 失败: %v", vol.Name, err)
		}
	}

	blockIDs := make(map[string]int64, len(allRefs))
	for _, ref := range allRefs {
		block := &index.Block{Hash: ref.Hash, Size: ref.Size, VolumeID: dblockVol.ID}
		if err := db.InsertBlock(ctx, block); err != nil {
			t.Fatalf("写入块 %s 失败: %v", ref.Hash, err)
		}
		blockIDs[ref.Hash] = block.ID
	}

	insertBlockSet := func(length int64, fullHash string, blocks []core.BlockRef, blockListHash string) int64 {
		bs := &index.BlockSet{Length: length, FullHash: fullHash}
		if err := db.InsertBlockSet(ctx, bs); err != nil {
			t.Fatalf("写入块序列失败: %v", err)
		}
		for i, ref := range blocks {
			if err := db.InsertBlockSetEntry(ctx, bs.ID, i, blockIDs[ref.Hash]); err != nil {
				t.Fatalf("写入块序列条目失败: %v", err)
			}
		}
		if blockListHash != "" {
			if err := db.InsertBlockListHash(ctx, bs.ID, 0, blockListHash); err != nil {
				t.Fatalf("写入 blocklist 失败: %v", err)
			}
		}
		return bs.ID
	}
	singleBS := insertBlockSet(int64(len(singleData)), core.HashBase64(singleData), singleBlocks, "")
	multiBS := insertBlockSet(int64(len(multiData)), core.HashBase64(multiData), multiBlocks, blockListRef.Hash)
	emptyBS := insertBlockSet(0, core.HashBase64(nil), nil, "")

	insertLookup := func(path, typ string, size int64, blocksetID int64, linkTarget string) int64 {
		meta := fsutil.Meta{
			Type: typ, Size: size, MtimeNS: 1765000000123000000, Mode: 0o644,
			UID: 1000, GID: 1000, LinkTarget: linkTarget,
		}
		if typ == "dir" {
			meta.Mode = 0o755
		}
		if typ == "symlink" {
			meta.Mode = 0o777
		}
		metaJSON, metaHash, err := core.MetaJSON(meta)
		if err != nil {
			t.Fatalf("编码元数据失败: %v", err)
		}
		lookup := &index.FileLookup{
			Path: path, Type: typ, Size: size, MtimeNS: meta.MtimeNS,
			MetaHash: metaHash, MetaJSON: metaJSON, BlocksetID: blocksetID,
			LinkTarget: linkTarget,
		}
		if err := db.InsertFileLookup(ctx, lookup); err != nil {
			t.Fatalf("写入文件记录 %s 失败: %v", path, err)
		}
		return lookup.ID
	}
	lookupIDs := []int64{
		insertLookup("empty.txt", "file", 0, 0, ""),
		insertLookup("empty-blockset.txt", "file", 0, emptyBS, ""),
		insertLookup("dir", "dir", 0, 0, ""),
		insertLookup("link", "symlink", 0, 0, "single.txt"),
		insertLookup("multi.bin", "file", int64(len(multiData)), multiBS, ""),
		insertLookup("single.txt", "file", int64(len(singleData)), singleBS, ""),
	}

	fileset := &index.FileSet{
		VolumeID: dlistVol.ID, Timestamp: verifyTestNow.UTC().Format(time.RFC3339),
		FileCount: fileCount, TotalSize: totalSize, IsFull: true,
		SourceOS: "linux",
	}
	if err := db.InsertFileSet(ctx, fileset); err != nil {
		t.Fatalf("写入版本失败: %v", err)
	}
	for _, id := range lookupIDs {
		if err := db.InsertFileSetEntry(ctx, fileset.ID, id); err != nil {
			t.Fatalf("写入版本条目失败: %v", err)
		}
	}
	if err := db.InsertIndexBlockLink(ctx, dindexVol.ID, dblockVol.ID); err != nil {
		t.Fatalf("写入索引卷关联失败: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}
	closed = true

	return &verifyTestEnv{
		task:          task,
		indexPath:     indexPath,
		target:        target,
		dblock:        dblock,
		dindex:        dindex,
		dlist:         dlist,
		dataBlocks:    singleBlocks,
		blockListHash: blockListRef.Hash,
		totalBlocks:   len(allRefs),
		filesetID:     fileset.ID,
	}
}

func verifyBlockData(seed byte, size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(int(seed)*37 + i*13)
	}
	return data
}

func verifyChunkData(data []byte, blocksize int) [][]byte {
	var chunks [][]byte
	for len(data) > 0 {
		n := blocksize
		if len(data) < n {
			n = len(data)
		}
		chunks = append(chunks, data[:n])
		data = data[n:]
	}
	return chunks
}

func verifyBlockListData(t *testing.T, blocks []core.BlockRef) []byte {
	t.Helper()
	data := make([]byte, 0, len(blocks)*32)
	for _, block := range blocks {
		raw, err := base64.RawURLEncoding.DecodeString(block.Hash)
		if err != nil {
			t.Fatalf("解码测试块哈希失败: %v", err)
		}
		data = append(data, raw...)
	}
	return data
}

// verifyReadZipEntries 读取 zip 的全部普通条目。
func verifyReadZipEntries(t *testing.T, path string) map[string][]byte {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("打开 zip %s 失败: %v", path, err)
	}
	defer func() { _ = zr.Close() }()

	entries := make(map[string][]byte, len(zr.File))
	for _, file := range zr.File {
		reader, err := file.Open()
		if err != nil {
			t.Fatalf("打开条目 %s 失败: %v", file.Name, err)
		}
		data, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatalf("读取条目 %s 失败: %v", file.Name, err)
		}
		entries[file.Name] = data
	}
	return entries
}

// verifyWriteZip 用给定条目重写 zip。重写会改变卷大小/整体哈希，测试只关注
// 目标校验项；其他连带错误可以接受。
func verifyWriteZip(t *testing.T, path string, entries map[string][]byte) {
	t.Helper()
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)

	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("重写 zip 失败: %v", err)
	}
	writer := zip.NewWriter(file)
	for _, name := range names {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatalf("创建条目 %s 失败: %v", name, err)
		}
		if _, err := entry.Write(entries[name]); err != nil {
			t.Fatalf("写入条目 %s 失败: %v", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭 zip 失败: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("关闭 zip 文件失败: %v", err)
	}
}

func verifyTamperDBlockEntry(t *testing.T, path, name string, data []byte) {
	t.Helper()
	entries := verifyReadZipEntries(t, path)
	if _, ok := entries[name]; !ok {
		t.Fatalf("数据卷中不存在条目 %s", name)
	}
	entries[name] = data
	verifyWriteZip(t, path, entries)
}

func verifyRenameDBlockEntry(t *testing.T, path, oldName, newName string) {
	t.Helper()
	entries := verifyReadZipEntries(t, path)
	data, ok := entries[oldName]
	if !ok {
		t.Fatalf("数据卷中不存在条目 %s", oldName)
	}
	delete(entries, oldName)
	entries[newName] = data
	verifyWriteZip(t, path, entries)
}

func verifyTamperDList(t *testing.T, path string, mutate func(*volume.FileSetInfo)) {
	t.Helper()
	entries := verifyReadZipEntries(t, path)
	raw, ok := entries["fileset.json"]
	if !ok {
		t.Fatalf("清单卷缺少 fileset.json")
	}
	var info volume.FileSetInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("解析 fileset.json 失败: %v", err)
	}
	mutate(&info)
	updated, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("编码 fileset.json 失败: %v", err)
	}
	entries["fileset.json"] = updated
	verifyWriteZip(t, path, entries)
}

func verifyContains(messages []string, substr string) bool {
	for _, message := range messages {
		if strings.Contains(message, substr) {
			return true
		}
	}
	return false
}
