package repair

import (
	"archive/zip"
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
	"autobackup/internal/backup/incr/orphan"
	incrrestore "autobackup/internal/backup/incr/restore"
	"autobackup/internal/backup/incr/verifytest"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
)

// warnSink 捕获 WARN 日志，用于校验原始完整错误仍保留在日志里。
type warnSink struct{ lines []string }

func (s *warnSink) AddLog(_, level, msg string) {
	if level == "warn" {
		s.lines = append(s.lines, msg)
	}
}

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
	ver, err := verifytest.Run(context.Background(), verifytest.Options{Task: task, IndexPath: indexPath})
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

// TestRepairSameHashDifferentSizeRows 同一 hash 不同 size 的重复行属于脏数据：
// 真实块按 (hash, size) 逐行迁移，脏行不得被误判为已覆盖，也不得迁移到新卷。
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
	if report.UnrecoveredBlocks != 1 {
		t.Fatalf("同 hash 不同 size 的脏行不应被误判覆盖，UnrecoveredBlocks=%d: %+v",
			report.UnrecoveredBlocks, report)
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
	if original.VolumeID == dupRow.VolumeID {
		t.Fatal("脏行不应与真实块一起迁移到新卷")
	}
	if dupRow.VolumeID != volumeRecord.ID {
		t.Fatalf("脏行应留在旧卷，volume_id=%d 期望 %d", dupRow.VolumeID, volumeRecord.ID)
	}
	if original.VolumeID == volumeRecord.ID {
		t.Fatal("真实块仍指向已删除的旧卷")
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

// TestRepairRemovesEmptyTmpDirOnSuccess 验证修复写卷创建的 tmp 在成功结束
// 后为空并被删除。
func TestRepairRemovesEmptyTmpDirOnSuccess(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	dblocks := repairTestDBlocks(t, target)
	if len(dblocks) == 0 {
		t.Fatal("没有 dblock")
	}
	if err := os.Remove(dblocks[0]); err != nil {
		t.Fatalf("删除 dblock 失败: %v", err)
	}

	report, err := Run(context.Background(), Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if report.UnrecoveredBlocks != 0 {
		t.Fatalf("不应有未恢复块: %+v", report.Errors)
	}
	if _, err := os.Stat(volume.TempDir(target)); !os.IsNotExist(err) {
		t.Fatalf("成功修复后空的 tmp 应删除，stat 错误 = %v", err)
	}
}

// TestRepairKeepsNonEmptyTmpDirOnFailure 验证修复失败时非空 tmp 不会被删除。
func TestRepairKeepsNonEmptyTmpDirOnFailure(t *testing.T) {
	task, _, target, _, _, _ := repairTestSetup(t)
	tmpDir := volume.TempDir(target)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("创建 tmp 失败: %v", err)
	}
	keep := filepath.Join(tmpDir, "keep.tmp")
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatalf("写入保留文件失败: %v", err)
	}

	badIndex := filepath.Join(t.TempDir(), "index-is-dir")
	if err := os.MkdirAll(badIndex, 0o755); err != nil {
		t.Fatalf("创建错误索引路径失败: %v", err)
	}
	if _, err := Run(context.Background(), Options{Task: task, IndexPath: badIndex}); err == nil {
		t.Fatal("索引路径不可用时修复应失败")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("失败后非空 tmp 应保留: %v", err)
	}
}

// TestRepairQuarantinesOldVolumesOutsideOrphanScan 验证坏 dblock 修复后旧
// dindex 被移到 corrupt-* 归档目录，不会出现在未记录卷/其他文件报告中。
func TestRepairQuarantinesOldVolumesOutsideOrphanScan(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	dindexes, err := filepath.Glob(filepath.Join(target, volume.DirIndexes, "*.dindex.zip"))
	if err != nil || len(dindexes) == 0 {
		t.Fatalf("没有 dindex: %v", err)
	}
	oldIndex := dindexes[0]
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
	if report.UnrecoveredBlocks != 0 || len(report.Errors) != 0 {
		t.Fatalf("修复不完整: %+v / %v", report, report.Errors)
	}

	if _, err := os.Stat(oldIndex); !os.IsNotExist(err) {
		t.Fatalf("旧 dindex 应移出 dindex/，stat 错误 = %v", err)
	}
	archiveDir := filepath.Join(target, "corrupt-20261210_010203")
	if _, err := os.Stat(filepath.Join(archiveDir, filepath.Base(oldIndex))); err != nil {
		t.Fatalf("旧 dindex 应归档到 %s: %v", archiveDir, err)
	}

	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	orphanReport, err := orphan.Analyze(context.Background(), orphan.Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("分析未记录卷失败: %v", err)
	}
	if len(orphanReport.Items) != 0 {
		t.Errorf("修复后不应有未记录卷: %+v", orphanReport.Items)
	}
	if len(orphanReport.Others) != 0 {
		t.Errorf("修复后不应有其他文件: %+v", orphanReport.Others)
	}
}

// TestRunMissingIndexDoesNotCreateDB 索引库不存在时返回 ErrIndexUnavailable，
// 不能通过 index.Open 新建空库并误报“校验通过”。
func TestRunMissingIndexDoesNotCreateDB(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	task := repairTestTask(root, source, target)
	indexPath := filepath.Join(root, "data", "index", task.ID+".db")

	for _, verifyOnly := range []bool{true, false} {
		_, err := Run(context.Background(), Options{
			Task: task, IndexPath: indexPath, VerifyOnly: verifyOnly,
		})
		if !errors.Is(err, ErrIndexUnavailable) {
			t.Fatalf("VerifyOnly=%v 错误 = %v，期望 ErrIndexUnavailable", verifyOnly, err)
		}
		if _, statErr := os.Stat(indexPath); !os.IsNotExist(statErr) {
			t.Fatalf("VerifyOnly=%v 不应创建索引库，stat 错误 = %v", verifyOnly, statErr)
		}
		if _, statErr := os.Stat(filepath.Dir(indexPath)); !os.IsNotExist(statErr) {
			t.Fatalf("VerifyOnly=%v 不应创建索引目录，stat 错误 = %v", verifyOnly, statErr)
		}
	}
}

// TestVerifyOnlyLeavesTempDir 仅校验模式不得迁移或删除目标目录中的 tmp。
func TestVerifyOnlyLeavesTempDir(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	tmpDir := volume.TempDir(target)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("创建 tmp 失败: %v", err)
	}
	if _, err := Run(context.Background(), Options{
		Task: task, IndexPath: indexPath, VerifyOnly: true,
	}); err != nil {
		t.Fatalf("仅校验失败: %v", err)
	}
	if _, err := os.Stat(tmpDir); err != nil {
		t.Fatalf("仅校验不应删除空 tmp: %v", err)
	}
}

