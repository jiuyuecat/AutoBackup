package incr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/restore"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
)

// pipelineRemoveVolumeFiles 删除目标目录布局中的全部正式卷，保留目录结构。
func pipelineRemoveVolumeFiles(t *testing.T, target string) {
	t.Helper()
	files, err := volume.ScanLayout(target)
	if err != nil {
		t.Fatalf("扫描目标目录布局失败: %v", err)
	}
	for _, file := range files {
		if err := os.Remove(volume.Path(target, file.Name)); err != nil {
			t.Fatalf("删除卷 %s 失败: %v", file.Rel, err)
		}
	}
}

// pipelineRestoreAndCheck 用恢复引擎恢复最新版本，并按 SHA256 对比源文件。
func pipelineRestoreAndCheck(t *testing.T, h *pipelineHarness, task config.Task, expect map[string][]byte) {
	t.Helper()
	restoreDir := filepath.Join(h.root, "restore-"+task.ID)
	engine := restore.New(restore.Options{
		IndexDir:  h.indexDir,
		TaskID:    task.ID,
		TargetDir: restoreDir,
	})
	report, err := engine.Restore(context.Background(), restore.Request{}, task)
	if err != nil {
		t.Fatalf("恢复最新版本失败: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("恢复报告包含错误: %v", report.Errors)
	}
	for rel, want := range expect {
		got, err := os.ReadFile(filepath.Join(restoreDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("读取恢复文件 %s 失败: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("恢复文件 %s 与源内容不一致（got %d 字节, want %d 字节）",
				rel, len(got), len(want))
		}
		if sha256.Sum256(got) != sha256.Sum256(want) {
			t.Fatalf("恢复文件 %s 哈希与源不一致", rel)
		}
	}
}

// pipelineAssertFileSetVolumesExist 断言新版本引用的每个 dblock 卷文件都存在。
func pipelineAssertFileSetVolumesExist(t *testing.T, h *pipelineHarness, db *index.DB, fileSetID int64) []string {
	t.Helper()
	names, err := db.ListBlockVolumeNamesByFileSet(context.Background(), fileSetID)
	if err != nil {
		t.Fatalf("读取版本 %d 依赖的数据卷失败: %v", fileSetID, err)
	}
	for _, name := range names {
		if _, err := os.Stat(volume.Path(h.target, name)); err != nil {
			t.Fatalf("版本 %d 引用的卷 %s 不在磁盘上: %v", fileSetID, name, err)
		}
	}
	return names
}

// TestPipelineRebaselineAfterTargetCleared 覆盖目标目录内容被清空、源目录
// 没有变化时自动重新基线的行为。
func TestPipelineRebaselineAfterTargetCleared(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("rebaseline-clear")
	task.Blocksize = 64 << 10
	task.DblockSize = 128 << 10

	files := map[string][]byte{
		"a.bin":     pipelinePattern(300<<10, 11),
		"sub/b.txt": []byte("rebaseline content"),
		"sub/c.bin": pipelinePattern(70<<10, 12),
		"empty.txt": nil,
	}
	for rel, data := range files {
		h.write(rel, data)
	}

	first := h.mustRun(task)
	if !first.NewVersion {
		t.Fatal("首次运行应创建新版本")
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dblock.zip")); got == 0 {
		t.Fatal("首次运行应写出 dblock")
	}

	// 清空目标目录内容（保留目录本身）。
	pipelineRemoveVolumeFiles(t, h.target)
	if got := len(pipelineVolumeFiles(t, h.target, ".dblock.zip")) +
		len(pipelineVolumeFiles(t, h.target, ".dindex.zip")) +
		len(pipelineVolumeFiles(t, h.target, ".dlist.zip")); got != 0 {
		t.Fatalf("清空后仍有卷文件: %d", got)
	}

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("卷丢失后源无变化也应重新生成版本")
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dblock.zip")); got == 0 {
		t.Fatal("重新基线应重新写出 dblock")
	}
	if !pipelineContainsSubstring(result.Warnings, "重新上传") {
		t.Fatalf("应记录重新基线 warning，实际: %v", result.Warnings)
	}

	db := h.openIndex(task.ID)
	ctx := context.Background()
	latest, err := db.LatestFileSet(ctx)
	if err != nil {
		t.Fatalf("LatestFileSet: %v", err)
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dlist.zip")); got != 1 {
		t.Fatalf("清空后重建的 dlist 数量 = %d, want 1", got)
	}
	names := pipelineAssertFileSetVolumesExist(t, h, db, latest.ID)
	if len(names) == 0 {
		t.Fatal("重新基线后的新版本应引用数据卷")
	}

	pipelineRestoreAndCheck(t, h, task, files)
}

// TestPipelineRebaselineAfterSingleDblockDeleted 覆盖只丢失一个 dblock 的
// 情况：只迁移缺失卷中的块，新版本恢复仍然逐字节一致。
func TestPipelineRebaselineAfterSingleDblockDeleted(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("rebaseline-single")
	task.Blocksize = 64 << 10
	task.DblockSize = 256 << 10

	files := make(map[string][]byte)
	for i := 0; i < 8; i++ {
		rel := "f" + string(rune('a'+i)) + ".bin"
		data := pipelineRandomBytes(t, 128<<10)
		files[rel] = data
		h.write(rel, data)
	}

	h.mustRun(task)
	dblocks := pipelineVolumeFiles(t, h.target, ".dblock.zip")
	if len(dblocks) < 2 {
		t.Fatalf("测试需要多个 dblock，实际 %d 个: %v", len(dblocks), dblocks)
	}

	db := h.openIndex(task.ID)
	ctx := context.Background()
	before, err := db.LatestFileSet(ctx)
	if err != nil {
		t.Fatalf("LatestFileSet: %v", err)
	}
	beforeNames, err := db.ListBlockVolumeNamesByFileSet(ctx, before.ID)
	if err != nil {
		t.Fatalf("ListBlockVolumeNamesByFileSet: %v", err)
	}
	if len(beforeNames) < 2 {
		t.Fatalf("上一版本引用的卷数 = %d，需要至少 2 个", len(beforeNames))
	}
	missingName := beforeNames[0]
	if err := os.Remove(volume.Path(h.target, missingName)); err != nil {
		t.Fatalf("删除 dblock %s 失败: %v", missingName, err)
	}
	beforeVolumes, err := db.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatalf("ListVolumes: %v", err)
	}

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("单个 dblock 丢失后应生成新版本")
	}
	afterVolumes, err := db.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatalf("ListVolumes after run: %v", err)
	}
	if len(afterVolumes) <= len(beforeVolumes) {
		t.Fatalf("缺失卷中的块应重新写入新卷: %d -> %d", len(beforeVolumes), len(afterVolumes))
	}
	if !pipelineContainsSubstring(result.Warnings, "重新上传") {
		t.Fatalf("应记录重新基线 warning，实际: %v", result.Warnings)
	}

	latest, err := db.LatestFileSet(ctx)
	if err != nil {
		t.Fatalf("LatestFileSet: %v", err)
	}
	afterNames := pipelineAssertFileSetVolumesExist(t, h, db, latest.ID)
	for _, name := range afterNames {
		if name == missingName {
			t.Fatalf("新版本不应再引用缺失卷 %s", missingName)
		}
	}

	pipelineRestoreAndCheck(t, h, task, files)
}

