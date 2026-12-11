package restore

import (
	"archive/zip"
	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	restoreTestTaskID    = "rtask"
	restoreTestBlocksize = int64(1 << 20)
	restoreTestMtimeNS   = int64(1765000000123000000)
	// restoreVolumeCount 是测试构造的 dblock 数量；多块文件会跨卷分布，
	// 用来验证按 block.volume_id 定位卷。
	restoreVolumeCount = 2
)

// restoreTestNow 是构造卷与版本使用的固定时钟。
func restoreTestNow() time.Time {
	return time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)
}

// restoreTestMtime 是清单里统一的 mtime。
func restoreTestMtime() time.Time {
	return time.Unix(0, restoreTestMtimeNS)
}

// restoreBytes 生成确定性测试内容。
func restoreBytes(n int, seed byte) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte((i + int(seed)) % 251)
	}
	return out
}

// restoreSplit 按块大小切分内容。
func restoreSplit(data []byte, blocksize int64) [][]byte {
	if len(data) == 0 {
		return nil
	}
	chunks := make([][]byte, 0, (len(data)+int(blocksize)-1)/int(blocksize))
	for start := 0; start < len(data); start += int(blocksize) {
		end := start + int(blocksize)
		if end > len(data) {
			end = len(data)
		}
		chunks = append(chunks, data[start:end])
	}
	return chunks
}

// restoreSpec 是构造版本时的一个条目。
type restoreSpec struct {
	path       string
	typ        string
	data       []byte
	linkTarget string
	mode       uint32
	attrs      uint32
	uid        uint32
	gid        uint32
	mtimeNS    int64
	noBlockset bool
	// emptyBlockset 让文件拥有一个长度为 0 的 blockset（异常数据）。
	emptyBlockset bool
	// badFullHash 让 blockset.full_hash 与内容不一致，用于验证整文件校验。
	badFullHash bool
}

// restoreFixture 是一个手工构造的增量版本（索引库 + 三类卷）。
type restoreFixture struct {
	t *testing.T

	baseDir    string
	indexDir   string
	volumeDir  string
	restoreDir string

	task       config.Task
	db         *index.DB
	specs      []restoreSpec
	canSymlink bool

	// sourceOS 只影响 fileset.SourceOS（元数据应用）；默认留空表示未知来源，
	// 保持原有 uid/gid=0/0 跳过的行为。
	sourceOS  string
	filesetID int64
}

// restoreNewFixture 创建临时目录与索引库；版本内容由 add*/build 填充。
func restoreNewFixture(t *testing.T) *restoreFixture {
	t.Helper()
	base := t.TempDir()
	f := &restoreFixture{
		t:          t,
		baseDir:    base,
		indexDir:   filepath.Join(base, "index"),
		volumeDir:  filepath.Join(base, "volumes"),
		restoreDir: filepath.Join(base, "restore"),
		task: config.Task{
			ID:         restoreTestTaskID,
			Name:       "restore-test",
			Type:       config.TaskTypeIncremental,
			TargetPath: filepath.Join(base, "volumes"),
		},
	}
	for _, dir := range []string{f.indexDir, f.volumeDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建测试目录失败: %v", err)
		}
	}
	db, err := index.Open(filepath.Join(f.indexDir, restoreTestTaskID+".db"))
	if err != nil {
		t.Fatalf("打开测试索引库失败: %v", err)
	}
	f.db = db
	t.Cleanup(func() { _ = db.Close() })
	f.canSymlink = restoreProbeSymlink(t, base)
	t.Logf("当前环境支持创建符号链接: %v", f.canSymlink)
	return f
}

// setSourceOS 设置构造版本的来源系统，影响元数据恢复的属主告警。
func (f *restoreFixture) setSourceOS(sourceOS string) {
	f.sourceOS = sourceOS
}

// addRaw 直接追加一个条目。
func (f *restoreFixture) addRaw(spec restoreSpec) {
	f.specs = append(f.specs, spec)
}

// addDir 追加目录条目。
func (f *restoreFixture) addDir(path string) {
	f.addRaw(restoreSpec{path: path, typ: "dir", mode: 0o755, mtimeNS: restoreTestMtimeNS})
}

// addFile 追加普通文件条目（0644）。
func (f *restoreFixture) addFile(path string, data []byte) {
	f.addFileMeta(path, data, 0o644, 0)
}

