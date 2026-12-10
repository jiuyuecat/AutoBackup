package incr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/state"
)

// pipelineTestClock 是所有测试使用的固定时钟。
func pipelineTestClock() time.Time {
	return time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)
}

// pipelineHarness 把一次测试需要的源目录、目标目录、索引/锁目录与
// Pipeline 集中在一起。
type pipelineHarness struct {
	t        *testing.T
	root     string
	source   string
	target   string
	indexDir string
	lockDir  string
	bus      *state.Bus
	p        *Pipeline
}

func pipelineNewHarness(t *testing.T) *pipelineHarness {
	t.Helper()
	h := &pipelineHarness{t: t, root: t.TempDir()}
	h.source = filepath.Join(h.root, "source")
	h.target = filepath.Join(h.root, "target")
	h.indexDir = filepath.Join(h.root, "data", "index")
	h.lockDir = filepath.Join(h.root, "data", "locks")
	if err := os.MkdirAll(h.source, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	h.bus = state.New(0)
	fixed := pipelineTestClock()
	h.p = New(Options{
		IndexDir: h.indexDir,
		LockDir:  h.lockDir,
		Bus:      h.bus,
		Now:      func() time.Time { return fixed },
	})
	return h
}

// task 返回一个使用测试源/目标目录与默认块大小的增量任务。
func (h *pipelineHarness) task(id string) config.Task {
	return config.Task{
		ID:               id,
		Name:             id,
		Type:             config.TaskTypeIncremental,
		Enabled:          true,
		SourcePath:       h.source,
		TargetPath:       h.target,
		Schedule:         "02:00",
		CompressionLevel: 6,
		Blocksize:        1 << 20,
		DblockSize:       8 << 20,
	}
}

func (h *pipelineHarness) run(task config.Task) (Result, error) {
	return h.p.Run(context.Background(), task)
}

func (h *pipelineHarness) mustRun(task config.Task) Result {
	h.t.Helper()
	result, err := h.run(task)
	if err != nil {
		h.t.Fatalf("Run 失败: %v", err)
	}
	return result
}

// write 在源目录写入一个文件（父目录自动创建）。
func (h *pipelineHarness) write(rel string, data []byte) {
	h.t.Helper()
	pipelineWriteFile(h.t, h.source, rel, data)
}

func (h *pipelineHarness) mkdir(rel string) {
	h.t.Helper()
	pipelineMkdir(h.t, h.source, rel)
}

// openIndex 打开测试任务的索引库；测试结束时关闭。
func (h *pipelineHarness) openIndex(id string) *index.DB {
	h.t.Helper()
	db, err := index.Open(filepath.Join(h.indexDir, id+".db"))
	if err != nil {
		h.t.Fatalf("打开索引库失败: %v", err)
	}
	h.t.Cleanup(func() { _ = db.Close() })
	return db
}

func (h *pipelineHarness) dbPath(id string) string {
	return filepath.Join(h.indexDir, id+".db")
}

// pipelineWriteFile 创建父目录并写入文件。
func pipelineWriteFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("创建目录 %s 失败: %v", filepath.Dir(abs), err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		t.Fatalf("写入文件 %s 失败: %v", abs, err)
	}
}

func pipelineMkdir(t *testing.T, root, rel string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o755); err != nil {
		t.Fatalf("创建目录 %s 失败: %v", rel, err)
	}
}

// pipelinePattern 生成可重复的测试内容。
func pipelinePattern(size int64, seed int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte((i*31 + seed*7) % 251)
	}
	return data
}

// pipelineCheckDir 断言目录存在。
func pipelineCheckDir(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("目录不存在 %s: %v", path, err)
	}
	if !info.IsDir() {
		t.Fatalf("%s 不是目录", path)
	}
}

// pipelineVolumeFiles 返回目标目录布局中指定后缀的卷文件名（升序）。
// dlist 在根目录，dblock/dindex 在各自子目录。
func pipelineVolumeFiles(t *testing.T, dir, suffix string) []string {
	t.Helper()
	files, err := volume.ScanLayout(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatalf("扫描目标目录布局失败: %v", err)
	}
	names := make([]string, 0, len(files))
	for _, file := range files {
		if strings.HasSuffix(file.Name, suffix) {
			names = append(names, file.Name)
		}
	}
	sort.Strings(names)
	return names
}

