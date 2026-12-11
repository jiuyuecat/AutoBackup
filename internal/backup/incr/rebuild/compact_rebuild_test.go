package rebuild_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/compact"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/rebuild"
	"autobackup/internal/backup/incr/restore"
	"autobackup/internal/backup/incr/retention"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
)

// 本文件是“小卷合并”的重建侧验收：真实备份产生 60+ 小卷、保留 5 个版本，
// compact 合并后从卷重建索引到临时 DB，再用重建索引恢复并逐字节比对。
//
// 断言失败时优先怀疑 compact 实现；只有 rebuild/restore 自身的问题才改本包测试。

const (
	compactRebuildTaskID     = "compactrebuild"
	compactRebuildBlocksize  = 4096
	compactRebuildDblockSize = 64 << 10
	compactRebuildRuns       = 60
	compactRebuildKeep       = 5
	compactRebuildDeleteAt   = 57
)

type compactRebuildEntry struct {
	typ  string
	data []byte
}

type compactRebuildSnapshot map[string]compactRebuildEntry

func compactRebuildCapture(t *testing.T, root string) compactRebuildSnapshot {
	t.Helper()
	snap := make(compactRebuildSnapshot)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			snap[rel] = compactRebuildEntry{typ: "symlink", data: []byte(target)}
		case d.IsDir():
			snap[rel] = compactRebuildEntry{typ: "dir"}
		case d.Type().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			snap[rel] = compactRebuildEntry{typ: "file", data: data}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描快照目录 %s 失败: %v", root, err)
	}
	return snap
}

func compactRebuildCompare(t *testing.T, root string, want compactRebuildSnapshot) {
	t.Helper()
	got := compactRebuildCapture(t, root)
	if len(got) != len(want) {
		t.Fatalf("恢复目录条目数 = %d，期望 %d", len(got), len(want))
	}
	for rel, wantEntry := range want {
		gotEntry, ok := got[rel]
		if !ok {
			t.Fatalf("恢复目录缺少条目 %s", rel)
		}
		if gotEntry.typ != wantEntry.typ || !bytes.Equal(gotEntry.data, wantEntry.data) {
			t.Fatalf("条目 %s 与版本快照不一致（类型 %q/%q，大小 %d/%d）",
				rel, gotEntry.typ, wantEntry.typ, len(gotEntry.data), len(wantEntry.data))
		}
	}
}

func compactRebuildRandom(n int, seed uint64) []byte {
	out := make([]byte, n)
	for off, i := 0, uint64(0); off < n; off, i = off+sha256.Size, i+1 {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], seed+i)
		digest := sha256.Sum256(append(buf[:], []byte("autobackup-compact-rebuild")...))
		copy(out[off:], digest[:])
	}
	return out
}

type compactRebuildHarness struct {
	t        *testing.T
	root     string
	source   string
	target   string
	indexDir string
	lockDir  string
	pipeline *incr.Pipeline
	task     config.Task
	now      time.Time
	snaps    map[string]compactRebuildSnapshot
}

func newCompactRebuildHarness(t *testing.T) *compactRebuildHarness {
	t.Helper()
	root := t.TempDir()
	h := &compactRebuildHarness{
		t:        t,
		root:     root,
		source:   filepath.Join(root, "source"),
		target:   filepath.Join(root, "target"),
		indexDir: filepath.Join(root, "data", "index"),
		lockDir:  filepath.Join(root, "data", "locks"),
		now:      time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC),
		snaps:    make(map[string]compactRebuildSnapshot),
	}
	for _, dir := range []string{h.source, h.target} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建测试目录失败: %v", err)
		}
	}
	h.pipeline = incr.New(incr.Options{
		IndexDir: h.indexDir,
		LockDir:  h.lockDir,
		Now:      func() time.Time { return h.now },
	})
	h.task = config.Task{
		ID:               compactRebuildTaskID,
		Name:             compactRebuildTaskID,
		Type:             config.TaskTypeIncremental,
		Enabled:          true,
		SourcePath:       h.source,
		TargetPath:       h.target,
		Schedule:         "02:00",
		CompressionLevel: 6,
		Blocksize:        compactRebuildBlocksize,
		DblockSize:       compactRebuildDblockSize,
		KeepVersions:     compactRebuildKeep,
	}
	return h
}