// addFileMeta 追加带 mode/attrs 的普通文件条目。
func (f *restoreFixture) addFileMeta(path string, data []byte, mode, attrs uint32) {
	f.addRaw(restoreSpec{
		path: path, typ: "file", data: data,
		mode: mode, attrs: attrs, mtimeNS: restoreTestMtimeNS,
	})
}

// addEmptyFile 追加空文件条目。
func (f *restoreFixture) addEmptyFile(path string) {
	f.addFile(path, nil)
}

// addFileNoBlockset 追加 blockset_id=NULL 的文件条目（异常数据）。
func (f *restoreFixture) addFileNoBlockset(path string, data []byte) {
	f.addRaw(restoreSpec{
		path: path, typ: "file", data: data, mode: 0o644,
		mtimeNS: restoreTestMtimeNS, noBlockset: true,
	})
}

// addFileEmptyBlockset 追加“大小非 0 但 blockset 长度为 0”的文件条目（异常数据）。
func (f *restoreFixture) addFileEmptyBlockset(path string, data []byte) {
	f.addRaw(restoreSpec{
		path: path, typ: "file", data: data, mode: 0o644,
		mtimeNS: restoreTestMtimeNS, emptyBlockset: true,
	})
}

// addFileBadFullHash 追加 blockset.full_hash 错误的文件条目。
func (f *restoreFixture) addFileBadFullHash(path string, data []byte) {
	f.addRaw(restoreSpec{
		path: path, typ: "file", data: data, mode: 0o644,
		mtimeNS: restoreTestMtimeNS, badFullHash: true,
	})
}

// addSymlink 追加符号链接条目。
func (f *restoreFixture) addSymlink(path, target string) {
	f.addRaw(restoreSpec{
		path: path, typ: "symlink", linkTarget: target,
		mode: 0o777, mtimeNS: restoreTestMtimeNS,
	})
}

// must 在构造索引库失败时终止测试。
func (f *restoreFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatalf("构造索引库失败: %v", err)
	}
}

// restoreBuilt 是一个条目切块后的结果。
type restoreBuilt struct {
	fullHash   string
	dataBlocks []core.BlockRef
	listBlocks []core.BlockRef
}