// pipelineRootVolumeFiles 返回目标目录根目录（不含子目录）中指定后缀的文件名。
func pipelineRootVolumeFiles(t *testing.T, dir, suffix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatalf("读取目标目录失败: %v", err)
	}
	names := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.HasSuffix(entry.Name(), suffix) {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}

// pipelineFileSetAt 按从新到旧的位置返回版本与对应 dlist。
func pipelineFileSetAt(t *testing.T, db *index.DB, target string, position int) (*index.FileSet, *volume.DList) {
	t.Helper()
	filesets, err := db.ListFileSets(context.Background())
	if err != nil {
		t.Fatalf("读取版本列表失败: %v", err)
	}
	if position < 0 || position >= len(filesets) {
		t.Fatalf("版本位置 %d 超出范围（共 %d 个版本）", position, len(filesets))
	}
	fileset := filesets[position]
	vol, err := db.GetVolume(context.Background(), fileset.VolumeID)
	if err != nil {
		t.Fatalf("读取版本卷失败: %v", err)
	}
	dlist, err := volume.ReadFileList(volume.Path(target, vol.Name))
	if err != nil {
		t.Fatalf("读取 dlist %s 失败: %v", vol.Name, err)
	}
	return &fileset, dlist
}

// pipelineDListMap 把 dlist 记录按路径索引。
func pipelineDListMap(dlist *volume.DList) map[string]volume.FileListRecord {
	result := make(map[string]volume.FileListRecord, len(dlist.Files))
	for _, record := range dlist.Files {
		result[record.Path] = record
	}
	return result
}

// pipelineReadBlockFromIndex 按索引记录读取块内容并校验大小。
func pipelineReadBlockFromIndex(t *testing.T, db *index.DB, target string, block *index.Block) []byte {
	t.Helper()
	vol, err := db.GetVolume(context.Background(), block.VolumeID)
	if err != nil {
		t.Fatalf("读取块 %s 的卷失败: %v", block.Hash, err)
	}
	data, err := volume.ReadBlock(volume.Path(target, vol.Name), block.Hash)
	if err != nil {
		t.Fatalf("读取块 %s 失败: %v", block.Hash, err)
	}
	if int64(len(data)) != block.Size {
		t.Fatalf("块 %s 大小 = %d, want %d", block.Hash, len(data), block.Size)
	}
	return data
}

// pipelineReadRecord 按 dlist 记录从索引库与卷重建文件内容。
// 同时覆盖单块 blockhash 与多块 blocklists 两种解析路径。
func pipelineReadRecord(t *testing.T, db *index.DB, target string, record volume.FileListRecord, blocksize int64) []byte {
	t.Helper()
	ctx := context.Background()

	if record.BlockHash != "" {
		if len(record.BlockLists) != 0 {
			t.Fatalf("记录 %s 同时包含 blockhash 与 blocklists", record.Path)
		}
		block, err := db.FindBlock(ctx, record.BlockHash, record.Size)
		if err != nil {
			t.Fatalf("查找文件 %s 的块失败: %v", record.Path, err)
		}
		return pipelineReadBlockFromIndex(t, db, target, block)
	}

	if len(record.BlockLists) > 0 {
		dataBlocks := (record.Size + blocksize - 1) / blocksize
		remainingRaw := dataBlocks * sha256.Size
		remainingFile := record.Size
		var out []byte

		for _, listHash := range record.BlockLists {
			listSize := blocksize
			if remainingRaw < listSize {
				listSize = remainingRaw
			}
			listBlock, err := db.FindBlock(ctx, listHash, listSize)
			if err != nil {
				t.Fatalf("查找文件 %s 的 blocklist 块 %s 失败: %v", record.Path, listHash, err)
			}
			listData := pipelineReadBlockFromIndex(t, db, target, listBlock)
			if len(listData)%sha256.Size != 0 {
				t.Fatalf("blocklist 块长度 %d 不是 %d 的倍数", len(listData), sha256.Size)
			}
			remainingRaw -= listSize
			for off := 0; off < len(listData); off += sha256.Size {
				blockSize := blocksize
				if remainingFile < blockSize {
					blockSize = remainingFile
				}
				hash := base64.RawURLEncoding.EncodeToString(listData[off : off+sha256.Size])
				block, err := db.FindBlock(ctx, hash, blockSize)
				if err != nil {
					t.Fatalf("查找文件 %s 的数据块 %s（%d 字节）失败: %v", record.Path, hash, blockSize, err)
				}
				out = append(out, pipelineReadBlockFromIndex(t, db, target, block)...)
				remainingFile -= blockSize
			}
		}
		if remainingRaw != 0 || remainingFile != 0 {
			t.Fatalf("文件 %s 的 blocklist 未覆盖全部内容: raw=%d, file=%d", record.Path, remainingRaw, remainingFile)
		}
		return out
	}

	if record.Size != 0 {
		t.Fatalf("文件 %s 的大小为 %d 但没有块字段", record.Path, record.Size)
	}
	return nil
}

