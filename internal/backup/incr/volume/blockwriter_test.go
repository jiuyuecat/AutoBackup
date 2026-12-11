package volume

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
)

func TestBlockWriterSeal(t *testing.T) {
	dir := t.TempDir()
	fixed := testNow()
	w, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     "task",
		Blocksize:  4,
		DblockSize: 1024,
		SourceOS:   "windows",
		Now:        func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}
	defer func() { _ = w.Abort() }()
	for _, sub := range []string{DirBlocks, DirIndexes} {
		if info, err := os.Stat(filepath.Join(dir, sub)); err != nil || !info.IsDir() {
			t.Fatalf("NewBlockWriter 应提前创建布局目录 %s: %v", sub, err)
		}
	}
	blocks := [][]byte{[]byte("abcd"), []byte("efgh"), []byte("ij")}
	for _, data := range blocks {
		if err := w.Add(core.HashBase64(data), data); err != nil {
			t.Fatalf("Add(%q): %v", data, err)
		}
	}

	wantRefs := make([]core.BlockRef, len(blocks))
	for i, data := range blocks {
		wantRefs[i] = core.BlockRef{Hash: core.HashBase64(data), Size: int64(len(data))}
	}
	if got := w.Blocks(); !reflect.DeepEqual(got, wantRefs) {
		t.Fatalf("Blocks() = %v, want %v", got, wantRefs)
	}
	if w.ShouldSeal() {
		t.Fatalf("小块数据不应触发封卷")
	}

	vol, err := w.Seal()
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if vol == nil {
		t.Fatal("Seal 返回 nil 卷")
	}

	namePattern := regexp.MustCompile(`^task_b[0-9a-f]{32}\.dblock\.zip$`)
	if !namePattern.MatchString(vol.Name) {
		t.Fatalf("dblock 文件名 %q 不符合格式", vol.Name)
	}
	wantPath := Path(dir, vol.Name)
	if vol.Path != wantPath {
		t.Fatalf("Path = %q, want %q", vol.Path, wantPath)
	}
	if got, want := filepath.Dir(vol.Path), filepath.Join(dir, DirBlocks); got != want {
		t.Fatalf("dblock 目录 = %q, want %q", got, want)
	}
	if !filepath.IsAbs(vol.Path) {
		t.Fatalf("Path 不是绝对路径: %q", vol.Path)
	}
	info, err := os.Stat(vol.Path)
	if err != nil {
		t.Fatalf("正式卷不存在: %v", err)
	}
	if vol.Size != info.Size() {
		t.Fatalf("Size = %d, 实际文件 %d", vol.Size, info.Size())
	}
	if vol.Hash != fileHash(t, vol.Path) {
		t.Fatalf("整体哈希与文件内容不一致")
	}

	entries := readZipEntries(t, vol.Path)
	wantManifest := `{"format":"autobackup/1","volume_type":"blocks","task_id":"task",` +
		`"source_os":"windows","created_at":"2026-12-08T03:04:05Z","blocksize":4,` +
		`"hash_algorithm":"SHA256","compression":"zip"}`
	if string(entries[manifestName]) != wantManifest {
		t.Fatalf("manifest 内容不符:\n got %s\nwant %s", entries[manifestName], wantManifest)
	}
	if len(entries) != len(blocks)+1 {
		t.Fatalf("zip 条目数 = %d, want %d: %v", len(entries), len(blocks)+1, entries)
	}
	for _, data := range blocks {
		hash := core.HashBase64(data)
		if got, ok := entries[hash]; !ok {
			t.Fatalf("zip 缺少块条目 %s", hash)
		} else if string(got) != string(data) {
			t.Fatalf("块 %s 内容 = %q, want %q", hash, got, data)
		}
	}
	assertTempClean(t, dir)

	if err := w.Add(core.HashBase64([]byte("zz")), []byte("zz")); err == nil {
		t.Fatal("封卷后 Add 应返回错误")
	}
	if _, err := w.Seal(); err == nil {
		t.Fatal("重复 Seal 应返回错误")
	}
	if err := w.Abort(); err != nil {
		t.Fatalf("封卷后 Abort 应为 no-op，实际 %v", err)
	}
	if _, err := os.Stat(vol.Path); err != nil {
		t.Fatalf("Abort 不应删除已封卷文件: %v", err)
	}
}