// build 生成 dblock/dindex/dlist 并写入索引库的全部表。
func (f *restoreFixture) build() {
	f.t.Helper()
	ctx := context.Background()

	built := make([]*restoreBuilt, len(f.specs))
	blockData := make(map[string][]byte)
	blockVol := make(map[string]int)
	listData := make(map[string][]byte)
	nextVol := 0

	addBlock := func(data []byte) core.BlockRef {
		hash := core.HashBase64(data)
		if _, ok := blockData[hash]; !ok {
			blockData[hash] = data
			blockVol[hash] = nextVol % restoreVolumeCount
			nextVol++
		}
		return core.BlockRef{Hash: hash, Size: int64(len(data))}
	}

	for i := range f.specs {
		spec := &f.specs[i]
		built[i] = &restoreBuilt{}
		if spec.typ != "file" {
			continue
		}
		built[i].fullHash = core.HashBase64(spec.data)
		if spec.noBlockset || spec.emptyBlockset {
			continue
		}
		for _, chunk := range restoreSplit(spec.data, restoreTestBlocksize) {
			built[i].dataBlocks = append(built[i].dataBlocks, addBlock(chunk))
		}
		if len(built[i].dataBlocks) > 1 {
			list := make([]byte, 0, len(built[i].dataBlocks)*sha256.Size)
			for _, ref := range built[i].dataBlocks {
				raw := sha256.Sum256(blockData[ref.Hash])
				list = append(list, raw[:]...)
			}
			for _, chunk := range restoreSplit(list, restoreTestBlocksize) {
				ref := addBlock(chunk)
				built[i].listBlocks = append(built[i].listBlocks, ref)
				listData[ref.Hash] = chunk
			}
		}
	}

	hashes := make([]string, 0, len(blockData))
	for hash := range blockData {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)

	writers := make([]*volume.BlockWriter, restoreVolumeCount)
	for i := range writers {
		writer, err := volume.NewBlockWriter(volume.BlockWriterOptions{
			TargetDir:  f.volumeDir,
			TaskID:     restoreTestTaskID,
			Blocksize:  restoreTestBlocksize,
			DblockSize: 50 * restoreTestBlocksize,
			SourceOS:   "linux",
			Now:        restoreTestNow,
		})
		if err != nil {
			f.t.Fatalf("创建块写入器失败: %v", err)
		}
		writers[i] = writer
	}
	done := false
	defer func() {
		if !done {
			for _, writer := range writers {
				_ = writer.Abort()
			}
		}
	}()

	refs := make([][]core.BlockRef, restoreVolumeCount)
	listItems := make([]map[string][]byte, restoreVolumeCount)
	for i := range listItems {
		listItems[i] = make(map[string][]byte)
	}
	for _, hash := range hashes {
		vol := blockVol[hash]
		data := blockData[hash]
		if err := writers[vol].Add(hash, data); err != nil {
			f.t.Fatalf("写入测试块失败: %v", err)
		}
		refs[vol] = append(refs[vol], core.BlockRef{Hash: hash, Size: int64(len(data))})
	}
	for hash, data := range listData {
		listItems[blockVol[hash]][hash] = data
	}

	sealed := make([]*volume.SealedVolume, restoreVolumeCount)
	for i, writer := range writers {
		if len(refs[i]) == 0 {
			_ = writer.Abort()
			continue
		}
		sealedVolume, err := writer.Seal()
		if err != nil {
			f.t.Fatalf("封卷失败: %v", err)
		}
		sealed[i] = sealedVolume
	}
	done = true

	createdAt := restoreTestNow().UTC().Format(time.RFC3339)
	// 与真实增量任务一致地写入 config 固定键（恢复本身不读取，用于保持
	// 测试夹具与索引库规格一致）。
	configKeys := map[string]string{
		"format_version": "1",
		"task_id":        restoreTestTaskID,
		"blocksize":      fmt.Sprintf("%d", restoreTestBlocksize),
		"hash_algorithm": core.HashAlgorithm,
		"compression":    core.Compression,
		"created_at":     createdAt,
	}
	for key, value := range configKeys {
		f.must(f.db.SetConfig(ctx, key, value))
	}

	blockVolumeIDs := make([]int64, restoreVolumeCount)
	for i, sealedVolume := range sealed {
		if sealedVolume == nil {
			continue
		}
		volumeRecord := &index.RemoteVolume{
			Name: sealedVolume.Name, Type: "blocks", Hash: sealedVolume.Hash,
			State: "uploaded", CreatedAt: createdAt, Size: sealedVolume.Size,
		}
		f.must(f.db.InsertVolume(ctx, volumeRecord))
		blockVolumeIDs[i] = volumeRecord.ID

		indexVolume, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
			TargetDir:   f.volumeDir,
			TaskID:      restoreTestTaskID,
			Blocksize:   restoreTestBlocksize,
			SourceOS:    "linux",
			Now:         restoreTestNow,
			BlockVolume: *sealedVolume,
			Blocks:      refs[i],
			ListItems:   listItems[i],
		})
		if err != nil {
			f.t.Fatalf("写索引卷失败: %v", err)
		}
		indexRecord := &index.RemoteVolume{
			Name: indexVolume.Name, Type: "index", Hash: indexVolume.Hash,
			State: "uploaded", CreatedAt: createdAt, Size: indexVolume.Size,
		}
		f.must(f.db.InsertVolume(ctx, indexRecord))
		f.must(f.db.InsertIndexBlockLink(ctx, indexRecord.ID, volumeRecord.ID))
	}

	blockIDs := make(map[string]int64, len(hashes))
	for _, hash := range hashes {
		block := &index.Block{
			Hash: hash, Size: int64(len(blockData[hash])),
			VolumeID: blockVolumeIDs[blockVol[hash]],
		}
		f.must(f.db.InsertBlock(ctx, block))
		blockIDs[hash] = block.ID
	}

	records := make([]volume.FileListRecord, 0, len(f.specs))
	var fileCount, totalSize int64
	for i, spec := range f.specs {
		record := volume.FileListRecord{
			Path: spec.path, Type: spec.typ, Size: int64(len(spec.data)),
			MtimeNS: spec.mtimeNS, Mode: spec.mode, Attrs: spec.attrs,
			UID: spec.uid, GID: spec.gid, LinkTarget: spec.linkTarget,
		}
		switch {
		case spec.typ != "file":
		case len(built[i].dataBlocks) == 1:
			record.BlockHash = built[i].dataBlocks[0].Hash
		case len(built[i].dataBlocks) > 1:
			for _, ref := range built[i].listBlocks {
				record.BlockLists = append(record.BlockLists, ref.Hash)
			}
		}
		if spec.typ == "file" {
			fileCount++
			totalSize += int64(len(spec.data))
		}
		records = append(records, record)
	}

	dlistVolume, err := volume.WriteFileList(volume.WriteFileListOptions{
		TargetDir: f.volumeDir,
		TaskID:    restoreTestTaskID,
		Timestamp: restoreTestNow(),
		Blocksize: restoreTestBlocksize,
		SourceOS:  "linux",
		Now:       restoreTestNow,
		FileSet: volume.FileSetInfo{
			IsFull: true, FileCount: fileCount, TotalSize: totalSize,
		},
		Files: records,
	})
	if err != nil {
		f.t.Fatalf("写清单卷失败: %v", err)
	}
	filesRecord := &index.RemoteVolume{
		Name: dlistVolume.Name, Type: "files", Hash: dlistVolume.Hash,
		State: "uploaded", CreatedAt: createdAt, Size: dlistVolume.Size,
	}
	f.must(f.db.InsertVolume(ctx, filesRecord))

	fileSet := &index.FileSet{
		VolumeID:  filesRecord.ID,
		Timestamp: restoreTestNow().UTC().Format(time.RFC3339),
		FileCount: fileCount,
		TotalSize: totalSize,
		IsFull:    true,
		SourceOS:  f.sourceOS,
	}
	f.must(f.db.InsertFileSet(ctx, fileSet))
	f.filesetID = fileSet.ID

	blockSets := make(map[string]*index.BlockSet)
	for i, spec := range f.specs {
		meta := fsutil.Meta{
			Type: spec.typ, Size: int64(len(spec.data)), MtimeNS: spec.mtimeNS,
			Mode: spec.mode, Attrs: spec.attrs, UID: spec.uid, GID: spec.gid,
			LinkTarget: spec.linkTarget,
		}
		metaJSON, metaHash, err := core.MetaJSON(meta)
		if err != nil {
			f.t.Fatalf("编码元数据失败: %v", err)
		}
		lookup := &index.FileLookup{
			Path: spec.path, Type: spec.typ, Size: int64(len(spec.data)),
			MtimeNS: spec.mtimeNS, MetaHash: metaHash, MetaJSON: metaJSON,
			LinkTarget: spec.linkTarget,
		}
		if spec.typ == "file" && !spec.noBlockset {
			fullHash := built[i].fullHash
			if spec.badFullHash {
				fullHash = core.HashBase64([]byte("restore-test-wrong-full-hash"))
			}
			length := int64(len(spec.data))
			if spec.emptyBlockset {
				length = 0
			}
			key := fmt.Sprintf("%s|%d", fullHash, length)
			blockSet, ok := blockSets[key]
			if !ok {
				blockSet = &index.BlockSet{Length: length, FullHash: fullHash}
				f.must(f.db.InsertBlockSet(ctx, blockSet))
				if !spec.emptyBlockset {
					for idx, ref := range built[i].dataBlocks {
						f.must(f.db.InsertBlockSetEntry(ctx, blockSet.ID, idx, blockIDs[ref.Hash]))
					}
					for idx, ref := range built[i].listBlocks {
						f.must(f.db.InsertBlockListHash(ctx, blockSet.ID, idx, ref.Hash))
					}
				}
				blockSets[key] = blockSet
			}
			lookup.BlocksetID = blockSet.ID
		}
		f.must(f.db.InsertFileLookup(ctx, lookup))
		f.must(f.db.InsertFileSetEntry(ctx, f.filesetID, lookup.ID))
	}
}

