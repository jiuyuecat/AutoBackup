package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
)

// 测试专用的卷类型取值；生产代码只按类型字符串过滤，不再维护同名常量。
const (
	testTypeBlocks = "blocks"
	testTypeIndex  = "index"
)

// ------------------------------- helpers ---------------------------------

func reconcileNewDB(t *testing.T) *index.DB {
	t.Helper()
	db, err := index.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("打开测试索引库失败: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("关闭测试索引库失败: %v", err)
		}
	})
	return db
}

func reconcileTask(id, target string) config.Task {
	return config.Task{ID: id, Name: id, Type: "incremental", TargetPath: target}
}

func reconcileWriteFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := volume.Path(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建卷子目录失败: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写入测试文件 %s 失败: %v", path, err)
	}
	return path
}

func reconcileInsertVolume(t *testing.T, db *index.DB, name, volumeType, state string, size int64) *index.RemoteVolume {
	t.Helper()
	v := &index.RemoteVolume{
		Name:      name,
		Type:      volumeType,
		State:     state,
		Size:      size,
		Hash:      "hash-" + name,
		CreatedAt: "2026-12-08T00:00:00Z",
	}
	if err := db.InsertVolume(context.Background(), v); err != nil {
		t.Fatalf("插入测试卷 %q 失败: %v", name, err)
	}
	return v
}

func reconcileInsertBlock(t *testing.T, db *index.DB, hash string, size, volumeID int64) *index.Block {
	t.Helper()
	b := &index.Block{Hash: hash, Size: size, VolumeID: volumeID}
	if err := db.InsertBlock(context.Background(), b); err != nil {
		t.Fatalf("插入测试块 %q 失败: %v", hash, err)
	}
	return b
}

func reconcileBlockVolumeName(taskID, hex32 string) string {
	return taskID + "_b" + hex32 + ".dblock.zip"
}

func reconcileIndexVolumeName(taskID, hex32 string) string {
	return taskID + "_i" + hex32 + ".dindex.zip"
}

func reconcileListVolumeName(taskID string) string {
	return taskID + "_20261208_030000.dlist.zip"
}

func reconcileContains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func reconcileWarningContains(warnings []string, substr string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, substr) {
			return true
		}
	}
	return false
}

func reconcileVolumeState(t *testing.T, db *index.DB, name string) string {
	t.Helper()
	v, err := db.GetVolumeByName(context.Background(), name)
	if err != nil {
		t.Fatalf("读取测试卷 %q 失败: %v", name, err)
	}
	return v.State
}

// reconcileWriteJournal 写入一个 pending 清单并返回其路径。
func reconcileWriteJournal(t *testing.T, target, taskID string, volumes []string) string {
	t.Helper()
	tmpDir := volume.TempDir(target)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("创建 tmp 失败: %v", err)
	}
	data, err := json.Marshal(pendingJournalFile{TaskID: taskID, Volumes: volumes})
	if err != nil {
		t.Fatalf("编码 pending 清单失败: %v", err)
	}
	path := filepath.Join(tmpDir, taskID+".pending.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写入 pending 清单失败: %v", err)
	}
	return path
}

// ------------------------------- tests -----------------------------------

func TestRunKeepsConsistentVolume(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("a", 32))
	path := reconcileWriteFile(t, target, name, []byte("consistent-volume"))
	if want := filepath.Join(target, volume.DirBlocks, name); path != want {
		t.Fatalf("dblock 应写入 %s，实际 %s", want, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("读取测试卷大小失败: %v", err)
	}
	reconcileInsertVolume(t, db, name, testTypeBlocks, stateUploaded, info.Size())

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(report.Missing) != 0 {
		t.Errorf("Missing = %v，期望为空", report.Missing)
	}
	if len(report.Extra) != 0 {
		t.Errorf("Extra = %v，期望为空", report.Extra)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Warnings = %v，期望为空", report.Warnings)
	}
	if report.TemporaryRemoved != 0 {
		t.Errorf("TemporaryRemoved = %d，期望 0", report.TemporaryRemoved)
	}
	if report.OrphanBlocks != 0 {
		t.Errorf("OrphanBlocks = %d，期望 0", report.OrphanBlocks)
	}
	if state := reconcileVolumeState(t, db, name); state != stateUploaded {
		t.Errorf("卷状态 = %q，期望 %q", state, stateUploaded)
	}
}

func TestRunMarksMissingVolume(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("b", 32))
	reconcileInsertVolume(t, db, name, testTypeBlocks, stateUploaded, 100)

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if !reconcileContains(report.Missing, name) {
		t.Errorf("Missing = %v，期望包含 %q", report.Missing, name)
	}
	if len(report.Extra) != 0 {
		t.Errorf("Extra = %v，期望为空", report.Extra)
	}
	if state := reconcileVolumeState(t, db, name); state != stateMissing {
		t.Errorf("卷状态 = %q，期望 %q", state, stateMissing)
	}

	// 第二次运行：卷仍缺失，状态稳定，不应重复产生 warning。
	report2, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("第二次对账失败: %v", err)
	}
	if !reconcileContains(report2.Missing, name) {
		t.Errorf("第二次 Missing = %v，期望包含 %q", report2.Missing, name)
	}
	if len(report2.Warnings) != 0 {
		t.Errorf("第二次 Warnings = %v，已 missing 的卷不应重复记 warning", report2.Warnings)
	}
	if state := reconcileVolumeState(t, db, name); state != stateMissing {
		t.Errorf("第二次卷状态 = %q，期望 %q", state, stateMissing)
	}
}