// TestRepairReportCapsWarningsAndErrors 警告/错误超过上限后只累计计数。
func TestRepairReportCapsWarningsAndErrors(t *testing.T) {
	report := &Report{}
	r := &runner{report: report}
	for i := 0; i < maxReportItems+7; i++ {
		r.warn("警告 %d", i)
		r.addError("错误 %d", i)
	}
	r.finalizeReport()

	if len(report.Warnings) != maxReportItems+1 {
		t.Fatalf("Warnings 条数 = %d，期望 %d", len(report.Warnings), maxReportItems+1)
	}
	if got := report.Warnings[maxReportItems]; !strings.Contains(got, "7 条警告") {
		t.Errorf("Warnings 汇总 = %q，期望包含 7 条警告", got)
	}
	if len(report.Errors) != maxReportItems+1 {
		t.Fatalf("Errors 条数 = %d，期望 %d", len(report.Errors), maxReportItems+1)
	}
	if got := report.Errors[maxReportItems]; !strings.Contains(got, "7 条错误") {
		t.Errorf("Errors 汇总 = %q，期望包含 7 条错误", got)
	}
}

// TestRepairMultipleBadDBlocksSingleScan 多个坏 dblock 只扫描一次源目录，
// 恢复的块按卷分发并全部写回。
func TestRepairMultipleBadDBlocksSingleScan(t *testing.T) {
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

	aData := repairTestRandom(t, (1<<20)+12345)
	bData := repairTestRandom(t, (1<<20)+54321)
	repairTestWrite(t, source, "a.bin", aData)
	repairTestWrite(t, source, "b.bin", bData)

	task := repairTestTask(root, source, target)
	// 阈值 = DblockSize - Blocksize = 0，每个块封一个卷，保证有多个 dblock。
	task.DblockSize = 1 << 20
	pipeline := incr.New(incr.Options{IndexDir: indexDir, LockDir: lockDir})
	if _, err := pipeline.Run(context.Background(), task); err != nil {
		t.Fatalf("创建增量备份失败: %v", err)
	}

	dblocks := repairTestDBlocks(t, target)
	if len(dblocks) < 3 {
		t.Fatalf("dblock 数量 = %d，期望至少 3", len(dblocks))
	}
	for _, path := range dblocks[:2] {
		if err := os.Remove(path); err != nil {
			t.Fatalf("删除 dblock %s 失败: %v", path, err)
		}
	}

	scans := 0
	hook := func() { scans++ }

	report, err := runWith(context.Background(), Options{
		Task: task, IndexPath: filepath.Join(indexDir, task.ID+".db"),
	}, hook)
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if scans != 1 {
		t.Fatalf("源目录扫描次数 = %d，期望 1", scans)
	}
	if report.UnrecoveredBlocks != 0 {
		t.Fatalf("不应有未恢复块: %+v", report.Errors)
	}
	if report.RecoveredBlocks == 0 {
		t.Fatalf("应报告恢复的块: %+v", report)
	}

	restoreDir, restoreReport := repairTestRestore(t, task, indexDir, target)
	if len(restoreReport.Errors) > 0 {
		t.Fatalf("修复后恢复失败: %v", restoreReport.Errors)
	}
	for name, want := range map[string][]byte{"a.bin": aData, "b.bin": bData} {
		got, err := os.ReadFile(filepath.Join(restoreDir, name))
		if err != nil {
			t.Fatalf("读取恢复文件 %s 失败: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("恢复文件 %s 内容不一致", name)
		}
	}
}

// repairRemoveDBlockManifest 删除 dblock 中的 manifest.json 后重写 zip。
func repairRemoveDBlockManifest(t *testing.T, path string) {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("打开 dblock 失败: %v", err)
	}
	defer func() { _ = zr.Close() }()

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	found := false
	for _, file := range zr.File {
		if file.Name == "manifest.json" {
			found = true
			continue
		}
		if err := zw.Copy(file); err != nil {
			t.Fatalf("复制 zip 条目 %s 失败: %v", file.Name, err)
		}
	}
	if !found {
		t.Fatal("dblock 中未找到 manifest.json")
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 zip 失败: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("写回 dblock 失败: %v", err)
	}
}