// restoreStandard 是整版本恢复测试的标准数据。
type restoreStandard struct {
	*restoreFixture
	big    []byte
	small  []byte
	nested []byte
}

// restoreBuildStandard 构造标准版本：多块文件、单块文件、空文件、嵌套目录、
// 两个目录与（可用时）符号链接。
func restoreBuildStandard(t *testing.T) *restoreStandard {
	t.Helper()
	f := restoreNewFixture(t)
	big := restoreBytes(2*1024*1024+512*1024, 7)
	small := []byte("hello autobackup restore\n")
	nested := []byte("nested content")

	f.addDir("sub")
	f.addDir("deep/a/b")
	f.addFile("big.bin", big)
	f.addFileMeta("small.txt", small, 0o640, 0)
	f.addEmptyFile("empty.txt")
	f.addFile("sub/nested.txt", nested)
	if f.canSymlink {
		f.addSymlink("link.txt", "small.txt")
	}
	f.build()
	return &restoreStandard{restoreFixture: f, big: big, small: small, nested: nested}
}

// restoreProbeSymlink 判断当前机器能否创建符号链接（Windows 需要权限）。
func restoreProbeSymlink(t *testing.T, dir string) bool {
	t.Helper()
	link := filepath.Join(dir, ".symlink-probe")
	if err := os.Symlink("probe-target", link); err != nil {
		return false
	}
	_ = os.Remove(link)
	return true
}

