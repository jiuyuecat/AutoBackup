package restore

import (
	"bytes"
	"context"
	"testing"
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

// restoreCountBlockQueries 安装块查询计数钩子，返回按类别统计的计数。
func restoreCountBlockQueries(t *testing.T) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	old := blockQueryHook
	blockQueryHook = func(kind string) { counts[kind]++ }
	t.Cleanup(func() { blockQueryHook = old })
	return counts
}

// TestRestoreCachesBlockQueries 两个文件共享同一 blockset 时，每个 blockset
// 与块记录在一次恢复内只查询一次，恢复结果不变。
func TestRestoreCachesBlockQueries(t *testing.T) {
	f, data, blockCount := restoreCacheFixture(t)
	counts := restoreCountBlockQueries(t)

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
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
	counts := restoreCountBlockQueries(t)

	var buf bytes.Buffer
	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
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