// pipelineVerifyVersion 校验 dlist 覆盖 expect 中的每个文件且内容逐字节一致。
func pipelineVerifyVersion(t *testing.T, db *index.DB, target string, dlist *volume.DList, blocksize int64, expect map[string][]byte) {
	t.Helper()
	byPath := pipelineDListMap(dlist)
	var fileCount int64
	for path, want := range expect {
		record, ok := byPath[path]
		if !ok {
			t.Fatalf("新版本缺少文件 %s", path)
		}
		if record.Type != "file" {
			t.Fatalf("%s 的类型 = %q, want file", path, record.Type)
		}
		if record.Size != int64(len(want)) {
			t.Fatalf("%s 的大小 = %d, want %d", path, record.Size, len(want))
		}
		got := pipelineReadRecord(t, db, target, record, blocksize)
		if !bytes.Equal(got, want) {
			t.Fatalf("%s 的内容不一致: got %d 字节, want %d 字节", path, len(got), len(want))
		}
		fileCount++
	}
	if dlist.FileSet.FileCount != fileCount {
		t.Fatalf("fileset.file_count = %d, want %d", dlist.FileSet.FileCount, fileCount)
	}
	var total int64
	for _, data := range expect {
		total += int64(len(data))
	}
	if dlist.FileSet.TotalSize != total {
		t.Fatalf("fileset.total_size = %d, want %d", dlist.FileSet.TotalSize, total)
	}
	if !dlist.FileSet.IsFull {
		t.Fatal("fileset.is_full 应为 true")
	}
}

// pipelineQueryInt 直接读取索引库的一个计数结果。
// 用于确认唯一约束/行数这类 DAO 没有列表接口的事实。
func pipelineQueryInt(t *testing.T, dbPath, query string, args ...any) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("打开索引库查询连接失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	var value int
	if err := db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("执行查询 %q 失败: %v", query, err)
	}
	return value
}

// pipelineTmpResidue 返回 .tmp 下本任务前缀的普通文件。
func pipelineTmpResidue(t *testing.T, target, taskID string) []string {
	t.Helper()
	tmpDir := filepath.Join(target, ".tmp")
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatalf("读取临时目录失败: %v", err)
	}
	prefix := taskID + "_"
	residue := make([]string, 0)
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
			residue = append(residue, entry.Name())
		}
	}
	return residue
}

