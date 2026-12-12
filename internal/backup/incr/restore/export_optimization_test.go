package restore

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

// buildScrambledFixture 构造一个卷内物理写入顺序与 Hash 顺序不同的版本：
// dblock 条目按 hash 的逆序写入，而文件块序列按自然顺序。这样“按物理偏移
// 排序读”与“按 Hash 排序读”在本用例中顺序不同，才能验证读取顺序变化不影响
// 导出字节。
//
// 两个 dblock，每个文件 2 块，块 hash 随机分配到卷，块数据可预测。
func buildScrambledFixture(t *testing.T) (indexDir, volumeDir, taskID string, filesetID int64, contents [][]byte) {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	indexDir = filepath.Join(base, "index")
	volumeDir = filepath.Join(base, "volumes")
	taskID = "scrambled-test"
	for _, dir := range []string{indexDir, volumeDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建目录失败: %v", err)
		}
	}
	db, err := index.Open(filepath.Join(indexDir, taskID+".db"))
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	const blocksize = 4096
	const volCount = 2
	const fileCount = 12
	blockData := make(map[string][]byte)
	blockVol := make(map[string]int)
	hashes := make([]string, 0, fileCount*2)
	next := 0
	for i := 0; i < fileCount; i++ {
		buf := make([]byte, 0, blocksize*2)
		for j := 0; j < 2; j++ {
			chunk := make([]byte, blocksize)
			for k := range chunk {
				chunk[k] = byte((i*37 + j*13 + k) % 251)
			}
			h := core.HashBase64(chunk)
			if _, ok := blockData[h]; !ok {
				blockData[h] = chunk
				blockVol[h] = next % volCount
				next++
				hashes = append(hashes, h)
			}
			buf = append(buf, chunk...)
		}
		contents = append(contents, buf)
	}

	// 物理写入顺序 = hash 逆序；与 hash 升序不同。
	physOrder := append([]string(nil), hashes...)
	sort.Sort(sort.Reverse(sort.StringSlice(physOrder)))

	writers := make([]*volume.BlockWriter, volCount)
	for i := range writers {
		w, err := volume.NewBlockWriter(volume.BlockWriterOptions{
			TargetDir: volumeDir, TaskID: taskID,
			Blocksize: blocksize, DblockSize: volCount * blocksize * 4,
			SourceOS: "linux", Now: func() time.Time {
				return time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)
			},
		})
		if err != nil {
			t.Fatalf("创建块写入器失败: %v", err)
		}
		writers[i] = w
	}
	refs := make([][]core.BlockRef, volCount)
	for _, h := range physOrder {
		vi := blockVol[h]
		if err := writers[vi].Add(h, blockData[h]); err != nil {
			t.Fatalf("写入块失败: %v", err)
		}
		refs[vi] = append(refs[vi], core.BlockRef{Hash: h, Size: int64(len(blockData[h]))})
	}
	now := time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)
	createdAt := now.UTC().Format(time.RFC3339)
	blockVolumeIDs := make([]int64, volCount)
	for i, w := range writers {
		sv, err := w.Seal()
		if err != nil {
			t.Fatalf("封卷失败: %v", err)
		}
		vr := &index.RemoteVolume{
			Name: sv.Name, Type: "blocks", Hash: sv.Hash,
			State: "uploaded", CreatedAt: createdAt, Size: sv.Size,
		}
		if err := db.InsertVolume(ctx, vr); err != nil {
			t.Fatalf("写卷记录失败: %v", err)
		}
		blockVolumeIDs[i] = vr.ID
		iv, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
			TargetDir: volumeDir, TaskID: taskID, Blocksize: blocksize,
			SourceOS: "linux", Now: func() time.Time { return now },
			BlockVolume: *sv, Blocks: refs[i],
		})
		if err != nil {
			t.Fatalf("写索引卷失败: %v", err)
		}
		ir := &index.RemoteVolume{
			Name: iv.Name, Type: "index", Hash: iv.Hash,
			State: "uploaded", CreatedAt: createdAt, Size: iv.Size,
		}
		if err := db.InsertVolume(ctx, ir); err != nil {
			t.Fatalf("写索引卷记录失败: %v", err)
		}
		if err := db.InsertIndexBlockLink(ctx, ir.ID, vr.ID); err != nil {
			t.Fatalf("写卷关联失败: %v", err)
		}
	}

	blockIDs := make(map[string]int64, len(blockData))
	for _, h := range hashes {
		b := &index.Block{Hash: h, Size: int64(len(blockData[h])), VolumeID: blockVolumeIDs[blockVol[h]]}
		if err := db.InsertBlock(ctx, b); err != nil {
			t.Fatalf("插入块记录失败: %v", err)
		}
		blockIDs[h] = b.ID
	}

	// 每个文件 2 块，按自然 hash 顺序写入 blocksetentry。
	records := make([]volume.FileListRecord, 0, fileCount)
	metaJSON := make([]string, fileCount)
	metaHash := make([]string, fileCount)
	for i := 0; i < fileCount; i++ {
		path := fmt.Sprintf("f%03d.bin", i)
		records = append(records, volume.FileListRecord{
			Path: path, Type: "file", Size: int64(len(contents[i])),
			MtimeNS: 1765000000123000000, Mode: 0o644,
		})
		meta := fsutil.Meta{Type: "file", Size: int64(len(contents[i])), MtimeNS: 1765000000123000000, Mode: 0o644}
		mj, mh, err := core.MetaJSON(meta)
		if err != nil {
			t.Fatalf("编码元数据失败: %v", err)
		}
		metaJSON[i], metaHash[i] = mj, mh
	}
	dlist, err := volume.WriteFileList(volume.WriteFileListOptions{
		TargetDir: volumeDir, TaskID: taskID, Timestamp: now,
		Blocksize: blocksize, SourceOS: "linux", Now: func() time.Time { return now },
		FileSet: volume.FileSetInfo{
			IsFull: true, FileCount: fileCount, TotalSize: int64(fileCount * blocksize * 2),
		},
		Files: records,
	})
	if err != nil {
		t.Fatalf("写清单失败: %v", err)
	}
	vr := &index.RemoteVolume{
		Name: dlist.Name, Type: "files", Hash: dlist.Hash,
		State: "uploaded", CreatedAt: createdAt, Size: dlist.Size,
	}
	if err := db.InsertVolume(ctx, vr); err != nil {
		t.Fatalf("写清单卷记录失败: %v", err)
	}
	fs := &index.FileSet{
		VolumeID: vr.ID, Timestamp: createdAt, FileCount: fileCount,
		TotalSize: int64(fileCount * blocksize * 2), IsFull: true, SourceOS: "linux",
	}
	if err := db.InsertFileSet(ctx, fs); err != nil {
		t.Fatalf("写 fileset 失败: %v", err)
	}
	filesetID = fs.ID

	for i := 0; i < fileCount; i++ {
		fullHash := core.HashBase64(contents[i])
		bs := &index.BlockSet{Length: int64(len(contents[i])), FullHash: fullHash}
		if err := db.InsertBlockSet(ctx, bs); err != nil {
			t.Fatalf("插入 blockset 失败: %v", err)
		}
		// 重新计算该文件的两块 hash，按自然顺序写入 blocksetentry。
		idx := 0
		for j := 0; j < 2; j++ {
			chunk := contents[i][j*blocksize : (j+1)*blocksize]
			h := core.HashBase64(chunk)
			if err := db.InsertBlockSetEntry(ctx, bs.ID, idx, blockIDs[h]); err != nil {
				t.Fatalf("插入 blocksetentry 失败: %v", err)
			}
			idx++
		}
		lookup := &index.FileLookup{
			Path: fmt.Sprintf("f%03d.bin", i), Type: "file",
			Size: int64(len(contents[i])), MtimeNS: 1765000000123000000,
			MetaHash: metaHash[i], MetaJSON: metaJSON[i], BlocksetID: bs.ID,
		}
		if err := db.InsertFileLookup(ctx, lookup); err != nil {
			t.Fatalf("插入 filelookup 失败: %v", err)
		}
		if err := db.InsertFileSetEntry(ctx, fs.ID, lookup.ID); err != nil {
			t.Fatalf("插入 filesetentry 失败: %v", err)
		}
	}
	return
}

