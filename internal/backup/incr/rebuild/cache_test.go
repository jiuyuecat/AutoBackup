package rebuild

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/restore"
	"autobackup/internal/config"
)

// rebuildCacheCountBlockSets 统计原索引库中被文件引用的不同 blockset 数。
func rebuildCacheCountBlockSets(t *testing.T, db *index.DB) int {
	t.Helper()
	ctx := context.Background()
	filesets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("读取版本列表失败: %v", err)
	}
	seen := make(map[int64]bool)
	for _, fileset := range filesets {
		lookups, err := db.ListFileLookupsByFileSet(ctx, fileset.ID)
		if err != nil {
			t.Fatalf("读取版本 %d 的条目失败: %v", fileset.ID, err)
		}
		for _, lookup := range lookups {
			if lookup.BlocksetID != 0 {
				seen[lookup.BlocksetID] = true
			}
		}
	}
	return len(seen)
}

// rebuildCacheCountBlocks 统计原索引库的块记录总数。
func rebuildCacheCountBlocks(t *testing.T, db *index.DB) int {
	t.Helper()
	ctx := context.Background()
	volumes, err := db.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatalf("读取数据卷失败: %v", err)
	}
	total := 0
	for _, record := range volumes {
		blocks, err := db.ListBlocksByVolume(ctx, record.ID)
		if err != nil {
			t.Fatalf("读取数据卷 %d 的块失败: %v", record.ID, err)
		}
		total += len(blocks)
	}
	return total
}

// TestRunCachesFullHashAcrossVersions 两个版本包含同一个多块大文件时，重建
// 只读取并计算一次 full_hash；版本/文件/块数与恢复内容不变。
func TestRunCachesFullHashAcrossVersions(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	indexDir := filepath.Join(root, "data", "index")
	lockDir := filepath.Join(root, "data", "locks")
	for _, dir := range []string{source, target, indexDir, lockDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建测试目录失败: %v", err)
		}
	}

	now := time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)
	task := config.Task{
		ID:               "cachetask",
		Name:             "cachetask",
		Type:             config.TaskTypeIncremental,
		Enabled:          true,
		SourcePath:       source,
		TargetPath:       target,
		Schedule:         "02:00",
		CompressionLevel: 6,
		Blocksize:        4096,
		DblockSize:       1 << 20,
	}
	pipeline := incr.New(incr.Options{
		IndexDir: indexDir,
		LockDir:  lockDir,
		Now:      func() time.Time { return now },
	})
	runPipeline := func() {
		t.Helper()
		result, err := pipeline.Run(context.Background(), task)
		if err != nil {
			t.Fatalf("增量备份失败: %v", err)
		}
		if !result.NewVersion {
			t.Fatalf("预期生成新版本")
		}
	}
	writeSource := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, name), data, 0o644); err != nil {
			t.Fatalf("写入源文件 %s 失败: %v", name, err)
		}
	}

	big := make([]byte, 10000)
	for i := range big {
		big[i] = byte((i*31 + 7) % 251)
	}
	writeSource("big.bin", big)
	runPipeline()
	writeSource("note.txt", []byte("second version"))
	runPipeline()

	ctx := context.Background()
	originalDB, err := index.Open(filepath.Join(indexDir, task.ID+".db"))
	if err != nil {
		t.Fatalf("打开原索引库失败: %v", err)
	}
	defer func() { _ = originalDB.Close() }()
	originalFilesets, err := originalDB.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("读取原版本列表失败: %v", err)
	}
	originalBlocks := rebuildCacheCountBlocks(t, originalDB)
	originalBlockSets := rebuildCacheCountBlockSets(t, originalDB)

	computed := 0
	oldHook := fullHashComputeHook
	fullHashComputeHook = func() { computed++ }
	t.Cleanup(func() { fullHashComputeHook = oldHook })

	indexPath := filepath.Join(root, "rebuild", task.ID+".db")
	report, err := Run(ctx, Options{
		TaskID:    task.ID,
		TargetDir: target,
		IndexPath: indexPath,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("重建索引失败: %v", err)
	}

	if computed != 1 {
		t.Errorf("full_hash 计算次数 = %d，期望 1（第二版本应复用缓存）", computed)
	}
	if report.Versions != len(originalFilesets) {
		t.Errorf("Versions = %d，期望 %d", report.Versions, len(originalFilesets))
	}
	if report.Files != 3 {
		t.Errorf("Files = %d，期望 3（首个版本 1 个文件 + 第二个版本 2 个文件）", report.Files)
	}
	if report.Blocks != int64(originalBlocks) {
		t.Errorf("Blocks = %d，期望 %d", report.Blocks, originalBlocks)
	}
	if report.BlockSets != int64(originalBlockSets) {
		t.Errorf("BlockSets = %d，期望 %d", report.BlockSets, originalBlockSets)
	}

	// 恢复最新版本，确认缓存没有影响重建后的内容。
	restoreDir := filepath.Join(root, "restore")
	engine := restore.New(restore.Options{
		IndexDir:  filepath.Dir(indexPath),
		TaskID:    task.ID,
		TargetDir: restoreDir,
	})
	result, err := engine.Restore(ctx, restore.Request{}, task)
	if err != nil {
		t.Fatalf("恢复重建后的版本失败: %v", err)
	}
	if len(result.Errors) != 0 {
		t.Fatalf("恢复重建后的版本出错: %v", result.Errors)
	}
	got, err := os.ReadFile(filepath.Join(restoreDir, "big.bin"))
	if err != nil {
		t.Fatalf("读取恢复文件失败: %v", err)
	}
	if !bytes.Equal(got, big) {
		t.Fatalf("恢复的 big.bin 与源内容不一致（大小 %d / %d）", len(got), len(big))
	}
	if _, err := os.Stat(filepath.Join(restoreDir, "note.txt")); err != nil {
		t.Fatalf("最新版本缺少 note.txt: %v", err)
	}

	// 再确认重建后的 blockset.full_hash 与原内容一致。
	rebuiltDB, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开重建索引库失败: %v", err)
	}
	defer func() { _ = rebuiltDB.Close() }()
	latest, err := rebuiltDB.LatestFileSet(ctx)
	if err != nil {
		t.Fatalf("读取重建版本失败: %v", err)
	}
	lookups, err := rebuiltDB.ListFileLookupsByFileSet(ctx, latest.ID)
	if err != nil {
		t.Fatalf("读取重建版本条目失败: %v", err)
	}
	found := false
	for _, lookup := range lookups {
		if lookup.Path != "big.bin" {
			continue
		}
		blockSet, err := rebuiltDB.GetBlockSet(ctx, lookup.BlocksetID)
		if err != nil {
			t.Fatalf("读取重建块序列失败: %v", err)
		}
		if want := core.HashBase64(big); blockSet.FullHash != want {
			t.Fatalf("重建 blockset.full_hash = %s，期望 %s", blockSet.FullHash, want)
		}
		found = true
	}
	if !found {
		t.Fatalf("重建版本缺少 big.bin 条目")
	}
}