func TestPipelineFirstRun(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("first")
	task.Filters = []config.Filter{{Kind: config.FilterKindExclude, Pattern: `\.log$`}}

	big := pipelinePattern(2*1024*1024+512*1024, 1) // 2.5 MiB -> 3 个数据块 + 1 个 blocklist 块
	h.write("root.txt", []byte("hello"))
	h.write("empty.txt", nil)
	h.write("dirA/a.txt", []byte("abc"))
	h.write("dirA/sub/nested.txt", []byte("nested"))
	h.write("中文 目录/空格 文件.txt", []byte("中文内容"))
	h.write("big.bin", big)
	h.write("skip.log", []byte("excluded"))
	h.mkdir("emptyDir")

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("首次运行应创建新版本")
	}
	if result.Timestamp == "" {
		t.Fatal("新版本应返回 Timestamp")
	}
	if result.Files != 6 {
		t.Fatalf("Files = %d, want 6", result.Files)
	}
	want := map[string][]byte{
		"root.txt":            []byte("hello"),
		"empty.txt":           nil,
		"dirA/a.txt":          []byte("abc"),
		"dirA/sub/nested.txt": []byte("nested"),
		"中文 目录/空格 文件.txt":     []byte("中文内容"),
		"big.bin":             big,
	}
	var wantBytes int64
	for _, data := range want {
		wantBytes += int64(len(data))
	}
	if result.Bytes != wantBytes {
		t.Fatalf("Bytes = %d, want %d", result.Bytes, wantBytes)
	}
	if result.UploadedBlocks == 0 {
		t.Fatal("首次运行应上传块")
	}

	if got := len(pipelineVolumeFiles(t, h.target, ".dblock.zip")); got != 1 {
		t.Fatalf("dblock 数量 = %d, want 1", got)
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dindex.zip")); got != 1 {
		t.Fatalf("dindex 数量 = %d, want 1", got)
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dlist.zip")); got != 1 {
		t.Fatalf("dlist 数量 = %d, want 1", got)
	}
	// 分层布局：dblock/ 与 dindex/ 存在，根目录只有 dlist。
	pipelineCheckDir(t, filepath.Join(h.target, volume.DirBlocks))
	pipelineCheckDir(t, filepath.Join(h.target, volume.DirIndexes))
	for _, suffix := range []string{".dblock.zip", ".dindex.zip"} {
		if got := pipelineRootVolumeFiles(t, h.target, suffix); len(got) != 0 {
			t.Fatalf("根目录不应有 %s 卷，实际 %v", suffix, got)
		}
	}
	if _, err := os.Stat(filepath.Join(h.target, ".tmp")); err == nil {
		t.Fatal("成功运行后空的 .tmp 目录应被删除")
	}

	db := h.openIndex(task.ID)
	ctx := context.Background()
	filesets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}
	if len(filesets) != 1 {
		t.Fatalf("版本数 = %d, want 1", len(filesets))
	}
	lookups, err := db.ListFileLookupsByFileSet(ctx, filesets[0].ID)
	if err != nil {
		t.Fatalf("ListFileLookupsByFileSet: %v", err)
	}
	// 6 个文件 + dirA、dirA/sub、中文 目录、emptyDir 共 10 个条目。
	if len(lookups) != 10 {
		t.Fatalf("版本条目数 = %d, want 10", len(lookups))
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dblock.zip")); got != 1 {
		t.Fatalf("dblock 数量 = %d, want 1", got)
	}
	blocksVolumes, err := db.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatalf("ListVolumes(blocks): %v", err)
	}
	if len(blocksVolumes) != 1 {
		t.Fatalf("blocks 卷记录数 = %d, want 1", len(blocksVolumes))
	}
	blocks, err := db.ListBlocksByVolume(ctx, blocksVolumes[0].ID)
	if err != nil {
		t.Fatalf("ListBlocksByVolume: %v", err)
	}
	// big: 3 数据块 + 1 blocklist；其余 4 个小文件各 1 块。
	if len(blocks) != 8 {
		t.Fatalf("块数 = %d, want 8", len(blocks))
	}
	for _, block := range blocks {
		pipelineReadBlockFromIndex(t, db, h.target, &block)
	}

	if got := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM blockset"); got != 5 {
		t.Fatalf("blockset 行数 = %d, want 5（空文件不建 blockset）", got)
	}

	_, dlist := pipelineFileSetAt(t, db, h.target, 0)
	byPath := pipelineDListMap(dlist)
	if len(dlist.Files) != 10 {
		t.Fatalf("dlist 条目数 = %d, want 10", len(dlist.Files))
	}
	if _, ok := byPath["skip.log"]; ok {
		t.Fatal("被 exclude 的文件不应写入 dlist")
	}
	bigRecord := byPath["big.bin"]
	if bigRecord.BlockHash != "" || len(bigRecord.BlockLists) != 1 {
		t.Fatalf("big.bin 应以 blocklists 记录: %+v", bigRecord)
	}
	rootRecord := byPath["root.txt"]
	if rootRecord.BlockHash == "" || len(rootRecord.BlockLists) != 0 {
		t.Fatalf("root.txt 应以 blockhash 记录: %+v", rootRecord)
	}
	emptyRecord := byPath["empty.txt"]
	if emptyRecord.BlockHash != "" || len(emptyRecord.BlockLists) != 0 || emptyRecord.Size != 0 {
		t.Fatalf("空文件记录不正确: %+v", emptyRecord)
	}
	for i := 1; i < len(dlist.Files); i++ {
		if dlist.Files[i-1].Path >= dlist.Files[i].Path {
			t.Fatalf("dlist 未按路径升序: %q >= %q", dlist.Files[i-1].Path, dlist.Files[i].Path)
		}
	}

	pipelineVerifyVersion(t, db, h.target, dlist, task.Blocksize, want)
}