// exportScrambled 用指定策略导出并返回 zip 字节，opts 只改本包测试钩子。
func exportScrambled(t *testing.T, indexDir, volumeDir, taskID string, filesetID int64, physicalDisabled, prefetchDisabled bool) []byte {
	t.Helper()
	oldPhysical, oldPrefetch := exportPhysicalSortDisabled, exportPrefetchDisabled
	exportPhysicalSortDisabled, exportPrefetchDisabled = physicalDisabled, prefetchDisabled
	defer func() {
		exportPhysicalSortDisabled, exportPrefetchDisabled = oldPhysical, oldPrefetch
	}()
	var buf bytes.Buffer
	if _, err := ExportZip(context.Background(), ExportOptions{
		IndexDir: indexDir, TaskID: taskID, TargetDir: volumeDir, VersionID: filesetID,
	}, &buf); err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	return buf.Bytes()
}

// TestExportPhysicalSortByteIdentical 验证按卷内物理偏移排序读与按 Hash 排序读、
// 以及旧的逐文件读取路径，三者的导出 zip 字节完全一致。
func TestExportPhysicalSortByteIdentical(t *testing.T) {
	indexDir, volumeDir, taskID, filesetID, contents := buildScrambledFixture(t)

	physical := exportScrambled(t, indexDir, volumeDir, taskID, filesetID, false, false)
	hash := exportScrambled(t, indexDir, volumeDir, taskID, filesetID, true, false)
	legacy := exportScrambled(t, indexDir, volumeDir, taskID, filesetID, false, true)

	if !bytes.Equal(physical, hash) {
		t.Fatal("物理序与 Hash 序导出字节不一致")
	}
	if !bytes.Equal(physical, legacy) {
		t.Fatal("物理序与旧逐文件读取导出字节不一致")
	}

	entries := exportEntries(t, exportReadZip(t, physical))
	if len(entries) != len(contents) {
		t.Fatalf("导出条目数 = %d, want %d", len(entries), len(contents))
	}
	for i, want := range contents {
		file, ok := entries[fmt.Sprintf("f%03d.bin", i)]
		if !ok {
			t.Fatalf("缺少条目 f%03d.bin", i)
		}
		exportCheckFileEntry(t, file, want)
	}
}

// TestExportBatchBlockQuery 验证批量块查询：一次导出内每个唯一块只触发一次
// block 查询（hook 计数等于唯一块数），且导出内容正确。
func TestExportBatchBlockQuery(t *testing.T) {
	indexDir, volumeDir, taskID, filesetID, contents := buildScrambledFixture(t)

	counts := make(map[string]int)
	var buf bytes.Buffer
	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir: indexDir, TaskID: taskID, TargetDir: volumeDir, VersionID: filesetID,
		queryHook: func(kind string) { counts[kind]++ },
	}, &buf)
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	if result.Files != int64(len(contents)) {
		t.Fatalf("导出文件数 = %d, want %d", result.Files, len(contents))
	}
	// 每个文件 2 块，块数据互不重复，故唯一块数 == 2*文件数。
	wantBlocks := len(contents) * 2
	if counts["block"] != wantBlocks {
		t.Fatalf("block 查询次数 = %d, want %d（批量后每块恰好一次）", counts["block"], wantBlocks)
	}
	entries := exportEntries(t, exportReadZip(t, buf.Bytes()))
	for i, want := range contents {
		exportCheckFileEntry(t, entries[fmt.Sprintf("f%03d.bin", i)], want)
	}
}