// restoreWarningContains 判断告警列表是否包含子串。
func restoreWarningContains(warnings []string, substr string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, substr) {
			return true
		}
	}
	return false
}

// restoreCheckFile 断言恢复后的文件与源逐字节一致。
func restoreCheckFile(t *testing.T, root, rel string, want []byte) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取恢复文件 %s 失败: %v", rel, err)
	}
	if len(got) != len(want) {
		t.Fatalf("文件 %s 大小 = %d，期望 %d", rel, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("文件 %s 第 %d 字节不一致", rel, i)
		}
	}
}

// restoreCheckAbsent 断言路径不存在。
func restoreCheckAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("路径 %s 不应存在", path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("检查路径 %s 失败: %v", path, err)
	}
}

// restoreCheckNoFile 断言路径没有恢复；路径本身在目标平台非法时 Lstat 会
// 返回错误，同样视为未创建。
func restoreCheckNoFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("路径 %s 不应存在", path)
	}
}

// restoreCheckMtime 断言 mtime 与期望相差不超过 2 秒。
func restoreCheckMtime(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("读取 %s 元数据失败: %v", path, err)
	}
	diff := fi.ModTime().Sub(restoreTestMtime())
	if diff > 2*time.Second {
		diff = -diff
	}
	if diff > 2*time.Second {
		t.Fatalf("%s 的 mtime = %v，期望接近 %v", path, fi.ModTime(), restoreTestMtime())
	}
}

// restoreCheckMode 在 Unix 上断言权限位；Windows 只保证可写，不做断言。
func restoreCheckMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("读取 %s 元数据失败: %v", path, err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Fatalf("%s 的权限 = %04o，期望 %04o", path, got, want)
	}
}

// restoreAssertNoTmp 断言恢复目录下没有残留临时文件。
func restoreAssertNoTmp(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, ".autobackup-restore-") && strings.HasSuffix(name, ".tmp") {
			t.Errorf("发现残留临时文件: %s", path)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("遍历恢复目录失败: %v", err)
	}
}

// restoreRewriteZipEntry 重写 zip 中的一个条目，用于制造哈希损坏。
func restoreRewriteZipEntry(t *testing.T, path, entryName string, data []byte) {
	t.Helper()
	src, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("打开测试卷失败: %v", err)
	}
	type entry struct {
		name string
		data []byte
	}
	entries := make([]entry, 0, len(src.File))
	found := false
	for _, file := range src.File {
		if file.FileInfo().IsDir() {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			_ = src.Close()
			t.Fatalf("打开条目 %s 失败: %v", file.Name, err)
		}
		content, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			_ = src.Close()
			t.Fatalf("读取条目 %s 失败: %v", file.Name, err)
		}
		if file.Name == entryName {
			content = data
			found = true
		}
		entries = append(entries, entry{name: file.Name, data: content})
	}
	if err := src.Close(); err != nil {
		t.Fatalf("关闭测试卷失败: %v", err)
	}
	if !found {
		t.Fatalf("卷 %s 中缺少条目 %s", path, entryName)
	}

	tmp := path + ".rewrite"
	file, err := os.Create(tmp)
	if err != nil {
		t.Fatalf("创建重写卷失败: %v", err)
	}
	writer := zip.NewWriter(file)
	for _, item := range entries {
		zipEntry, err := writer.Create(item.name)
		if err != nil {
			t.Fatalf("创建条目 %s 失败: %v", item.name, err)
		}
		if _, err := zipEntry.Write(item.data); err != nil {
			t.Fatalf("写入条目 %s 失败: %v", item.name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭重写 zip 失败: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("关闭重写卷失败: %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("替换测试卷失败: %v", err)
	}
}