func TestRunReportsExtraVolumeAndKeepsFile(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	name := reconcileListVolumeName(task.ID)
	path := reconcileWriteFile(t, target, name, []byte("interrupted-run"))

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if !reconcileContains(report.Extra, name) {
		t.Errorf("Extra = %v，期望包含 %q", report.Extra, name)
	}
	if len(report.Missing) != 0 {
		t.Errorf("Missing = %v，期望为空", report.Missing)
	}
	if !reconcileWarningContains(report.Warnings, "索引库未记录的卷") {
		t.Errorf("Warnings = %v，期望包含多余卷的汇总说明", report.Warnings)
	}
	if len(report.Warnings) != 1 {
		t.Errorf("Warnings = %v，多余卷应只产生一条汇总 warning", report.Warnings)
	}
	if !reconcileWarningContains(report.Warnings, "dlist 1 / dblock 0 / dindex 0") {
		t.Errorf("Warnings = %v，期望包含卷类型分布", report.Warnings)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("多余卷文件不应被删除: %v", err)
	}

	// 再次运行结果稳定，文件仍然保留。
	report2, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("第二次对账失败: %v", err)
	}
	if !reconcileContains(report2.Extra, name) {
		t.Errorf("第二次 Extra = %v，期望包含 %q", report2.Extra, name)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("第二次对账后多余卷文件不应被删除: %v", err)
	}
}

func TestRunRecognizesDListSequenceSuffix(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	// 同一秒内的第二个 dlist（_2 后缀）也是正式卷，不能被误判为缺失。
	name := task.ID + "_20261208_030000_2.dlist.zip"
	path := reconcileWriteFile(t, target, name, []byte("sequence-list"))
	reconcileInsertVolume(t, db, name, "files", stateUploaded, int64(len("sequence-list")))

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(report.Missing) != 0 {
		t.Errorf("Missing = %v，_2 后缀 dlist 不应被判为缺失", report.Missing)
	}
	if len(report.Extra) != 0 {
		t.Errorf("Extra = %v，_2 后缀 dlist 不应被判为未记录", report.Extra)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Warnings = %v，期望为空", report.Warnings)
	}
	if state := reconcileVolumeState(t, db, name); state != stateUploaded {
		t.Errorf("卷状态 = %q，期望保持 %q", state, stateUploaded)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("卷文件不应被删除: %v", err)
	}
}

func TestRunCleansPendingDListSequenceSuffix(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	name := task.ID + "_20261208_030000_2.dlist.zip"
	path := reconcileWriteFile(t, target, name, []byte("pending-list"))
	journal := reconcileWriteJournal(t, target, task.ID, []string{name})

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.PendingRemoved != 1 {
		t.Errorf("PendingRemoved = %d，期望 1", report.PendingRemoved)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("pending 的 _2 后缀 dlist 应被删除，stat 错误 = %v", err)
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Errorf("处理完成后 pending 清单应删除，stat 错误 = %v", err)
	}
	if len(report.Extra) != 0 {
		t.Errorf("Extra = %v，已清理的 pending 卷不应计入汇总", report.Extra)
	}
}

func TestRunCleansOnlyStrictVolumeNames(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	invalid := []string{
		"task01_b" + strings.Repeat("A", 32) + ".dblock.zip",  // 大写 hex
		"task01_b" + strings.Repeat("a", 31) + ".dblock.zip",  // 长度不足
		"task01_2026120_030000.dlist.zip",                     // 日期位数不足
		"task01_20261208_03000.dlist.zip",                     // 秒位数不足
		"task01_20261208_030000_0.dlist.zip",                  // 序号必须为正
		"task010_b" + strings.Repeat("a", 32) + ".dblock.zip", // 其他任务
		"notes.txt",
	}
	for _, name := range invalid {
		reconcileWriteFile(t, target, name, []byte("ignored"))
	}

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(report.Extra) != 0 {
		t.Errorf("Extra = %v，不符合命名规则的文件不应计入", report.Extra)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Warnings = %v，期望为空", report.Warnings)
	}
}

func TestRunRemovesTemporaryVolumeBlocksAndFile(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)
	ctx := context.Background()

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("c", 32))
	path := reconcileWriteFile(t, target, name, []byte("partial-volume"))
	vol := reconcileInsertVolume(t, db, name, testTypeBlocks, stateTemporary, int64(len("partial-volume")))
	block := reconcileInsertBlock(t, db, "temporary-block", 8, vol.ID)

	report, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.TemporaryRemoved != 1 {
		t.Errorf("TemporaryRemoved = %d，期望 1", report.TemporaryRemoved)
	}
	if report.OrphanBlocks != 0 {
		t.Errorf("OrphanBlocks = %d，期望 0", report.OrphanBlocks)
	}
	if len(report.Missing) != 0 || len(report.Extra) != 0 {
		t.Errorf("Missing = %v, Extra = %v，期望均为空", report.Missing, report.Extra)
	}
	if _, err := db.GetVolumeByName(ctx, name); !errors.Is(err, index.ErrNotFound) {
		t.Errorf("temporary 卷记录仍存在，错误 = %v", err)
	}
	if _, err := db.GetBlock(ctx, block.ID); !errors.Is(err, index.ErrNotFound) {
		t.Errorf("temporary 卷的块记录仍存在，错误 = %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("temporary 卷文件仍存在，stat 错误 = %v", err)
	}

	// 幂等：第二次运行没有可清理的 temporary 卷。
	report2, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("第二次对账失败: %v", err)
	}
	if report2.TemporaryRemoved != 0 {
		t.Errorf("第二次 TemporaryRemoved = %d，期望 0", report2.TemporaryRemoved)
	}
}