// TestRepairStaleDBlockRecordConverges 块可读但 remotevolume.size/hash 陈旧时，
// repair 重新计算并更新记录；第二次运行不再把它报告为坏卷。
func TestRepairStaleDBlockRecordConverges(t *testing.T) {
	task, _, _, indexPath, _, _ := repairTestSetup(t)
	ctx := context.Background()

	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	volumes, err := db.ListVolumes(ctx, "blocks")
	if err != nil || len(volumes) == 0 {
		_ = db.Close()
		t.Fatalf("读取数据卷失败: %v", err)
	}
	record := volumes[0]
	if err := db.UpdateVolumeSizeHash(ctx, record.ID, record.Size+123, strings.Repeat("A", 43)); err != nil {
		_ = db.Close()
		t.Fatalf("写入陈旧卷记录失败: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	report, err := Run(ctx, Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if !strings.Contains(strings.Join(report.Warnings, "\n"), "卷记录已按磁盘内容更新") {
		t.Fatalf("缺少卷记录更新警告: %v", report.Warnings)
	}
	found := false
	for _, name := range report.RepairedMetadata {
		if name == record.Name {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("RepairedMetadata 未记录 %s: %v", record.Name, report.RepairedMetadata)
	}

	second, err := Run(ctx, Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("第二次修复失败: %v", err)
	}
	if len(second.BadVolumes) != 0 {
		t.Fatalf("更新记录后不应再报告坏卷: %+v", second.BadVolumes)
	}
}

// TestRepairReportsUnrepairableManifest manifest 缺失时单独列为不可修复项，
// 不重写卷、不重复报块错误。
func TestRepairReportsUnrepairableManifest(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	dblocks := repairTestDBlocks(t, target)
	if len(dblocks) == 0 {
		t.Fatal("没有 dblock")
	}
	repairRemoveDBlockManifest(t, dblocks[0])
	before := len(repairTestDBlocks(t, target))
	ctx := context.Background()

	report, err := Run(ctx, Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if len(report.UnrepairableVolumes) != 1 ||
		!strings.Contains(strings.Join(report.UnrepairableVolumes, "\n"), "manifest") {
		t.Fatalf("UnrepairableVolumes = %v，期望 1 条 manifest 记录", report.UnrepairableVolumes)
	}
	if len(report.BadVolumes) != 0 {
		t.Fatalf("manifest 不可修复项不应进入 BadVolumes: %+v", report.BadVolumes)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "manifest") {
		t.Fatalf("Errors = %v，期望 1 条 manifest 错误", report.Errors)
	}
	if got := len(repairTestDBlocks(t, target)); got != before {
		t.Fatalf("manifest 缺失不应重写 dblock：before=%d after=%d", before, got)
	}

	second, err := Run(ctx, Options{Task: task, IndexPath: indexPath})
	if err != nil {
		t.Fatalf("第二次修复失败: %v", err)
	}
	if len(second.Errors) != 1 || len(second.UnrepairableVolumes) != 1 {
		t.Fatalf("第二次运行应只报一次 manifest 问题: errors=%v unrepairable=%v",
			second.Errors, second.UnrepairableVolumes)
	}
}

// TestWarnSimplifiesReportButKeepsRawLog 验证 warn 对“读取源文件…失败”这类
// IO 警告：报告里只保留中文短因（RepairDialog 读到的是干净文案），而完整
// 原始错误（绝对路径 + 英文）仍写入 WARN 日志供排障；业务警告保持原文。
func TestWarnSimplifiesReportButKeepsRawLog(t *testing.T) {
	sink := &warnSink{}
	logger, err := logfile.Open(logfile.Options{Dir: t.TempDir(), Level: "warn", Sink: sink})
	if err != nil {
		t.Fatalf("创建日志失败: %v", err)
	}
	defer func() { _ = logger.Close() }()

	r := &runner{opts: Options{Log: logger}}
	const raw = `读取源文件 world/session.lock 失败: 读取文件 D:\plot\world\session.lock 失败: read D:\plot\world\session.lock: The process cannot access the file because another process has locked a portion of the file.`
	r.warn("%s", raw)
	r.warn("仅校验模式：没有修改任何卷或索引库")

	if len(r.reportWarnings) != 2 {
		t.Fatalf("报告警告数 = %d，期望 2: %v", len(r.reportWarnings), r.reportWarnings)
	}
	if got := r.reportWarnings[0]; got != "跳过 session.lock：文件被其他程序占用" {
		t.Errorf("报告里的 IO 警告 = %q，期望简化短因", got)
	}
	if got := r.reportWarnings[1]; got != "仅校验模式：没有修改任何卷或索引库" {
		t.Errorf("业务警告不应被简化: %q", got)
	}
	// 完整原文必须留在 WARN 日志，不能从排障链路丢失。
	if len(sink.lines) != 2 || sink.lines[0] != raw {
		t.Errorf("WARN 日志未保留完整原文: %v", sink.lines)
	}
}
