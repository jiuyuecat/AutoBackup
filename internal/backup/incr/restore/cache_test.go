package restore

import (
	"bytes"
	"context"
	"testing"

	"autobackup/internal/backup/incr/index"
)

// restoreCacheFixture 构造两个引用同一 blockset 的多块文件，并返回夹具、
// 文件内容与块序列的块数。两个文件内容相同，build 会复用同一个 blockset。
func restoreCacheFixture(t *testing.T) (*restoreFixture, []byte, int) {
	t.Helper()
	f := restoreNewFixture(t)
	data := restoreBytes(2*1024*1024+512*1024, 11)
	f.addFile("copy-a.bin", data)
	f.addFile("copy-b.bin", append([]byte(nil), data...))
	f.build()

	ctx := context.Background()
	lookups, err := f.db.ListFileLookupsByFileSet(ctx, f.filesetID)
	if err != nil {
		t.Fatalf("读取版本条目失败: %v", err)
	}
	var blocksetID int64
	files := 0
	for _, lookup := range lookups {
		if lookup.Type != "file" {
			continue
		}
		files++
		if blocksetID == 0 {
			blocksetID = lookup.BlocksetID
		}
		if lookup.BlocksetID != blocksetID {
			t.Fatalf("测试夹具未复用 blockset：文件 %s 的 blockset = %d，期望 %d",
				lookup.Path, lookup.BlocksetID, blocksetID)
		}
	}
	if files != 2 || blocksetID == 0 {
		t.Fatalf("测试夹具文件数 = %d，blockset = %d，期望 2 个文件共享非空 blockset", files, blocksetID)
	}

	entries, err := f.db.ListBlockSetEntries(ctx, blocksetID)
	if err != nil {
		t.Fatalf("读取块序列失败: %v", err)
	}
	if len(entries) < 2 {
		t.Fatalf("测试数据块数 = %d，期望多块文件", len(entries))
	}
	return f, data, len(entries)
}

// restoreCountBlockQueries 返回按类别统计的计数与可注入引擎/导出路径的钩子。
func restoreCountBlockQueries(t *testing.T) (map[string]int, func(kind string)) {
	t.Helper()
	counts := make(map[string]int)
	return counts, func(kind string) { counts[kind]++ }
}

// TestRestoreCachesBlockQueries 两个文件共享同一 blockset 时，每个 blockset
// 与块记录在一次恢复内只查询一次，恢复结果不变。
func TestRestoreCachesBlockQueries(t *testing.T) {
	f, data, blockCount := restoreCacheFixture(t)
	counts, hook := restoreCountBlockQueries(t)

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	engine.blockQueryHook = hook
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Restored != 2 || report.Bytes != int64(2*len(data)) {
		t.Errorf("Restored = %d, Bytes = %d，期望 2 / %d", report.Restored, report.Bytes, 2*len(data))
	}
	if len(report.Errors) != 0 || len(report.Warnings) != 0 {
		t.Errorf("恢复不应产生错误/警告: errors=%v warnings=%v", report.Errors, report.Warnings)
	}

	restoreCheckFile(t, f.restoreDir, "copy-a.bin", data)
	restoreCheckFile(t, f.restoreDir, "copy-b.bin", data)

	if counts["blockset"] != 1 {
		t.Errorf("GetBlockSet 查询次数 = %d，期望 1", counts["blockset"])
	}
	if counts["blocksetentry"] != 1 {
		t.Errorf("ListBlockSetEntries 查询次数 = %d，期望 1", counts["blocksetentry"])
	}
	if counts["block"] != blockCount {
		t.Errorf("GetBlock 查询次数 = %d，期望 %d", counts["block"], blockCount)
	}
}