func TestRunKeepsTemporaryVolumeWithReferencedBlock(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)
	ctx := context.Background()

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("0", 32))
	path := reconcileWriteFile(t, target, name, []byte("referenced-block-volume"))
	vol := reconcileInsertVolume(t, db, name, testTypeBlocks, stateTemporary, int64(len("referenced-block-volume")))
	block := reconcileInsertBlock(t, db, "referenced-temp-block", 8, vol.ID)

	bs := &index.BlockSet{Length: 8, FullHash: "full-referenced-temp"}
	if err := db.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("插入 blockset 失败: %v", err)
	}
	if err := db.InsertBlockSetEntry(ctx, bs.ID, 0, block.ID); err != nil {
		t.Fatalf("插入 blocksetentry 失败: %v", err)
	}

	report, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.TemporaryRemoved != 0 {
		t.Errorf("TemporaryRemoved = %d，块被 blocksetentry 引用时应为 0", report.TemporaryRemoved)
	}
	if !reconcileWarningContains(report.Warnings, "仍被版本引用") {
		t.Errorf("Warnings = %v，期望包含块被版本引用的说明", report.Warnings)
	}
	if state := reconcileVolumeState(t, db, name); state != stateTemporary {
		t.Errorf("卷状态 = %q，期望 %q", state, stateTemporary)
	}
	if _, err := db.GetBlock(ctx, block.ID); err != nil {
		t.Errorf("被引用的块不应删除: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("记录保留时卷文件也应保留: %v", err)
	}
}

func TestRunKeepsTemporaryVolumeWithReferencedBlockListBlock(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)
	ctx := context.Background()

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("2", 32))
	path := reconcileWriteFile(t, target, name, []byte("referenced-blocklist-volume"))
	vol := reconcileInsertVolume(t, db, name, testTypeBlocks, stateTemporary, int64(len("referenced-blocklist-volume")))
	block := reconcileInsertBlock(t, db, "referenced-blocklist-temp", 8, vol.ID)

	// 只被 blocklisthash 按 hash 引用（没有 blocksetentry），不能被当作无引用块删除。
	bs := &index.BlockSet{Length: 8, FullHash: "full-referenced-blocklist-temp"}
	if err := db.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("插入 blockset 失败: %v", err)
	}
	if err := db.InsertBlockListHash(ctx, bs.ID, 0, block.Hash); err != nil {
		t.Fatalf("插入 blocklisthash 失败: %v", err)
	}

	report, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.TemporaryRemoved != 0 {
		t.Errorf("TemporaryRemoved = %d，blocklisthash 引用块时应为 0", report.TemporaryRemoved)
	}
	if !reconcileWarningContains(report.Warnings, "仍被版本引用") {
		t.Errorf("Warnings = %v，期望包含块被版本引用的说明", report.Warnings)
	}
	if _, err := db.GetBlock(ctx, block.ID); err != nil {
		t.Errorf("被 blocklisthash 引用的块不应删除: %v", err)
	}
	if _, err := db.GetVolumeByName(ctx, name); err != nil {
		t.Errorf("temporary 卷记录应保留: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("temporary 卷文件应保留: %v", err)
	}
}

func TestRunRemovesTemporaryVolumeWithIndexLink(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)
	ctx := context.Background()

	tempName := reconcileBlockVolumeName(task.ID, strings.Repeat("d", 32))
	tempPath := reconcileWriteFile(t, target, tempName, []byte("referenced-temp"))
	tempVol := reconcileInsertVolume(t, db, tempName, testTypeBlocks, stateTemporary, int64(len("referenced-temp")))

	indexName := reconcileIndexVolumeName(task.ID, strings.Repeat("e", 32))
	indexPath := reconcileWriteFile(t, target, indexName, []byte("index-volume"))
	indexInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatalf("读取索引卷大小失败: %v", err)
	}
	indexVol := reconcileInsertVolume(t, db, indexName, testTypeIndex, stateUploaded, indexInfo.Size())

	if err := db.InsertIndexBlockLink(ctx, indexVol.ID, tempVol.ID); err != nil {
		t.Fatalf("写入 indexblocklink 失败: %v", err)
	}

	report, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.TemporaryRemoved != 1 {
		t.Errorf("TemporaryRemoved = %d，temporary 卷及其 link 应被清理", report.TemporaryRemoved)
	}
	if _, err := db.GetVolumeByName(ctx, tempName); !errors.Is(err, index.ErrNotFound) {
		t.Errorf("temporary 卷记录应删除，实际 err=%v", err)
	}
	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Errorf("temporary 卷文件应删除，实际 err=%v", err)
	}
	links, err := db.ListIndexBlockLinks(ctx, indexVol.ID)
	if err != nil {
		t.Fatalf("读取剩余关联失败: %v", err)
	}
	if len(links) != 0 {
		t.Errorf("关联应随 temporary 卷删除，实际 %+v", links)
	}
	if _, err := db.GetVolumeByName(ctx, indexName); err != nil {
		t.Errorf("已上传的索引卷不应删除: %v", err)
	}
}