func TestPipelineSecondRunNoChanges(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("nochange")
	h.write("a.txt", []byte("alpha"))
	h.write("dir/b.bin", pipelinePattern(2*1024*1024+1024, 2))
	h.mustRun(task)

	beforeBlocks := pipelineVolumeFiles(t, h.target, ".dblock.zip")
	beforeIndexes := pipelineVolumeFiles(t, h.target, ".dindex.zip")
	beforeLists := pipelineVolumeFiles(t, h.target, ".dlist.zip")

	result, err := h.run(task)
	if err != nil {
		t.Fatalf("第二次 Run 失败: %v", err)
	}
	if result.NewVersion {
		t.Fatal("无变化时不应创建新版本")
	}
	if result.Timestamp != "" {
		t.Fatalf("无变化时 Timestamp 应为空，实际 %q", result.Timestamp)
	}
	if result.UploadedBlocks != 0 || result.UploadedBytes != 0 {
		t.Fatalf("无变化时不应上传块，实际 %d 块 / %d 字节", result.UploadedBlocks, result.UploadedBytes)
	}
	if got := pipelineVolumeFiles(t, h.target, ".dblock.zip"); len(got) != len(beforeBlocks) {
		t.Fatalf("dblock 数量变化: %d -> %d", len(beforeBlocks), len(got))
	}
	if got := pipelineVolumeFiles(t, h.target, ".dindex.zip"); len(got) != len(beforeIndexes) {
		t.Fatalf("dindex 数量变化: %d -> %d", len(beforeIndexes), len(got))
	}
	if got := pipelineVolumeFiles(t, h.target, ".dlist.zip"); len(got) != len(beforeLists) {
		t.Fatalf("dlist 数量变化: %d -> %d", len(beforeLists), len(got))
	}

	db := h.openIndex(task.ID)
	filesets, err := db.ListFileSets(context.Background())
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}
	if len(filesets) != 1 {
		t.Fatalf("版本数 = %d, want 1", len(filesets))
	}
}

func TestPipelineChangedBlockOnly(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("changed")
	original := pipelinePattern(2*1024*1024+512*1024, 3)
	h.write("big.bin", original)
	h.write("stable.txt", []byte("stable"))
	h.mustRun(task)

	db := h.openIndex(task.ID)
	_, firstDList := pipelineFileSetAt(t, db, h.target, 0)

	modified := make([]byte, len(original))
	copy(modified, original)
	// 修改中间 1MiB，保持文件大小不变。
	for i := task.Blocksize; i < 2*task.Blocksize; i++ {
		modified[i] = byte((int(modified[i]) + 97) % 251)
	}
	h.write("big.bin", modified)
	later := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(h.source, "big.bin"), later, later); err != nil {
		t.Fatalf("修改 big.bin mtime 失败: %v", err)
	}

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("文件变化后应创建新版本")
	}
	if result.Changed == 0 {
		t.Fatal("应记录 changed")
	}
	if result.UploadedBlocks == 0 || result.UploadedBlocks > 2 {
		t.Fatalf("UploadedBlocks = %d, want 1..2（1 个数据块 + 1 个 blocklist）", result.UploadedBlocks)
	}
	if result.ReusedBlocks == 0 {
		t.Fatal("应复用未变化的块")
	}

	filesets, err := db.ListFileSets(context.Background())
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}
	if len(filesets) != 2 {
		t.Fatalf("版本数 = %d, want 2", len(filesets))
	}
	_, secondDList := pipelineFileSetAt(t, db, h.target, 0)

	want := map[string][]byte{"big.bin": modified, "stable.txt": []byte("stable")}
	pipelineVerifyVersion(t, db, h.target, secondDList, task.Blocksize, want)

	firstByPath := pipelineDListMap(firstDList)
	secondByPath := pipelineDListMap(secondDList)
	if firstByPath["big.bin"].BlockLists[0] == secondByPath["big.bin"].BlockLists[0] {
		t.Fatal("修改文件后 blocklist 哈希应变化")
	}
	if firstByPath["stable.txt"].BlockHash != secondByPath["stable.txt"].BlockHash {
		t.Fatal("未变化文件的 blockhash 应保持一致")
	}
	// 旧版本仍可重建。
	oldWant := map[string][]byte{"big.bin": original, "stable.txt": []byte("stable")}
	pipelineVerifyVersion(t, db, h.target, firstDList, task.Blocksize, oldWant)
}

