package restore

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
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

// prefetchFixture 构造一个多卷（>=3 个 dblock）、多文件（>=50）、且单个
// 文件的块跨卷的增量版本。它复用 restore 包已有的 index/volume 原语，
// 不改动共享的 restoreFixture（其卷数为固定值 2）。
type prefetchFixture struct {
	t          *testing.T
	baseDir    string
	indexDir   string
	volumeDir  string
	db         *index.DB
	taskID     string
	filesetID  int64
	blockCount int
	volCount   int
	blockSets  map[string]int64
}

func newPrefetchFixture(t *testing.T) *prefetchFixture {
	t.Helper()
	base := t.TempDir()
	f := &prefetchFixture{
		t:         t,
		baseDir:   base,
		indexDir:  filepath.Join(base, "index"),
		volumeDir: filepath.Join(base, "volumes"),
		taskID:    "prefetch-test",
	}
	for _, dir := range []string{f.indexDir, f.volumeDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建目录 %s 失败: %v", dir, err)
		}
	}
	db, err := index.Open(filepath.Join(f.indexDir, f.taskID+".db"))
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	f.db = db
	t.Cleanup(func() { _ = db.Close() })
	return f
}

// build 生成版本。每个文件由 3 个不同块拼接而成，块按全局序号轮询分配到
// 至少 3 个 dblock 卷，因此几乎每个文件的块都跨卷；同时制造若干“共享块”
// 文件（内容与其他文件相同）以覆盖按 block.ID 去重。
func (f *prefetchFixture) build(fileCount, blocksize int) [][]byte {
	f.t.Helper()
	ctx := context.Background()

	const volCount = 4
	const blocksPerFile = 3
	blocksize = 4096 // 小块，避免测试构造大内存；3 * 4096 * 60 文件约 0.7MiB

	contents := make([][]byte, fileCount)
	// hash -> data, hash -> volume index
	blockData := make(map[string][]byte)
	blockVol := make(map[string]int)
	next := 0
	addBlock := func(data []byte) string {
		hash := core.HashBase64(data)
		if _, ok := blockData[hash]; !ok {
			blockData[hash] = data
			blockVol[hash] = next % volCount
			next++
		}
		return hash
	}

	// 构造每个文件的 3 个块数据；文件名保证按 path 顺序可预测。
	blockHashes := make([][]string, fileCount)
	for i := 0; i < fileCount; i++ {
		buf := make([]byte, 0, blocksize*blocksPerFile)
		hashes := make([]string, 0, blocksPerFile)
		for j := 0; j < blocksPerFile; j++ {
			chunk := make([]byte, blocksize)
			for k := range chunk {
				chunk[k] = byte((i*131 + j*17 + k) % 251)
			}
			// 每 10 个文件复用文件 0 的对应块，制造跨文件共享块。
			if i >= 10 && i%10 == 0 {
				chunk = append([]byte(nil), contents[0][j*blocksize:(j+1)*blocksize]...)
			}
			h := addBlock(chunk)
			hashes = append(hashes, h)
			buf = append(buf, chunk...)
		}
		blockHashes[i] = hashes
		contents[i] = buf
	}

	// 排序 hash，写入 dblock（与 restoreFixture 一致）。
	hashes := make([]string, 0, len(blockData))
	for h := range blockData {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)

	writers := make([]*volume.BlockWriter, volCount)
	for i := range writers {
		w, err := volume.NewBlockWriter(volume.BlockWriterOptions{
			TargetDir:  f.volumeDir,
			TaskID:     f.taskID,
			Blocksize:  int64(blocksize),
			DblockSize: int64(volCount * blocksize * blocksPerFile * 4),
			SourceOS:   "linux",
			Now:        func() time.Time { return time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC) },
		})
		if err != nil {
			f.t.Fatalf("创建块写入器失败: %v", err)
		}
		writers[i] = w
	}
	refs := make([][]core.BlockRef, volCount)
	for _, h := range hashes {
		vi := blockVol[h]
		if err := writers[vi].Add(h, blockData[h]); err != nil {
			f.t.Fatalf("写入块失败: %v", err)
		}
		refs[vi] = append(refs[vi], core.BlockRef{Hash: h, Size: int64(len(blockData[h]))})
	}
	now := time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)
	createdAt := now.UTC().Format(time.RFC3339)
	sealed := make([]*volume.SealedVolume, volCount)
	for i, w := range writers {
		if len(refs[i]) == 0 {
			_ = w.Abort()
			continue
		}
		sv, err := w.Seal()
		if err != nil {
			f.t.Fatalf("封卷失败: %v", err)
		}
		sealed[i] = sv
	}
	f.volCount = 0

	blockVolumeIDs := make([]int64, volCount)
	for i, sv := range sealed {
		if sv == nil {
			continue
		}
		f.volCount++
		vr := &index.RemoteVolume{
			Name: sv.Name, Type: "blocks", Hash: sv.Hash,
			State: "uploaded", CreatedAt: createdAt, Size: sv.Size,
		}
		if err := f.db.InsertVolume(ctx, vr); err != nil {
			f.t.Fatalf("写卷记录失败: %v", err)
		}
		blockVolumeIDs[i] = vr.ID
		iv, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
			TargetDir:   f.volumeDir,
			TaskID:      f.taskID,
			Blocksize:   int64(blocksize),
			SourceOS:    "linux",
			Now:         func() time.Time { return now },
			BlockVolume: *sv,
			Blocks:      refs[i],
		})
		if err != nil {
			f.t.Fatalf("写索引卷失败: %v", err)
		}
		ir := &index.RemoteVolume{
			Name: iv.Name, Type: "index", Hash: iv.Hash,
			State: "uploaded", CreatedAt: createdAt, Size: iv.Size,
		}
		if err := f.db.InsertVolume(ctx, ir); err != nil {
			f.t.Fatalf("写索引卷记录失败: %v", err)
		}
		if err := f.db.InsertIndexBlockLink(ctx, ir.ID, vr.ID); err != nil {
			f.t.Fatalf("写卷关联失败: %v", err)
		}
	}

	// 插入 block 记录。
	blockIDs := make(map[string]int64, len(blockData))
	for _, h := range hashes {
		b := &index.Block{Hash: h, Size: int64(len(blockData[h])), VolumeID: blockVolumeIDs[blockVol[h]]}
		if err := f.db.InsertBlock(ctx, b); err != nil {
			f.t.Fatalf("插入块记录失败: %v", err)
		}
		blockIDs[h] = b.ID
	}
	f.blockCount = len(blockIDs)

	// 写 dlist 与 fileset。
	records := make([]volume.FileListRecord, 0, fileCount)
	metaJSON := make([]string, fileCount)
	metaHash := make([]string, fileCount)
	for i := 0; i < fileCount; i++ {
		path := fmt.Sprintf("f%03d.bin", i)
		records = append(records, volume.FileListRecord{
			Path: path, Type: "file", Size: int64(len(contents[i])),
			MtimeNS: 1765000000123000000, Mode: 0o644,
		})
		meta := fsutil.Meta{
			Type: "file", Size: int64(len(contents[i])),
			MtimeNS: 1765000000123000000, Mode: 0o644,
		}
		mj, mh, err := core.MetaJSON(meta)
		if err != nil {
			f.t.Fatalf("编码元数据失败: %v", err)
		}
		metaJSON[i], metaHash[i] = mj, mh
	}
	dlist, err := volume.WriteFileList(volume.WriteFileListOptions{
		TargetDir: f.volumeDir, TaskID: f.taskID, Timestamp: now,
		Blocksize: int64(blocksize), SourceOS: "linux",
		Now: func() time.Time { return now },
		FileSet: volume.FileSetInfo{
			IsFull: true, FileCount: int64(fileCount),
			TotalSize: int64(fileCount * blocksize * blocksPerFile),
		},
		Files: records,
	})
	if err != nil {
		f.t.Fatalf("写清单失败: %v", err)
	}
	vr := &index.RemoteVolume{
		Name: dlist.Name, Type: "files", Hash: dlist.Hash,
		State: "uploaded", CreatedAt: createdAt, Size: dlist.Size,
	}
	if err := f.db.InsertVolume(ctx, vr); err != nil {
		f.t.Fatalf("写清单卷记录失败: %v", err)
	}
	fs := &index.FileSet{
		VolumeID: vr.ID, Timestamp: createdAt, FileCount: int64(fileCount),
		TotalSize: int64(fileCount * blocksize * blocksPerFile), IsFull: true, SourceOS: "linux",
	}
	if err := f.db.InsertFileSet(ctx, fs); err != nil {
		f.t.Fatalf("写 fileset 失败: %v", err)
	}
	f.filesetID = fs.ID

	// 每个文件一个 blockset，含 3 个 blocksetentry；内容相同的文件因
	// full_hash+length 相同而共享 blockset（覆盖去重路径）。
	for i := 0; i < fileCount; i++ {
		fullHash := core.HashBase64(contents[i])
		bs := &index.BlockSet{Length: int64(len(contents[i])), FullHash: fullHash}
		// 用 hash|length 作为去重键。
		key := fmt.Sprintf("%s|%d", fullHash, len(contents[i]))
		if _, exists := f.bsCache(key); !exists {
			if err := f.db.InsertBlockSet(ctx, bs); err != nil {
				f.t.Fatalf("插入 blockset 失败: %v", err)
			}
			for idx, h := range blockHashes[i] {
				if err := f.db.InsertBlockSetEntry(ctx, bs.ID, idx, blockIDs[h]); err != nil {
					f.t.Fatalf("插入 blocksetentry 失败: %v", err)
				}
			}
			f.setBsCache(key, bs.ID)
		}
		bsID, _ := f.bsCache(key)
		lookup := &index.FileLookup{
			Path: fmt.Sprintf("f%03d.bin", i), Type: "file",
			Size: int64(len(contents[i])), MtimeNS: 1765000000123000000,
			MetaHash: metaHash[i], MetaJSON: metaJSON[i], BlocksetID: bsID,
		}
		if err := f.db.InsertFileLookup(ctx, lookup); err != nil {
			f.t.Fatalf("插入文件记录失败: %v", err)
		}
		if err := f.db.InsertFileSetEntry(ctx, f.filesetID, lookup.ID); err != nil {
			f.t.Fatalf("插入 fileset 条目失败: %v", err)
		}
	}
	return contents
}

