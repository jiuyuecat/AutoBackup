package repair

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/index"
	incrrestore "autobackup/internal/backup/incr/restore"
	"autobackup/internal/backup/incr/verify"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
)

func repairTestTask(root, source, target string) config.Task {
	return config.Task{
		ID:         "repair1",
		Name:       "repair1",
		Type:       config.TaskTypeIncremental,
		Enabled:    true,
		SourcePath: source,
		TargetPath: target,
		Schedule:   "02:00",
		Blocksize:  1 << 20,
		DblockSize: 8 << 20,
	}
}

func repairTestWrite(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写入文件失败: %v", err)
	}
}

func repairTestRandom(t *testing.T, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatalf("生成随机数据失败: %v", err)
	}
	return data
}

func repairTestDBlocks(t *testing.T, target string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(target, volume.DirBlocks, "*.dblock.zip"))
	if err != nil {
		t.Fatalf("查找 dblock 失败: %v", err)
	}
	return matches
}

func repairTestSetup(t *testing.T) (config.Task, string, string, string, []byte, []byte) {
	t.Helper()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	indexDir := filepath.Join(root, "data", "index")
	lockDir := filepath.Join(root, "data", "locks")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	a := []byte("alpha repair test\n")
	b := repairTestRandom(t, 2<<20)
	repairTestWrite(t, source, "a.txt", a)
	repairTestWrite(t, source, "sub/b.bin", b)

	task := repairTestTask(root, source, target)
	pipeline := incr.New(incr.Options{IndexDir: indexDir, LockDir: lockDir})
	if _, err := pipeline.Run(context.Background(), task); err != nil {
		t.Fatalf("创建增量备份失败: %v", err)
	}
	return task, source, target, filepath.Join(indexDir, task.ID+".db"), a, b
}