func TestRunRemovesTemporaryIndexVolumeWithLink(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)
	ctx := context.Background()

	tempName := reconcileIndexVolumeName(task.ID, strings.Repeat("f", 32))
	tempPath := reconcileWriteFile(t, target, tempName, []byte("temp-index"))
	tempVol := reconcileInsertVolume(t, db, tempName, testTypeIndex, stateTemporary, int64(len("temp-index")))

	blockName := reconcileBlockVolumeName(task.ID, strings.Repeat("1", 32))
	blockPath := reconcileWriteFile(t, target, blockName, []byte("block-volume"))
	blockInfo, err := os.Stat(blockPath)
	if err != nil {
		t.Fatalf("读取块卷大小失败: %v", err)
	}
	blockVol := reconcileInsertVolume(t, db, blockName, testTypeBlocks, stateUploaded, blockInfo.Size())

	if err := db.InsertIndexBlockLink(ctx, tempVol.ID, blockVol.ID); err != nil {
		t.Fatalf("写入 indexblocklink 失败: %v", err)
	}

	report, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.TemporaryRemoved != 1 {
		t.Errorf("TemporaryRemoved = %d，temporary 索引卷及其 link 应被清理", report.TemporaryRemoved)
	}
	if _, err := db.GetVolumeByName(ctx, tempName); !errors.Is(err, index.ErrNotFound) {
		t.Errorf("temporary 索引卷记录应删除，实际 err=%v", err)
	}
	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Errorf("temporary 索引卷文件应删除，实际 err=%v", err)
	}
	links, err := db.ListIndexBlockLinks(ctx, tempVol.ID)
	if err != nil {
		t.Fatalf("读取剩余关联失败: %v", err)
	}
	if len(links) != 0 {
		t.Errorf("关联应随 temporary 卷删除，实际 %+v", links)
	}
	if _, err := db.GetVolumeByName(ctx, blockName); err != nil {
		t.Errorf("已上传的块卷不应删除: %v", err)
	}
}

func TestRunCleansOnlyOwnTemporaryFiles(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	tmpDir := volume.TempDir(target)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("创建 tmp 目录失败: %v", err)
	}
	ownPath := reconcileWriteFile(t, tmpDir, "task01_dblock.tmp-123", []byte("own"))
	otherPath := reconcileWriteFile(t, tmpDir, "other_dblock.tmp-123", []byte("other"))
	noTmpPath := reconcileWriteFile(t, tmpDir, "task01_keep.txt", []byte("keep"))
	prefixTrapPath := reconcileWriteFile(t, tmpDir, "task010_dblock.tmp-1", []byte("trap"))
	subDir := filepath.Join(tmpDir, "task01_sub.tmp-1")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatalf("创建子目录失败: %v", err)
	}

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Warnings = %v，期望为空", report.Warnings)
	}
	if _, err := os.Stat(ownPath); !os.IsNotExist(err) {
		t.Errorf("本任务残留临时文件应被删除，stat 错误 = %v", err)
	}
	for _, path := range []string{otherPath, noTmpPath, prefixTrapPath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("不应删除文件 %s: %v", path, err)
		}
	}
	if info, err := os.Stat(subDir); err != nil || !info.IsDir() {
		t.Errorf("不应删除目录 %s: %v", subDir, err)
	}
}

// TestRunRemovesEmptyTmpDirAfterPendingCleanup 验证 pending 清单处理完后空的
// tmp 目录被删除。
func TestRunRemovesEmptyTmpDirAfterPendingCleanup(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("a", 32))
	reconcileWriteFile(t, target, name, []byte("pending-block"))
	reconcileWriteJournal(t, target, task.ID, []string{name})

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.PendingRemoved != 1 {
		t.Errorf("PendingRemoved = %d，期望 1", report.PendingRemoved)
	}
	if _, err := os.Stat(volume.TempDir(target)); !os.IsNotExist(err) {
		t.Fatalf("清空 pending 后空的 tmp 应删除，stat 错误 = %v", err)
	}
}

// TestRunKeepsNonEmptyTmpDir 验证 tmp 里还有其他文件时保留目录。
func TestRunKeepsNonEmptyTmpDir(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	tmpDir := volume.TempDir(target)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("创建 tmp 目录失败: %v", err)
	}
	otherPath := reconcileWriteFile(t, tmpDir, "other_dblock.tmp-123", []byte("other"))

	if _, err := Run(context.Background(), Options{Task: task, DB: db}); err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if info, err := os.Stat(tmpDir); err != nil || !info.IsDir() {
		t.Fatalf("非空 tmp 应保留，stat 错误 = %v", err)
	}
	if _, err := os.Stat(otherPath); err != nil {
		t.Errorf("其他任务的临时文件不应删除: %v", err)
	}
}