func (h *compactRebuildHarness) write(rel string, data []byte) {
	h.t.Helper()
	abs := filepath.Join(h.source, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		h.t.Fatalf("创建父目录失败 %s: %v", rel, err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		h.t.Fatalf("写入文件失败 %s: %v", rel, err)
	}
}

func (h *compactRebuildHarness) remove(rel string) {
	h.t.Helper()
	if err := os.Remove(filepath.Join(h.source, filepath.FromSlash(rel))); err != nil {
		h.t.Fatalf("删除文件失败 %s: %v", rel, err)
	}
}

func (h *compactRebuildHarness) run() {
	h.t.Helper()
	result, err := h.pipeline.Run(context.Background(), h.task)
	if err != nil {
		h.t.Fatalf("增量备份失败: %v", err)
	}
	if !result.NewVersion {
		h.t.Fatalf("第 %d 次备份未生成新版本", len(h.snaps)+1)
	}
	h.snaps[result.Timestamp] = compactRebuildCapture(h.t, h.source)
	h.now = h.now.Add(time.Hour)
}

func (h *compactRebuildHarness) buildDataset() {
	h.write("stable.bin", compactRebuildRandom(compactRebuildBlocksize, 1))
	h.write("sub/nested.bin", compactRebuildRandom(compactRebuildBlocksize, 2))
	h.write("multi.bin", compactRebuildRandom(3*compactRebuildBlocksize, 3))
	h.write("victim.bin", compactRebuildRandom(compactRebuildBlocksize, 4))
	h.run()
	for i := 1; i < compactRebuildRuns; i++ {
		h.write(fmt.Sprintf("add%03d.bin", i), compactRebuildRandom(compactRebuildBlocksize, uint64(1000+i)))
		if i == compactRebuildDeleteAt {
			h.remove("victim.bin")
		}
		h.run()
	}
}

func (h *compactRebuildHarness) openDB(path string) *index.DB {
	h.t.Helper()
	db, err := index.Open(path)
	if err != nil {
		h.t.Fatalf("打开索引库失败: %v", err)
	}
	h.t.Cleanup(func() { _ = db.Close() })
	return db
}

func compactRebuildCountVolumes(t *testing.T, target, suffix string) int {
	t.Helper()
	files, err := volume.ScanLayout(target)
	if err != nil {
		t.Fatalf("扫描卷布局失败: %v", err)
	}
	n := 0
	for _, file := range files {
		if strings.HasSuffix(file.Name, suffix) {
			n++
		}
	}
	return n
}

// compactRebuildAssertDIndexCoverage 确认重建索引中的每个块都能定位到卷，
// 且块出现在某个 dindex 的卷映射中，覆盖 compact 迁移过来的全部块。
func compactRebuildAssertDIndexCoverage(t *testing.T, db *index.DB, target string) int {
	t.Helper()
	ctx := context.Background()
	blocks, err := db.ListAllBlocks(ctx)
	if err != nil {
		t.Fatalf("读取重建块列表失败: %v", err)
	}
	if len(blocks) == 0 {
		t.Fatal("重建索引库中没有块")
	}
	for _, block := range blocks {
		vol, err := db.GetVolume(ctx, block.VolumeID)
		if err != nil {
			t.Errorf("块 %s 的卷记录不存在: %v", block.Hash, err)
			continue
		}
		if _, err := os.Stat(volume.Path(target, vol.Name)); err != nil {
			t.Errorf("块 %s 的卷文件 %s 不存在: %v", block.Hash, vol.Name, err)
		}
	}

	covered := make(map[string]bool)
	indexVols, err := db.ListVolumes(ctx, "index")
	if err != nil {
		t.Fatalf("读取重建索引卷失败: %v", err)
	}
	for _, iv := range indexVols {
		dindex, err := volume.ReadIndexVolume(volume.Path(target, iv.Name))
		if err != nil {
			t.Errorf("读取索引卷 %s 失败: %v", iv.Name, err)
			continue
		}
		for _, ref := range dindex.Volume.Blocks {
			covered[ref.Hash] = true
		}
	}
	for _, block := range blocks {
		if !covered[block.Hash] {
			t.Errorf("块 %s 未被重建后的任何 dindex 覆盖", block.Hash)
		}
	}
	return len(blocks)
}

// TestRebuildAfterCompactSmallVolumes 覆盖简报目标 4：
// 合并后用 rebuild.Run 从卷重建索引到临时 DB，确认新 dindex 覆盖所有迁移块，
// 再用重建索引恢复最新版本（并附带最旧保留版本）逐字节比对。
func TestRebuildAfterCompactSmallVolumes(t *testing.T) {
	h := newCompactRebuildHarness(t)
	h.buildDataset()

	ctx := context.Background()
	db := h.openDB(filepath.Join(h.indexDir, h.task.ID+".db"))
	beforeSets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("读取版本列表失败: %v", err)
	}
	if len(beforeSets) != compactRebuildRuns {
		t.Fatalf("版本数 = %d，期望 %d", len(beforeSets), compactRebuildRuns)
	}
	beforeVolumes := compactRebuildCountVolumes(t, h.target, ".dblock.zip")
	if beforeVolumes < 60 {
		t.Fatalf("合并前 dblock 数量 = %d，期望至少 60 个小卷", beforeVolumes)
	}

	report, err := retention.Apply(ctx, db, h.task, h.target, nil, func() time.Time { return h.now })
	if err != nil {
		t.Fatalf("保留清理失败: %v", err)
	}
	if got, want := len(report.DeletedVersions), compactRebuildRuns-compactRebuildKeep; got != want {
		t.Fatalf("保留清理删除版本数 = %d，期望 %d", got, want)
	}

	compactReport, err := compact.Run(ctx, db, h.task, h.target, nil, func() time.Time { return h.now })
	if err != nil {
		t.Fatalf("小卷合并失败: %v", err)
	}
	afterVolumes := compactRebuildCountVolumes(t, h.target, ".dblock.zip")
	t.Logf("合并前 %d 个 dblock，合并后 %d 个，报告 %+v", beforeVolumes, afterVolumes, compactReport)
	if afterVolumes >= beforeVolumes || afterVolumes > 10 {
		t.Fatalf("小卷未按 dblock_size 合并：合并前 %d 个，合并后 %d 个", beforeVolumes, afterVolumes)
	}

	rebuiltIndexDir := filepath.Join(h.root, "data", "index-rebuilt")
	indexPath := filepath.Join(rebuiltIndexDir, h.task.ID+".db")
	rebuildReport, err := rebuild.Run(ctx, rebuild.Options{
		TaskID:    h.task.ID,
		TargetDir: h.target,
		IndexPath: indexPath,
		Now:       func() time.Time { return h.now },
	})
	if err != nil {
		t.Fatalf("合并后重建索引失败: %v", err)
	}
	if rebuildReport.Versions != compactRebuildKeep {
		t.Fatalf("重建版本数 = %d，期望 %d", rebuildReport.Versions, compactRebuildKeep)
	}
	rebuiltDB := h.openDB(indexPath)
	blockCount := compactRebuildAssertDIndexCoverage(t, rebuiltDB, h.target)
	t.Logf("重建索引覆盖 %d 个块、%d 个版本", blockCount, rebuildReport.Versions)

	sets, err := rebuiltDB.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("读取重建版本列表失败: %v", err)
	}
	if len(sets) != compactRebuildKeep {
		t.Fatalf("重建索引版本数 = %d，期望 %d", len(sets), compactRebuildKeep)
	}
	// ListFileSets 按时间从新到旧；sets[0] 是最新版本，sets[len-1] 是最旧保留版本。
	for _, i := range []int{0, len(sets) - 1} {
		set := sets[i]
		want, ok := h.snaps[set.Timestamp]
		if !ok {
			t.Fatalf("版本 %s 没有对应源快照", set.Timestamp)
		}
		dir := filepath.Join(h.root, fmt.Sprintf("rebuilt-restore-%d", i))
		engine := restore.New(restore.Options{
			IndexDir:  rebuiltIndexDir,
			TaskID:    h.task.ID,
			TargetDir: dir,
		})
		restoreReport, err := engine.Restore(ctx, restore.Request{VersionID: set.ID}, h.task)
		if err != nil {
			t.Fatalf("从重建索引恢复版本 %s 失败: %v", set.Timestamp, err)
		}
		if len(restoreReport.Errors) != 0 {
			t.Fatalf("从重建索引恢复版本 %s 出错: %v", set.Timestamp, restoreReport.Errors)
		}
		compactRebuildCompare(t, dir, want)
	}

	// victim.bin 在保留窗口内先有后无，重建后仍保持该时间语义。
	newest, ok := h.snaps[sets[0].Timestamp]
	if !ok {
		t.Fatal("最新版本快照缺失")
	}
	if _, exists := newest["victim.bin"]; exists {
		t.Fatal("最新版本中不应包含已删除的 victim.bin")
	}
	oldest, ok := h.snaps[sets[len(sets)-1].Timestamp]
	if !ok {
		t.Fatal("最旧保留版本快照缺失")
	}
	if _, exists := oldest["victim.bin"]; !exists {
		t.Fatal("最旧保留版本中应包含 victim.bin")
	}
}