func (f *prefetchFixture) bsCache(key string) (int64, bool) {
	if f.blockSets == nil {
		return 0, false
	}
	id, ok := f.blockSets[key]
	return id, ok
}

func (f *prefetchFixture) setBsCache(key string, id int64) {
	if f.blockSets == nil {
		f.blockSets = make(map[string]int64)
	}
	f.blockSets[key] = id
}

// TestExportPrefetchBudgetDefault 锁定生产默认预取预算为 64MiB。预算决定导出
// 时的峰值内存（一批最多暂存这么多解压块数据），改动必须是有意为之。
func TestExportPrefetchBudgetDefault(t *testing.T) {
	const want = 64 * 1024 * 1024
	if exportPrefetchBytes != want {
		t.Fatalf("exportPrefetchBytes = %d，期望 %d", exportPrefetchBytes, want)
	}
	if exportPrefetchBudget != want {
		t.Fatalf("exportPrefetchBudget = %d，期望 %d", exportPrefetchBudget, want)
	}
}

// TestExportPrefetchByteIdentical 构造多卷、多文件、跨卷块的版本，分别用
// 旧的逐文件读取路径（exportPrefetchDisabled=true）与新的按卷分组预取路径
// 导出，断言两个 zip 的输出字节完全一致。
func TestExportPrefetchByteIdentical(t *testing.T) {
	f := newPrefetchFixture(t)
	const fileCount = 60
	contents := f.build(fileCount, 4096)
	if f.volCount < 3 {
		t.Fatalf("构造的 dblock 卷数 = %d，期望 >=3", f.volCount)
	}
	if f.blockCount < fileCount {
		t.Fatalf("构造的块数 = %d，期望 >= %d", f.blockCount, fileCount)
	}

	opts := ExportOptions{
		IndexDir: f.indexDir, TaskID: f.taskID,
		TargetDir: f.volumeDir, VersionID: f.filesetID,
	}

	export := func() []byte {
		var buf bytes.Buffer
		if _, err := ExportZip(context.Background(), opts, &buf); err != nil {
			t.Fatalf("导出失败: %v", err)
		}
		return buf.Bytes()
	}

	// 1) 旧路径：逐文件 readBlock。
	exportPrefetchDisabled = true
	exportPrefetchBudget = 1 << 30
	oldBytes := export()

	// 2) 新路径：按卷分组预取。
	exportPrefetchDisabled = false
	// 强制多批：每批预算 8KiB，60 个文件每个 12KiB，预计分成 ~90 批，
	// 覆盖批边界与批内多文件。
	exportPrefetchBudget = 8192
	newBytes := export()

	// 恢复默认，避免污染其他测试。
	defer func() { exportPrefetchBudget = exportPrefetchBytes }()

	if !bytes.Equal(oldBytes, newBytes) {
		t.Fatalf("预取导出与旧路径导出的字节不一致：旧 %d 字节，新 %d 字节", len(oldBytes), len(newBytes))
	}

	// 再确认 zip 条目逐个相等（name/method/mtime/mode/data）。
	oldReader, err := zip.NewReader(bytes.NewReader(oldBytes), int64(len(oldBytes)))
	if err != nil {
		t.Fatalf("解析旧 zip 失败: %v", err)
	}
	newReader, err := zip.NewReader(bytes.NewReader(newBytes), int64(len(newBytes)))
	if err != nil {
		t.Fatalf("解析新 zip 失败: %v", err)
	}
	if len(oldReader.File) != fileCount || len(newReader.File) != fileCount {
		t.Fatalf("条目数 = %d/%d，期望 %d", len(oldReader.File), len(newReader.File), fileCount)
	}
	for i := range oldReader.File {
		o, n := oldReader.File[i], newReader.File[i]
		if o.Name != n.Name {
			t.Fatalf("第 %d 个条目名不一致: %q vs %q", i, o.Name, n.Name)
		}
		if o.Method != n.Method || o.Mode() != n.Mode() || !o.Modified.Equal(n.Modified) {
			t.Fatalf("条目 %s 的 method/mode/mtime 不一致", o.Name)
		}
		od, err := o.Open()
		if err != nil {
			t.Fatal(err)
		}
		oldData := make([]byte, len(contents[i]))
		if _, err := io.ReadFull(od, oldData); err != nil {
			t.Fatal(err)
		}
		_ = od.Close()
		nd, err := n.Open()
		if err != nil {
			t.Fatal(err)
		}
		newData := make([]byte, len(contents[i]))
		if _, err := io.ReadFull(nd, newData); err != nil {
			t.Fatal(err)
		}
		_ = nd.Close()
		if !bytes.Equal(oldData, contents[i]) || !bytes.Equal(newData, contents[i]) {
			t.Fatalf("条目 %s 内容与源文件不一致", o.Name)
		}
	}
}