// TestRunMigratesLegacyTmpAndCleansPending 验证旧版 .tmp 中的 pending 清单会
// 迁移到 tmp 后继续生效，处理后两个目录都不再保留。
func TestRunMigratesLegacyTmpAndCleansPending(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("b", 32))
	blockPath := reconcileWriteFile(t, target, name, []byte("pending-block"))

	legacy := filepath.Join(target, volume.LegacyDirTemp)
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatalf("创建旧 .tmp 失败: %v", err)
	}
	data, err := json.Marshal(pendingJournalFile{TaskID: task.ID, Volumes: []string{name}})
	if err != nil {
		t.Fatalf("编码 pending 清单失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacy, task.ID+".pending.json"), data, 0o644); err != nil {
		t.Fatalf("写入旧 pending 清单失败: %v", err)
	}

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.PendingRemoved != 1 {
		t.Errorf("PendingRemoved = %d，期望 1", report.PendingRemoved)
	}
	if len(report.Extra) != 0 {
		t.Errorf("Extra = %v，期望 pending 卷被清理后为空", report.Extra)
	}
	if _, err := os.Stat(blockPath); !os.IsNotExist(err) {
		t.Errorf("pending 卷文件应删除，stat 错误 = %v", err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("旧 .tmp 应消失，stat 错误 = %v", err)
	}
	if _, err := os.Stat(volume.TempDir(target)); !os.IsNotExist(err) {
		t.Errorf("空的 tmp 应删除，stat 错误 = %v", err)
	}
}

// TestRunRemovesEmptyLegacyTmpDir 验证新旧目录同时存在时，空旧目录被删除。
func TestRunRemovesEmptyLegacyTmpDir(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	legacy := filepath.Join(target, volume.LegacyDirTemp)
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatalf("创建旧 .tmp 失败: %v", err)
	}
	if err := os.MkdirAll(volume.TempDir(target), 0o755); err != nil {
		t.Fatalf("创建 tmp 失败: %v", err)
	}

	if _, err := Run(context.Background(), Options{Task: task, DB: db}); err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("空旧 .tmp 应删除，stat 错误 = %v", err)
	}
	if _, err := os.Stat(volume.TempDir(target)); !os.IsNotExist(err) {
		t.Errorf("空的 tmp 应删除，stat 错误 = %v", err)
	}
}

func TestRunCleansOnlyUnreferencedBlocks(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)
	ctx := context.Background()

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("2", 32))
	path := reconcileWriteFile(t, target, name, []byte("block-volume"))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("读取块卷大小失败: %v", err)
	}
	vol := reconcileInsertVolume(t, db, name, testTypeBlocks, stateUploaded, info.Size())

	orphan := reconcileInsertBlock(t, db, "orphan-hash", 5, vol.ID)
	referenced := reconcileInsertBlock(t, db, "referenced-hash", 5, vol.ID)
	listBlock := reconcileInsertBlock(t, db, "blocklist-hash", 5, vol.ID)

	referencedSet := &index.BlockSet{Length: 5, FullHash: "full-referenced"}
	if err := db.InsertBlockSet(ctx, referencedSet); err != nil {
		t.Fatalf("插入 blockset 失败: %v", err)
	}
	if err := db.InsertBlockSetEntry(ctx, referencedSet.ID, 0, referenced.ID); err != nil {
		t.Fatalf("插入 blocksetentry 失败: %v", err)
	}

	listSet := &index.BlockSet{Length: 5, FullHash: "full-blocklist"}
	if err := db.InsertBlockSet(ctx, listSet); err != nil {
		t.Fatalf("插入 blocklist 的 blockset 失败: %v", err)
	}
	if err := db.InsertBlockListHash(ctx, listSet.ID, 0, listBlock.Hash); err != nil {
		t.Fatalf("插入 blocklisthash 失败: %v", err)
	}

	report, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.OrphanBlocks != 1 {
		t.Errorf("OrphanBlocks = %d，期望 1", report.OrphanBlocks)
	}
	if _, err := db.GetBlock(ctx, orphan.ID); !errors.Is(err, index.ErrNotFound) {
		t.Errorf("孤立块仍存在，错误 = %v", err)
	}
	for _, b := range []*index.Block{referenced, listBlock} {
		if _, err := db.GetBlock(ctx, b.ID); err != nil {
			t.Errorf("被引用的块 %q 不应删除: %v", b.Hash, err)
		}
	}

	// deletedblock 已有记录：再次插入同一 (hash,size,volume_id) 应幂等。
	if err := db.InsertDeletedBlockIgnore(ctx, &index.DeletedBlock{
		Hash: orphan.Hash, Size: orphan.Size, VolumeID: orphan.VolumeID,
	}); err != nil {
		t.Fatalf("重复写入 deletedblock 应被忽略，实际错误: %v", err)
	}

	// 幂等：第二次运行不再有孤立块。
	report2, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("第二次对账失败: %v", err)
	}
	if report2.OrphanBlocks != 0 {
		t.Errorf("第二次 OrphanBlocks = %d，期望 0", report2.OrphanBlocks)
	}
}