func repairTestRestore(t *testing.T, task config.Task, indexDir, target string) (string, incrrestore.Report) {
	t.Helper()
	restoreDir := filepath.Join(t.TempDir(), "restore")
	engine := incrrestore.New(incrrestore.Options{
		IndexDir:  indexDir,
		TaskID:    task.ID,
		TargetDir: restoreDir,
		Conflict:  "overwrite",
	})
	report, err := engine.Restore(context.Background(), incrrestore.Request{}, task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	return restoreDir, report
}

func TestRepairMissingDBlockFromSource(t *testing.T) {
	task, _, target, indexPath, aData, bData := repairTestSetup(t)
	dblocks := repairTestDBlocks(t, target)
	if len(dblocks) == 0 {
		t.Fatal("没有 dblock")
	}
	if err := os.Remove(dblocks[0]); err != nil {
		t.Fatalf("删除 dblock 失败: %v", err)
	}

	report, err := Run(context.Background(), Options{Task: task, IndexPath: indexPath, Now: func() time.Time {
		return time.Date(2026, 12, 10, 1, 2, 3, 0, time.UTC)
	}})
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if len(report.BadVolumes) == 0 || report.RecoveredBlocks == 0 {
		t.Fatalf("报告未体现修复：%+v", report)
	}
	if report.UnrecoveredBlocks != 0 {
		t.Fatalf("不应有未恢复块: %d, errors=%v", report.UnrecoveredBlocks, report.Errors)
	}
	if report.AffectedFilesCount == 0 {
		t.Fatalf("影响分析为空: %+v", report)
	}
	if report.VolumesChecked == 0 {
		t.Fatalf("报告卷数量为 0: %+v", report)
	}

	restoreDir, restoreReport := repairTestRestore(t, task, filepath.Join(filepath.Dir(indexPath)), target)
	if len(restoreReport.Errors) > 0 {
		t.Fatalf("修复后恢复失败: %v", restoreReport.Errors)
	}
	gotA, err := os.ReadFile(filepath.Join(restoreDir, "a.txt"))
	if err != nil {
		t.Fatalf("读取恢复的 a.txt 失败: %v", err)
	}
	gotB, err := os.ReadFile(filepath.Join(restoreDir, "sub", "b.bin"))
	if err != nil {
		t.Fatalf("读取恢复的 b.bin 失败: %v", err)
	}
	if !bytes.Equal(gotA, aData) || !bytes.Equal(gotB, bData) {
		t.Fatal("修复后恢复内容与源不一致")
	}

	// 源目录本身未变；再跑一次 verify 模式，应该没有坏块。
	verifyReport, err := Run(context.Background(), Options{
		Task: task, IndexPath: indexPath, VerifyOnly: true,
	})
	if err != nil {
		t.Fatalf("二次校验失败: %v", err)
	}
	if verifyReport.UnrecoveredBlocks != 0 {
		t.Fatalf("二次校验仍有未恢复块: %+v", verifyReport)
	}
}

func TestRepairMissingDIndex(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	dindexes, err := filepath.Glob(filepath.Join(target, volume.DirIndexes, "*.dindex.zip"))
	if err != nil || len(dindexes) == 0 {
		t.Fatalf("没有 dindex: %v", err)
	}
	if err := os.Remove(dindexes[0]); err != nil {
		t.Fatalf("删除 dindex 失败: %v", err)
	}
	report, err := Run(context.Background(), Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("修复索引卷失败: %v", err)
	}
	if len(report.RepairedMetadata) == 0 {
		t.Fatalf("没有重建索引卷: %+v", report)
	}
	_, restoreReport := repairTestRestore(t, task, filepath.Join(filepath.Dir(indexPath)), target)
	if len(restoreReport.Errors) > 0 {
		t.Fatalf("重建 dindex 后恢复失败: %v", restoreReport.Errors)
	}
}

func TestRepairMissingDList(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	dlists, err := filepath.Glob(filepath.Join(target, "*.dlist.zip"))
	if err != nil || len(dlists) == 0 {
		t.Fatalf("没有 dlist: %v", err)
	}
	if err := os.Remove(dlists[0]); err != nil {
		t.Fatalf("删除 dlist 失败: %v", err)
	}
	report, err := Run(context.Background(), Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("修复清单卷失败: %v", err)
	}
	found := false
	for _, item := range report.RepairedMetadata {
		if strings.Contains(item, "清单卷") {
			found = true
		}
	}
	if !found {
		t.Fatalf("没有重建清单卷: %+v", report)
	}
	if len(report.Errors) > 0 {
		t.Fatalf("重建清单卷后不应有错误: %v", report.Errors)
	}
	ver, err := verify.Run(context.Background(), verify.Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("校验重建后的清单卷失败: %v", err)
	}
	if len(ver.Errors) > 0 {
		t.Fatalf("重建后的清单卷校验失败: %v", ver.Errors)
	}
}

func TestRepairWithoutSourceReportsUnrecoverable(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	dblocks := repairTestDBlocks(t, target)
	if len(dblocks) == 0 {
		t.Fatal("没有 dblock")
	}
	if err := os.Remove(dblocks[0]); err != nil {
		t.Fatalf("删除 dblock 失败: %v", err)
	}
	// 源目录整体移走，模拟源数据不可用。
	if err := os.RemoveAll(task.SourcePath); err != nil {
		t.Fatalf("删除源目录失败: %v", err)
	}

	report, err := Run(context.Background(), Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("修复运行失败: %v", err)
	}
	if report.UnrecoveredBlocks == 0 || len(report.Errors) == 0 {
		t.Fatalf("应报告不可恢复块: %+v", report)
	}
	if len(report.UnrecoverableFiles) == 0 {
		t.Fatalf("应报告不可恢复文件: %+v", report)
	}
}

// TestInspectCancelDoesNotRecordBadVolume 取消发生在校验中途时应返回
// context.Canceled，不能把取消误记为“计算 SHA256 失败”的坏卷。
func TestInspectCancelDoesNotRecordBadVolume(t *testing.T) {
	task, _, _, indexPath, _, _ := repairTestSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	report, err := Run(ctx, Options{
		Task:      task,
		IndexPath: indexPath,
		Progress: func(p Progress) {
			if p.Phase == "校验数据卷" {
				cancel()
			}
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("错误 = %v，期望 context.Canceled", err)
	}
	for _, bad := range report.BadVolumes {
		if strings.Contains(bad.Problem, "计算 SHA256") {
			t.Fatalf("取消被误记为坏卷: %+v", bad)
		}
	}
}

// TestRepairSameHashDifferentSizeRows 同一 hash 不同 size 的重复块行必须逐行
// 迁移 volume_id，不能因 map 以纯 hash 为键而丢行。
func TestRepairSameHashDifferentSizeRows(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	ctx := context.Background()

	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	volumes, err := db.ListVolumes(ctx, "blocks")
	if err != nil {
		_ = db.Close()
		t.Fatalf("读取卷列表失败: %v", err)
	}
	var block index.Block
	var volumeRecord index.RemoteVolume
	for _, vol := range volumes {
		blocks, listErr := db.ListBlocksByVolume(ctx, vol.ID)
		if listErr != nil {
			_ = db.Close()
			t.Fatalf("读取卷 %s 的块失败: %v", vol.Name, listErr)
		}
		if len(blocks) > 0 {
			block = blocks[0]
			volumeRecord = vol
			break
		}
	}
	if block.ID == 0 {
		_ = db.Close()
		t.Fatal("测试备份中没有块记录")
	}
	duplicate := &index.Block{Hash: block.Hash, Size: block.Size + 1, VolumeID: block.VolumeID}
	if err := db.InsertBlock(ctx, duplicate); err != nil {
		_ = db.Close()
		t.Fatalf("写入同 hash 不同 size 的块记录失败: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	// 删除块所属 dblock，迫使 repair 从源目录重新写入并迁移两条记录。
	if err := os.Remove(volume.Path(target, volumeRecord.Name)); err != nil {
		t.Fatalf("删除数据卷失败: %v", err)
	}

	report, err := Run(ctx, Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if report.UnrecoveredBlocks != 0 {
		t.Fatalf("同 hash 的块已从源目录恢复，不应有未恢复块: %+v", report)
	}
	foundWarning := false
	for _, warning := range report.Warnings {
		if strings.Contains(warning, "同哈希不同大小") {
			foundWarning = true
			break
		}
	}
	if !foundWarning {
		t.Fatalf("缺少同 hash 不同 size 的警告: %v", report.Warnings)
	}

	checkDB, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("重新打开索引库失败: %v", err)
	}
	defer func() { _ = checkDB.Close() }()
	original, err := checkDB.GetBlock(ctx, block.ID)
	if err != nil {
		t.Fatalf("读取原始块失败: %v", err)
	}
	dupRow, err := checkDB.GetBlock(ctx, duplicate.ID)
	if err != nil {
		t.Fatalf("读取重复块失败: %v", err)
	}
	if original.VolumeID != dupRow.VolumeID {
		t.Fatalf("两行 volume_id 不一致：%d / %d", original.VolumeID, dupRow.VolumeID)
	}
	if original.VolumeID == volumeRecord.ID {
		t.Fatal("块记录仍指向已删除的旧卷")
	}
	newVolume, err := checkDB.GetVolume(ctx, original.VolumeID)
	if err != nil {
		t.Fatalf("读取新卷失败: %v", err)
	}
	if newVolume.Type != "blocks" {
		t.Fatalf("新卷类型 = %q，期望 blocks", newVolume.Type)
	}

	restoreDir, restoreReport := repairTestRestore(t, task, filepath.Dir(indexPath), target)
	if len(restoreReport.Errors) > 0 {
		t.Fatalf("修复后恢复失败: %v", restoreReport.Errors)
	}
	if _, err := os.Stat(filepath.Join(restoreDir, "a.txt")); err != nil {
		t.Fatalf("修复后 a.txt 未恢复: %v", err)
	}
}

func TestVerifyOnlyDoesNotWrite(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	dblocks := repairTestDBlocks(t, target)
	if err := os.Remove(dblocks[0]); err != nil {
		t.Fatalf("删除 dblock 失败: %v", err)
	}
	before := len(repairTestDBlocks(t, target))
	_, err := Run(context.Background(), Options{Task: task, IndexPath: indexPath, VerifyOnly: true})
	if err != nil {
		t.Fatalf("仅校验失败: %v", err)
	}
	after := len(repairTestDBlocks(t, target))
	if before != after {
		t.Fatalf("仅校验不应写文件：before=%d after=%d", before, after)
	}
}