func TestPipelineAddAndDeleteFile(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("adddel")
	h.write("a.txt", []byte("aaa"))
	h.write("b.txt", []byte("bbb"))
	h.mustRun(task)

	db := h.openIndex(task.ID)
	_, firstDList := pipelineFileSetAt(t, db, h.target, 0)

	if err := os.Remove(filepath.Join(h.source, "b.txt")); err != nil {
		t.Fatalf("删除 b.txt 失败: %v", err)
	}
	h.write("c.txt", []byte("ccc"))

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("新增/删除文件后应创建新版本")
	}
	if result.Deleted != 1 {
		t.Fatalf("Deleted = %d, want 1", result.Deleted)
	}

	_, secondDList := pipelineFileSetAt(t, db, h.target, 0)
	pipelineVerifyVersion(t, db, h.target, secondDList, task.Blocksize,
		map[string][]byte{"a.txt": []byte("aaa"), "c.txt": []byte("ccc")})
	secondByPath := pipelineDListMap(secondDList)
	if _, ok := secondByPath["b.txt"]; ok {
		t.Fatal("新版本不应包含已删除文件")
	}
	if _, ok := pipelineDListMap(firstDList)["b.txt"]; !ok {
		t.Fatal("旧版本应仍包含 b.txt")
	}
	pipelineVerifyVersion(t, db, h.target, firstDList, task.Blocksize,
		map[string][]byte{"a.txt": []byte("aaa"), "b.txt": []byte("bbb")})
}

func TestPipelineDirectoryMtimeChange(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("dirmtime")
	h.write("dirA/a.txt", []byte("abc"))
	h.mustRun(task)

	beforeBlocks := pipelineVolumeFiles(t, h.target, ".dblock.zip")
	beforeIndexes := pipelineVolumeFiles(t, h.target, ".dindex.zip")

	later := time.Date(2030, 2, 3, 4, 5, 6, 0, time.UTC)
	dirA := filepath.Join(h.source, "dirA")
	if err := os.Chtimes(dirA, later, later); err != nil {
		t.Fatalf("修改目录 mtime 失败: %v", err)
	}

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("目录 mtime 变化应创建新版本")
	}
	if result.Changed == 0 {
		t.Fatal("应记录变化的目录")
	}
	if result.UploadedBlocks != 0 {
		t.Fatalf("目录 mtime 变化不应上传块，实际 %d", result.UploadedBlocks)
	}
	if got := pipelineVolumeFiles(t, h.target, ".dblock.zip"); len(got) != len(beforeBlocks) {
		t.Fatalf("dblock 数量变化: %d -> %d", len(beforeBlocks), len(got))
	}
	if got := pipelineVolumeFiles(t, h.target, ".dindex.zip"); len(got) != len(beforeIndexes) {
		t.Fatalf("dindex 数量变化: %d -> %d", len(beforeIndexes), len(got))
	}

	db := h.openIndex(task.ID)
	_, dlist := pipelineFileSetAt(t, db, h.target, 0)
	pipelineVerifyVersion(t, db, h.target, dlist, task.Blocksize,
		map[string][]byte{"dirA/a.txt": []byte("abc")})
	dirRecord, ok := pipelineDListMap(dlist)["dirA"]
	if !ok {
		t.Fatal("新版本缺少目录 dirA")
	}
	if dirRecord.Type != "dir" || dirRecord.MtimeNS != later.UnixNano() {
		t.Fatalf("目录记录不正确: %+v", dirRecord)
	}
}