func TestRunIsIdempotentAcrossAllSteps(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)
	ctx := context.Background()

	normalName := reconcileBlockVolumeName(task.ID, strings.Repeat("3", 32))
	normalPath := reconcileWriteFile(t, target, normalName, []byte("normal"))
	normalInfo, err := os.Stat(normalPath)
	if err != nil {
		t.Fatalf("读取正常卷大小失败: %v", err)
	}
	normalVol := reconcileInsertVolume(t, db, normalName, testTypeBlocks, stateUploaded, normalInfo.Size())
	reconcileInsertBlock(t, db, "orphan-on-normal", 3, normalVol.ID)

	missingName := reconcileIndexVolumeName(task.ID, strings.Repeat("4", 32))
	reconcileInsertVolume(t, db, missingName, testTypeIndex, stateUploaded, 0)

	extraName := reconcileListVolumeName(task.ID)
	extraPath := reconcileWriteFile(t, target, extraName, []byte("extra"))

	tempName := reconcileBlockVolumeName(task.ID, strings.Repeat("5", 32))
	reconcileWriteFile(t, target, tempName, []byte("temp"))
	tempVol := reconcileInsertVolume(t, db, tempName, testTypeBlocks, stateTemporary, int64(len("temp")))
	reconcileInsertBlock(t, db, "temp-block", 4, tempVol.ID)

	report, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("第一次对账失败: %v", err)
	}
	if report.TemporaryRemoved != 1 {
		t.Errorf("第一次 TemporaryRemoved = %d，期望 1", report.TemporaryRemoved)
	}
	if report.OrphanBlocks != 1 {
		t.Errorf("第一次 OrphanBlocks = %d，期望 1", report.OrphanBlocks)
	}
	if !reconcileContains(report.Missing, missingName) {
		t.Errorf("第一次 Missing = %v，期望包含 %q", report.Missing, missingName)
	}
	if !reconcileContains(report.Extra, extraName) {
		t.Errorf("第一次 Extra = %v，期望包含 %q", report.Extra, extraName)
	}

	report2, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("第二次对账失败: %v", err)
	}
	if report2.TemporaryRemoved != 0 {
		t.Errorf("第二次 TemporaryRemoved = %d，期望 0", report2.TemporaryRemoved)
	}
	if report2.OrphanBlocks != 0 {
		t.Errorf("第二次 OrphanBlocks = %d，期望 0", report2.OrphanBlocks)
	}
	if !reconcileContains(report2.Missing, missingName) {
		t.Errorf("第二次 Missing = %v，期望仍包含 %q", report2.Missing, missingName)
	}
	if !reconcileContains(report2.Extra, extraName) {
		t.Errorf("第二次 Extra = %v，期望仍包含 %q", report2.Extra, extraName)
	}
	if reconcileContains(report2.Missing, normalName) {
		t.Errorf("正常卷 %q 不应进入 Missing", normalName)
	}
	if _, err := os.Stat(extraPath); err != nil {
		t.Errorf("多余卷文件应保留: %v", err)
	}
	if state := reconcileVolumeState(t, db, missingName); state != stateMissing {
		t.Errorf("缺失卷状态 = %q，期望 %q", state, stateMissing)
	}
}

func TestRunWarnsOnVolumeSizeMismatch(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("6", 32))
	reconcileWriteFile(t, target, name, []byte("abc"))
	reconcileInsertVolume(t, db, name, testTypeBlocks, stateUploaded, 9999)

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(report.Missing) != 0 || len(report.Extra) != 0 {
		t.Errorf("Missing = %v, Extra = %v，期望均为空", report.Missing, report.Extra)
	}
	if !reconcileWarningContains(report.Warnings, "大小不一致") {
		t.Errorf("Warnings = %v，期望包含大小不一致说明", report.Warnings)
	}
	if state := reconcileVolumeState(t, db, name); state != stateUploaded {
		t.Errorf("大小不一致不应改变状态，实际 = %q", state)
	}
}

func TestRunRestoresMissingVolumeStateWhenFileReappears(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)
	ctx := context.Background()

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("8", 32))
	path := reconcileWriteFile(t, target, name, []byte("restored"))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("读取卷大小失败: %v", err)
	}
	reconcileInsertVolume(t, db, name, testTypeBlocks, stateMissing, info.Size())

	report, err := Run(ctx, Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(report.Missing) != 0 {
		t.Errorf("Missing = %v，文件已存在时不应报告缺失", report.Missing)
	}
	if state := reconcileVolumeState(t, db, name); state != stateUploaded {
		t.Errorf("卷状态 = %q，期望恢复为 %q", state, stateUploaded)
	}
}

func TestRunLeavesMissingVolumeWhenSizeMismatch(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	name := reconcileBlockVolumeName(task.ID, strings.Repeat("9", 32))
	reconcileWriteFile(t, target, name, []byte("abc"))
	reconcileInsertVolume(t, db, name, testTypeBlocks, stateMissing, 9999)

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if !reconcileWarningContains(report.Warnings, "大小不一致") {
		t.Errorf("Warnings = %v，期望包含大小不一致说明", report.Warnings)
	}
	if state := reconcileVolumeState(t, db, name); state != stateMissing {
		t.Errorf("大小不一致时状态 = %q，期望保持 %q", state, stateMissing)
	}
}

func TestRunSkipsMissingTargetWithoutMarkingVolumes(t *testing.T) {
	db := reconcileNewDB(t)
	task := reconcileTask("task01", filepath.Join(t.TempDir(), "not-exist"))
	name := reconcileBlockVolumeName(task.ID, strings.Repeat("7", 32))
	reconcileInsertVolume(t, db, name, testTypeBlocks, stateUploaded, 0)

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("目标目录不存在时不应报错: %v", err)
	}
	if len(report.Missing) != 0 {
		t.Errorf("Missing = %v，目标目录不可用时不应标记缺失", report.Missing)
	}
	if !reconcileWarningContains(report.Warnings, "不存在") {
		t.Errorf("Warnings = %v，期望包含目标目录不存在说明", report.Warnings)
	}
	if state := reconcileVolumeState(t, db, name); state != stateUploaded {
		t.Errorf("卷状态 = %q，期望保持 %q", state, stateUploaded)
	}
}