// TestPipelineMissingTargetWithHistoryFails 覆盖目标目录整体丢失但有历史
// 版本的情况：必须报错，且不留下预检新建的空布局。
func TestPipelineMissingTargetWithHistoryFails(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("target-missing")
	h.write("a.txt", []byte("alpha"))
	h.mustRun(task)

	db := h.openIndex(task.ID)
	ctx := context.Background()
	before, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}

	if err := os.RemoveAll(h.target); err != nil {
		t.Fatalf("删除目标目录失败: %v", err)
	}

	_, err = h.run(task)
	if err == nil {
		t.Fatal("目标目录丢失且索引库有历史版本时应返回错误")
	}
	if !strings.Contains(err.Error(), "目标目录不存在但索引库有历史版本") ||
		!strings.Contains(err.Error(), "请恢复目录后重试") {
		t.Fatalf("错误信息不符合预期: %v", err)
	}

	if _, statErr := os.Stat(h.target); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("目标目录应被清理，stat 错误 = %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(h.target, volume.DirBlocks)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("不应留下 dblock 目录，stat 错误 = %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(h.target, volume.DirIndexes)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("不应留下 dindex 目录，stat 错误 = %v", statErr)
	}

	after, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("版本数变化: %d -> %d", len(before), len(after))
	}
}
