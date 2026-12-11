package volume

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"autobackup/internal/backup/incr/core"
)

// writeReaderTestVolume 用真实写入器生成一个 dblock，返回卷名与块内容。
func writeReaderTestVolume(t *testing.T, dir, taskID string, blocks [][]byte) (string, map[string][]byte) {
	t.Helper()
	writer, err := NewBlockWriter(BlockWriterOptions{
		TargetDir:  dir,
		TaskID:     taskID,
		Blocksize:  1024,
		DblockSize: 1 << 20,
		SourceOS:   "windows",
		Now:        testNow,
	})
	if err != nil {
		t.Fatalf("NewBlockWriter: %v", err)
	}
	contents := make(map[string][]byte, len(blocks))
	for _, data := range blocks {
		hash := core.HashBase64(data)
		if _, exists := contents[hash]; exists {
			continue
		}
		if err := writer.Add(hash, data); err != nil {
			t.Fatalf("Add %s: %v", hash, err)
		}
		contents[hash] = data
	}
	sealed, err := writer.Seal()
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return sealed.Name, contents
}

func TestBlockReaderReadsAndCachesVolumes(t *testing.T) {
	dir := t.TempDir()
	alpha := []byte("abcdefgh")
	beta := []byte("ijkl")
	gamma := []byte("mnopqrst")

	vol1, blocks1 := writeReaderTestVolume(t, dir, "reader-a", [][]byte{alpha, beta})
	vol2, blocks2 := writeReaderTestVolume(t, dir, "reader-b", [][]byte{gamma})

	reader, err := NewBlockReader(dir)
	if err != nil {
		t.Fatalf("NewBlockReader: %v", err)
	}
	defer func() {
		if err := reader.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	// 同一卷重复读取不应重新打开 zip。
	for i := 0; i < 3; i++ {
		for hash, want := range blocks1 {
			got, err := reader.ReadBlock(vol1, hash)
			if err != nil {
				t.Fatalf("ReadBlock(%s): %v", hash, err)
			}
			if string(got) != string(want) {
				t.Fatalf("ReadBlock(%s) = %q，期望 %q", hash, got, want)
			}
		}
	}
	// 访问第二个卷后再回到第一个卷，仍命中缓存（上限 8）。
	for hash, want := range blocks2 {
		got, err := reader.ReadBlock(vol2, hash)
		if err != nil {
			t.Fatalf("ReadBlock(%s): %v", hash, err)
		}
		if string(got) != string(want) {
			t.Fatalf("ReadBlock(%s) = %q，期望 %q", hash, got, want)
		}
	}
	for hash := range blocks1 {
		if _, err := reader.ReadBlock(vol1, hash); err != nil {
			t.Fatalf("再次读取卷 1 的块 %s 失败: %v", hash, err)
		}
	}

	// 两个卷都应留在缓存中；重复读取命中缓存而非重新打开 zip。
	if len(reader.vols) != 2 {
		t.Fatalf("缓存卷数 = %d，期望 2", len(reader.vols))
	}
}

func TestBlockReaderErrors(t *testing.T) {
	dir := t.TempDir()
	data := []byte("payload")
	vol, _ := writeReaderTestVolume(t, dir, "reader-err", [][]byte{data})

	reader, err := NewBlockReader(dir)
	if err != nil {
		t.Fatalf("NewBlockReader: %v", err)
	}
	defer func() { _ = reader.Close() }()

	if _, err := reader.ReadBlock(vol, ""); err == nil {
		t.Fatal("空哈希应返回错误")
	}
	_, err = reader.ReadBlock(vol, core.HashBase64([]byte("missing")))
	requireErrorContains(t, err, "缺少块")

	// 不存在的卷。
	missingVol := "reader-err_b" + "0123456789abcdef0123456789abcdef" + ".dblock.zip"
	_, err = reader.ReadBlock(missingVol, core.HashBase64(data))
	requireErrorContains(t, err, "打开数据卷失败")

	// 不是 zip 的卷。
	notZipName := "reader-err_b11111111111111111111111111111111.dblock.zip"
	if err := EnsureLayout(dir); err != nil {
		t.Fatalf("EnsureLayout: %v", err)
	}
	if err := os.WriteFile(Path(dir, notZipName), []byte("this is not a zip"), 0o644); err != nil {
		t.Fatalf("写测试文件失败: %v", err)
	}
	_, err = reader.ReadBlock(notZipName, core.HashBase64(data))
	requireErrorContains(t, err, "打开数据卷失败")

	// 条目名正确但内容与名称哈希不一致。
	mismatchName := "reader-err_b22222222222222222222222222222222.dblock.zip"
	hash := core.HashBase64(data)
	writeTestZip(t, Path(dir, mismatchName), map[string][]byte{
		hash: []byte("different content"),
	})
	_, err = reader.ReadBlock(mismatchName, hash)
	requireErrorContains(t, err, "校验失败")

	// 越界卷名。
	for _, name := range []string{"../evil.dblock.zip", `dblock\x.dblock.zip`, "..", "."} {
		_, err := reader.ReadBlock(name, hash)
		requireErrorContains(t, err, "不是安全的文件名")
	}
}

func TestBlockReaderCloseIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	data := []byte("close-me")
	vol, _ := writeReaderTestVolume(t, dir, "reader-close", [][]byte{data})

	reader, err := NewBlockReader(dir)
	if err != nil {
		t.Fatalf("NewBlockReader: %v", err)
	}
	if _, err := reader.ReadBlock(vol, core.HashBase64(data)); err != nil {
		t.Fatalf("ReadBlock: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("重复 Close 应返回 nil: %v", err)
	}
	_, err = reader.ReadBlock(vol, core.HashBase64(data))
	requireErrorContains(t, err, "已关闭")

	// 空目标目录在构造时拒绝。
	if _, err := NewBlockReader(""); err == nil {
		t.Fatal("空目标目录应返回错误")
	}
}

func TestBlockReaderEvictsOldestVolume(t *testing.T) {
	dir := t.TempDir()
	data1 := []byte("volume-one")
	data2 := []byte("volume-two")
	vol1, blocks1 := writeReaderTestVolume(t, dir, "reader-lru-a", [][]byte{data1})
	vol2, blocks2 := writeReaderTestVolume(t, dir, "reader-lru-b", [][]byte{data2})

	reader, err := NewBlockReader(dir)
	if err != nil {
		t.Fatalf("NewBlockReader: %v", err)
	}
	defer func() { _ = reader.Close() }()
	reader.maxOpen = 1

	read := func(vol string, blocks map[string][]byte) {
		t.Helper()
		for hash, want := range blocks {
			got, err := reader.ReadBlock(vol, hash)
			if err != nil {
				t.Fatalf("ReadBlock(%s): %v", hash, err)
			}
			if string(got) != string(want) {
				t.Fatalf("ReadBlock(%s) = %q，期望 %q", hash, got, want)
			}
		}
	}
	read(vol1, blocks1)
	read(vol2, blocks2)
	read(vol1, blocks1)

	if len(reader.vols) > 1 {
		t.Fatalf("缓存卷数 = %d，超过上限 1", len(reader.vols))
	}
	if _, ok := reader.vols[vol1]; !ok {
		t.Fatal("最后一次访问的卷应在缓存中")
	}
	if _, ok := reader.vols[vol2]; ok {
		t.Fatal("被淘汰的卷不应仍在缓存中")
	}
}

func TestBlockReaderEvictReleasesFile(t *testing.T) {
	dir := t.TempDir()
	data := []byte("evict-me")
	vol, blocks := writeReaderTestVolume(t, dir, "reader-evict", [][]byte{data})

	reader, err := NewBlockReader(dir)
	if err != nil {
		t.Fatalf("NewBlockReader: %v", err)
	}
	defer func() { _ = reader.Close() }()

	for hash, want := range blocks {
		if _, err := reader.ReadBlock(vol, hash); err != nil {
			t.Fatalf("ReadBlock(%s): %v", hash, err)
		}
		if string(want) != string(data) {
			t.Fatalf("测试数据异常: %q", want)
		}
	}
	if err := reader.Evict(vol); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	// 句柄已释放，Windows 上也能删除卷文件。
	if err := os.Remove(Path(dir, vol)); err != nil {
		t.Fatalf("Evict 后删除卷文件失败: %v", err)
	}
	hash := core.HashBase64(data)
	_, err = reader.ReadBlock(vol, hash)
	requireErrorContains(t, err, "打开数据卷失败")

	// 未缓存的卷名直接返回 nil。
	if err := reader.Evict(vol); err != nil {
		t.Fatalf("重复 Evict 应返回 nil: %v", err)
	}
}

func TestBlockReaderConcurrent(t *testing.T) {
	dir := t.TempDir()
	volumes := make([]string, 0, 4)
	blocks := make([]map[string][]byte, 0, 4)
	for v := 0; v < 4; v++ {
		payload := make([][]byte, 0, 3)
		for b := 0; b < 3; b++ {
			payload = append(payload, []byte(fmt.Sprintf("vol-%d-block-%d", v, b)))
		}
		name, contents := writeReaderTestVolume(t, dir, fmt.Sprintf("reader-conc-%d", v), payload)
		volumes = append(volumes, name)
		blocks = append(blocks, contents)
	}

	reader, err := NewBlockReader(dir)
	if err != nil {
		t.Fatalf("NewBlockReader: %v", err)
	}
	defer func() { _ = reader.Close() }()
	// 小缓存强制并发读取时不断淘汰/重开，验证引用计数下句柄不会被提前关闭。
	reader.maxOpen = 2

	const workers = 8
	const rounds = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for round := 0; round < rounds; round++ {
				for i := range volumes {
					volIndex := (worker + i + round) % len(volumes)
					for hash, want := range blocks[volIndex] {
						got, err := reader.ReadBlock(volumes[volIndex], hash)
						if err != nil {
							errs <- fmt.Errorf("worker %d 读取 %s 失败: %w", worker, hash, err)
							return
						}
						if string(got) != string(want) {
							errs <- fmt.Errorf("worker %d 读取 %s = %q，期望 %q", worker, hash, got, want)
							return
						}
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