func TestRunHonorsCanceledContext(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	report, err := Run(ctx, Options{Task: task, DB: db})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("错误 = %v，期望 context.Canceled", err)
	}
	if report.TemporaryRemoved != 0 || report.OrphanBlocks != 0 ||
		len(report.Missing) != 0 || len(report.Extra) != 0 || len(report.Warnings) != 0 {
		t.Errorf("取消时 Report 应为空，实际 = %+v", report)
	}
}

func TestRunRejectsInvalidOptions(t *testing.T) {
	if _, err := Run(context.Background(), Options{}); err == nil {
		t.Fatal("空 Options 应返回错误")
	}
	db := reconcileNewDB(t)
	if _, err := Run(context.Background(), Options{DB: db}); err == nil {
		t.Fatal("空任务 ID 应返回错误")
	}
	if _, err := Run(context.Background(), Options{Task: reconcileTask("task01", t.TempDir())}); err == nil {
		t.Fatal("nil 索引库应返回错误")
	}
}

func TestRunIgnoresLegacyRootVolumes(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	// 旧布局把 dblock/dindex 直接放在根目录；新布局不再识别。
	for _, name := range []string{
		reconcileBlockVolumeName(task.ID, strings.Repeat("a", 32)),
		reconcileIndexVolumeName(task.ID, strings.Repeat("b", 32)),
	} {
		if err := os.WriteFile(filepath.Join(target, name), []byte("legacy"), 0o644); err != nil {
			t.Fatalf("写入旧布局卷失败: %v", err)
		}
	}

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(report.Extra) != 0 {
		t.Errorf("Extra = %v，根目录下的旧布局卷不应被识别", report.Extra)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Warnings = %v，期望为空", report.Warnings)
	}
}

func TestRunCleansPendingJournalVolumes(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	// 已记账的卷：即使出现在清单里也必须保留文件。
	recordedName := reconcileBlockVolumeName(task.ID, strings.Repeat("a", 32))
	recordedPath := reconcileWriteFile(t, target, recordedName, []byte("recorded"))
	recordedInfo, err := os.Stat(recordedPath)
	if err != nil {
		t.Fatalf("读取已记账卷大小失败: %v", err)
	}
	reconcileInsertVolume(t, db, recordedName, testTypeBlocks, stateUploaded, recordedInfo.Size())

	// 未记账的卷：文件存在，应被删除。
	pendingBlockName := reconcileBlockVolumeName(task.ID, strings.Repeat("b", 32))
	pendingBlockPath := reconcileWriteFile(t, target, pendingBlockName, []byte("pending-block"))
	pendingIndexName := reconcileIndexVolumeName(task.ID, strings.Repeat("c", 32))
	pendingIndexPath := reconcileWriteFile(t, target, pendingIndexName, []byte("pending-index"))
	if want := filepath.Join(target, volume.DirBlocks, pendingBlockName); pendingBlockPath != want {
		t.Fatalf("pending dblock 应位于 %s，实际 %s", want, pendingBlockPath)
	}
	if want := filepath.Join(target, volume.DirIndexes, pendingIndexName); pendingIndexPath != want {
		t.Fatalf("pending dindex 应位于 %s，实际 %s", want, pendingIndexPath)
	}
	// 清单列出但文件已不存在：跳过且不计数。
	pendingMissingName := reconcileListVolumeName(task.ID)

	invalidNames := []string{
		"task01_not-a-volume.dblock.zip",
		"task010_b" + strings.Repeat("d", 32) + ".dblock.zip",
		"notes.txt",
	}
	for _, name := range invalidNames {
		reconcileWriteFile(t, target, name, []byte("keep"))
	}

	journalPath := reconcileWriteJournal(t, target, task.ID, []string{
		recordedName,
		pendingBlockName,
		pendingIndexName,
		pendingMissingName,
		"task01_b" + strings.Repeat("d", 32) + ".dblock.zip/evil",
		invalidNames[0],
		invalidNames[1],
	})

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.PendingRemoved != 2 {
		t.Errorf("PendingRemoved = %d，期望 2", report.PendingRemoved)
	}
	for _, path := range []string{pendingBlockPath, pendingIndexPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("pending 卷文件应删除 %s，stat 错误 = %v", path, err)
		}
	}
	if _, err := os.Stat(recordedPath); err != nil {
		t.Errorf("已记账卷文件不应删除: %v", err)
	}
	for _, name := range invalidNames {
		if _, err := os.Stat(volume.Path(target, name)); err != nil {
			t.Errorf("非法卷名文件不应删除 %s: %v", name, err)
		}
	}
	if _, err := os.Stat(journalPath); !os.IsNotExist(err) {
		t.Errorf("处理完成后 pending 清单应删除，stat 错误 = %v", err)
	}
	if len(report.Extra) != 0 {
		t.Errorf("Extra = %v，已清理的 pending 卷不应计入汇总", report.Extra)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Warnings = %v，期望为空", report.Warnings)
	}
}