// TestExportZipCachesBlockQueries 导出路径同样复用 blockset/块查询缓存，
// 导出内容不变。
func TestExportZipCachesBlockQueries(t *testing.T) {
	f, data, blockCount := restoreCacheFixture(t)
	counts, hook := restoreCountBlockQueries(t)

	var buf bytes.Buffer
	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
		queryHook: hook,
	}, &buf)
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	if result.Files != 2 || result.Bytes != int64(2*len(data)) {
		t.Errorf("Files = %d, Bytes = %d，期望 2 / %d", result.Files, result.Bytes, 2*len(data))
	}
	if len(result.Warnings) != 0 {
		t.Errorf("导出不应产生警告: %v", result.Warnings)
	}

	entries := exportEntries(t, exportReadZip(t, buf.Bytes()))
	for _, name := range []string{"copy-a.bin", "copy-b.bin"} {
		file, ok := entries[name]
		if !ok {
			t.Fatalf("导出缺少条目 %s，实际 %v", name, exportNames(entries))
		}
		exportCheckFileEntry(t, file, data)
	}

	if counts["blockset"] != 1 {
		t.Errorf("GetBlockSet 查询次数 = %d，期望 1", counts["blockset"])
	}
	if counts["blocksetentry"] != 1 {
		t.Errorf("ListBlockSetEntries 查询次数 = %d，期望 1", counts["blocksetentry"])
	}
	if counts["block"] != blockCount {
		t.Errorf("GetBlock 查询次数 = %d，期望 %d", counts["block"], blockCount)
	}
}

// TestBlockStoreBlockCacheLRU 验证已校验块数据缓存有界且按最近使用淘汰。
func TestBlockStoreBlockCacheLRU(t *testing.T) {
	s := newBlockStore(t.TempDir())
	defer s.close()

	for i := int64(1); i <= maxCachedBlocks+5; i++ {
		s.remember(i, []byte{byte(i)})
	}
	if _, ok := s.cached(1); ok {
		t.Fatal("最久未使用的块应被淘汰")
	}
	data, ok := s.cached(int64(maxCachedBlocks + 5))
	if !ok || data[0] != byte(maxCachedBlocks+5) {
		t.Fatalf("最新块应命中缓存，data=%v ok=%v", data, ok)
	}
	// 命中会把条目移到末尾；继续写入时它比更早的条目活得更久。
	if _, ok := s.cached(6); !ok {
		t.Fatal("缓存内块 6 应命中")
	}
	for i := int64(maxCachedBlocks + 6); i <= maxCachedBlocks+15; i++ {
		s.remember(i, []byte{byte(i)})
	}
	if _, ok := s.cached(6); !ok {
		t.Fatal("刚访问的块 6 不应被淘汰")
	}
	if _, ok := s.cached(7); ok {
		t.Fatal("未被访问的旧块 7 应被淘汰")
	}
	s.close()
	if _, ok := s.cached(int64(maxCachedBlocks + 15)); ok {
		t.Fatal("close 应清空块缓存")
	}
}

// TestBlockStoreCloseClearsVolumes 验证 close 清空卷记录（与 open/LRU 的清理对齐），
// 且反复创建/关闭 blockStore 不会累积卷记录引用。
func TestBlockStoreCloseClearsVolumes(t *testing.T) {
	s := newBlockStore(t.TempDir())
	s.volumes[1] = &index.RemoteVolume{Name: "a.dblock.zip"}
	s.volumes[2] = &index.RemoteVolume{Name: "b.dblock.zip"}
	if len(s.volumes) != 2 {
		t.Fatalf("准备卷记录失败: %d", len(s.volumes))
	}
	s.close()
	if len(s.volumes) != 0 {
		t.Fatalf("close 后卷记录数 = %d, want 0", len(s.volumes))
	}
	// 重复关闭保持为空。
	s.close()
	if len(s.volumes) != 0 {
		t.Fatalf("重复 close 后卷记录数 = %d, want 0", len(s.volumes))
	}

	// 反复创建/关闭不累积：每个新实例的卷记录都是空的。
	for i := 0; i < 100; i++ {
		next := newBlockStore(t.TempDir())
		if len(next.volumes) != 0 {
			t.Fatalf("第 %d 个新 blockStore 的卷记录非空: %d", i, len(next.volumes))
		}
		next.volumes[int64(i)] = &index.RemoteVolume{Name: "x.dblock.zip"}
		next.close()
		if len(next.volumes) != 0 {
			t.Fatalf("第 %d 个 blockStore close 后卷记录未清空: %d", i, len(next.volumes))
		}
	}
}