func TestBlockWriterSizeAndShouldSeal(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     "small",
		Blocksize:  64,
		DblockSize: 74, // 阈值 = 10 字节
		SourceOS:   "linux",
		Now:        testNow,
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}
	defer func() { _ = w.Abort() }()

	if w.ShouldSeal() {
		t.Fatal("空写入器不应需要封卷")
	}
	initial, err := w.sink.currentSize()
	if err != nil {
		t.Fatalf("读取初始卷大小失败: %v", err)
	}

	// currentSize 统计真正写到临时文件的压缩字节，deflate 缓冲未刷出时
	// 可以暂时为 0；写足够多的块后计数必须增长并触发封卷。
	for i := 0; i < 200; i++ {
		data := make([]byte, 64)
		if _, err := rand.Read(data); err != nil {
			t.Fatalf("生成随机块失败: %v", err)
		}
		if err := w.Add(core.HashBase64(data), data); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}

	after, err := w.sink.currentSize()
	if err != nil {
		t.Fatalf("读取写入后卷大小失败: %v", err)
	}
	if after <= initial {
		t.Fatalf("卷大小未增长: initial=%d after=%d", initial, after)
	}
	if !w.ShouldSeal() {
		t.Fatalf("超过 dblock_size-blocksize 后应触发封卷，size=%d", after)
	}
}

func TestBlockWriterAbort(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     "abort",
		Blocksize:  8,
		DblockSize: 1024,
		SourceOS:   "windows",
		Now:        testNow,
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}

	data := []byte("abcdefgh")
	if err := w.Add(core.HashBase64(data), data); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := w.Abort(); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if err := w.Abort(); err != nil {
		t.Fatalf("重复 Abort 应返回 nil，实际 %v", err)
	}
	assertTempClean(t, dir)

	// 目标目录下除 tmp 与布局子目录外不应有任何文件。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录失败: %v", err)
	}
	allowed := map[string]bool{DirTemp: true, DirBlocks: true, DirIndexes: true}
	for _, entry := range entries {
		if !allowed[entry.Name()] {
			t.Fatalf("Abort 后残留文件 %s", entry.Name())
		}
	}

	if err := w.Add(core.HashBase64(data), data); err == nil {
		t.Fatal("Abort 后 Add 应返回错误")
	}
	if _, err := w.Seal(); err == nil {
		t.Fatal("Abort 后 Seal 应返回错误")
	}
}

func TestBlockWriterAddRejectsBadHash(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     "badhash",
		Blocksize:  8,
		DblockSize: 1024,
		SourceOS:   "windows",
		Now:        testNow,
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}
	defer func() { _ = w.Abort() }()

	err = w.Add("not-the-real-hash", []byte("abcdefgh"))
	requireErrorContains(t, err, "哈希不匹配")

	// 失败之后不应记录任何块。
	if got := w.Blocks(); len(got) != 0 {
		t.Fatalf("哈希校验失败后 Blocks() = %v, want 空", got)
	}
}

func TestBlockWriterDuplicateBlock(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     "dup",
		Blocksize:  8,
		DblockSize: 1024,
		SourceOS:   "windows",
		Now:        testNow,
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}
	defer func() { _ = w.Abort() }()

	data := []byte("abcdefgh")
	hash := core.HashBase64(data)
	if err := w.Add(hash, data); err != nil {
		t.Fatalf("首次 Add: %v", err)
	}
	requireErrorContains(t, w.Add(hash, data), "重复")
}

func TestBlockWriterSealWithoutBlocks(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     "empty",
		Blocksize:  8,
		DblockSize: 1024,
		SourceOS:   "windows",
		Now:        testNow,
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}
	defer func() { _ = w.Abort() }()

	if _, err := w.Seal(); !errors.Is(err, ErrNoBlocks) {
		t.Fatalf("Seal 空卷错误 = %v, want ErrNoBlocks", err)
	}

	// ErrNoBlocks 不应破坏写入器，仍可继续写入并封卷。
	data := []byte("abcdefgh")
	if err := w.Add(core.HashBase64(data), data); err != nil {
		t.Fatalf("空 Seal 后 Add: %v", err)
	}
	if _, err := w.Seal(); err != nil {
		t.Fatalf("空 Seal 后再次 Seal: %v", err)
	}
}

func TestBlockWriterSourceOSAndBlocksize(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     "linux-task",
		Blocksize:  4096,
		DblockSize: 1 << 20,
		SourceOS:   "linux",
		Now:        testNow,
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}
	defer func() { _ = w.Abort() }()

	data := []byte("abcdefgh")
	if err := w.Add(core.HashBase64(data), data); err != nil {
		t.Fatalf("Add: %v", err)
	}
	vol, err := w.Seal()
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	entries := readZipEntries(t, vol.Path)
	manifest, err := decodeManifest(entries[manifestName])
	if err != nil {
		t.Fatalf("解析 manifest 失败: %v", err)
	}
	if manifest.SourceOS != "linux" || manifest.Blocksize != 4096 {
		t.Fatalf("manifest = %+v, want source_os=linux blocksize=4096", manifest)
	}
}