func TestRunSummarizesExtraVolumesInOneWarning(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	names := []string{
		reconcileBlockVolumeName(task.ID, strings.Repeat("e", 32)),
		reconcileIndexVolumeName(task.ID, strings.Repeat("f", 32)),
		reconcileListVolumeName(task.ID),
	}
	reconcileWriteFile(t, target, names[0], []byte(strings.Repeat("x", 100)))
	reconcileWriteFile(t, target, names[1], []byte(strings.Repeat("y", 2048)))
	reconcileWriteFile(t, target, names[2], []byte(strings.Repeat("z", 500)))

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(report.Extra) != 3 {
		t.Fatalf("Extra = %v，期望 3 个未记录卷", report.Extra)
	}
	if len(report.Warnings) != 1 {
		t.Fatalf("Warnings = %v，期望只产生一条汇总 warning", report.Warnings)
	}
	for _, want := range []string{
		"3 个索引库未记录的卷",
		"dlist 1 / dblock 1 / dindex 1",
		"共 2.6 KB",
	} {
		if !strings.Contains(report.Warnings[0], want) {
			t.Errorf("汇总 warning 缺少 %q: %s", want, report.Warnings[0])
		}
	}
}

func TestRunIgnoresPendingJournalWithOtherTaskID(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	pendingName := reconcileBlockVolumeName("other", strings.Repeat("1", 32))
	pendingPath := reconcileWriteFile(t, target, pendingName, []byte("other-task"))
	journalPath := reconcileWriteJournal(t, target, task.ID, []string{pendingName})
	// 覆写为其他任务的 task_id，模拟文件被错误复制。
	data, err := json.Marshal(pendingJournalFile{TaskID: "other", Volumes: []string{pendingName}})
	if err != nil {
		t.Fatalf("编码 pending 清单失败: %v", err)
	}
	if err := os.WriteFile(journalPath, data, 0o644); err != nil {
		t.Fatalf("写入 pending 清单失败: %v", err)
	}

	report, err := Run(context.Background(), Options{Task: task, DB: db})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if report.PendingRemoved != 0 {
		t.Errorf("PendingRemoved = %d，任务 ID 不匹配时不应删除", report.PendingRemoved)
	}
	if _, err := os.Stat(pendingPath); err != nil {
		t.Errorf("任务 ID 不匹配时文件应保留: %v", err)
	}
	if _, err := os.Stat(journalPath); err != nil {
		t.Errorf("任务 ID 不匹配时清单应保留: %v", err)
	}
	if !reconcileWarningContains(report.Warnings, "不一致") {
		t.Errorf("Warnings = %v，期望包含任务 ID 不一致说明", report.Warnings)
	}
}

func TestRunKeepsPendingJournalWhenCanceled(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)
	name := reconcileBlockVolumeName(task.ID, strings.Repeat("2", 32))
	reconcileWriteFile(t, target, name, []byte("pending"))
	journalPath := reconcileWriteJournal(t, target, task.ID, []string{name})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, Options{Task: task, DB: db}); !errors.Is(err, context.Canceled) {
		t.Fatalf("错误 = %v，期望 context.Canceled", err)
	}
	if _, err := os.Stat(journalPath); err != nil {
		t.Errorf("取消时 pending 清单应保留: %v", err)
	}
}

func TestHumanSize(t *testing.T) {
	cases := []struct {
		size int64
		want string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1200000, "1.1 MB"},
		{1 << 20, "1.0 MB"},
		{1 << 30, "1.0 GB"},
		{3 << 30, "3.0 GB"},
	}
	for _, tc := range cases {
		if got := humanSize(tc.size); got != tc.want {
			t.Errorf("humanSize(%d) = %q，期望 %q", tc.size, got, tc.want)
		}
	}
}

func TestRunLogsMissingAsErrorAndExtraAsWarn(t *testing.T) {
	target := t.TempDir()
	db := reconcileNewDB(t)
	task := reconcileTask("task01", target)

	missingName := reconcileBlockVolumeName(task.ID, strings.Repeat("8", 32))
	reconcileInsertVolume(t, db, missingName, testTypeBlocks, stateUploaded, 0)
	extraName := reconcileIndexVolumeName(task.ID, strings.Repeat("9", 32))
	reconcileWriteFile(t, target, extraName, []byte("extra"))

	logDir := t.TempDir()
	logger, err := logfile.Open(logfile.Options{Dir: logDir, Level: "info"})
	if err != nil {
		t.Fatalf("打开测试日志失败: %v", err)
	}
	defer func() { _ = logger.Close() }()

	report, err := Run(context.Background(), Options{Task: task, DB: db, Log: logger})
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(report.Missing) != 1 || len(report.Extra) != 1 {
		t.Fatalf("Report = %+v，期望 1 个 Missing 与 1 个 Extra", report)
	}

	if err := logger.Close(); err != nil {
		t.Fatalf("关闭测试日志失败: %v", err)
	}

	entries, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatalf("读取日志目录失败: %v", err)
	}
	var logPath string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".log") {
			logPath = filepath.Join(logDir, entry.Name())
			break
		}
	}
	if logPath == "" {
		t.Fatal("未找到日志文件")
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("读取日志文件失败: %v", err)
	}
	text := string(data)
	for _, want := range []string{"[task01]", "ERROR", "WARN", missingName, "未记录的卷"} {
		if !strings.Contains(text, want) {
			t.Errorf("日志缺少 %q:\n%s", want, text)
		}
	}
}
