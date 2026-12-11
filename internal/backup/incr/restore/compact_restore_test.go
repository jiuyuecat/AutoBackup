package restore_test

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
	"autobackup/internal/backup/incr/restore"
	"autobackup/internal/backup/incr/retention"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
)

// 本文件是“小卷合并”的恢复侧验收：用真实 Pipeline 生成 60 个小卷、保留
// 5 个版本，compact 合并后逐版本恢复并逐字节比对源快照。
//
// 只调用生产接口（Pipeline / retention / compact / restore），不修改任何
// 生产代码；断言失败时优先怀疑 compact 实现。

const (
	compactRestoreTaskID     = "compactrestore"
	compactRestoreBlocksize  = 4096
	compactRestoreDblockSize = 64 << 10 // 60+ 个 ~4KiB 小卷，合并目标 ~64KiB
	compactRestoreRuns       = 60
	compactRestoreKeep       = 5
	compactRestoreDeleteAt   = 57 // 该次运行删除 victim.bin
)

// compactRestoreEntry 是快照中的一个条目，只关心类型与内容。
type compactRestoreEntry struct {
	typ  string
	data []byte
}

// compactRestoreSnapshot 是源目录在某一版本固化后的完整快照，按 '/' 相对路径索引。
type compactRestoreSnapshot map[string]compactRestoreEntry

// compactCaptureSnapshot 递归读取目录下所有普通文件与目录，构造快照。
func compactCaptureSnapshot(t *testing.T, root string) compactRestoreSnapshot {
	t.Helper()
	snap := make(compactRestoreSnapshot)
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
			snap[rel] = compactRestoreEntry{typ: "symlink", data: []byte(target)}
		case d.IsDir():
			snap[rel] = compactRestoreEntry{typ: "dir"}
		case d.Type().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			snap[rel] = compactRestoreEntry{typ: "file", data: data}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描快照目录 %s 失败: %v", root, err)
	}
	return snap
}

// compactCompareSnapshot 逐字节比较恢复结果与版本快照，并拒绝多余条目。
func compactCompareSnapshot(t *testing.T, root string, want compactRestoreSnapshot) {
	t.Helper()
	got := compactCaptureSnapshot(t, root)
	if len(got) != len(want) {
		t.Fatalf("恢复目录条目数 = %d，期望 %d（got=%v want=%v）",
			len(got), len(want), compactSnapshotPaths(got), compactSnapshotPaths(want))
	}
	for rel, wantEntry := range want {
		gotEntry, ok := got[rel]
		if !ok {
			t.Fatalf("恢复目录缺少条目 %s", rel)
		}
		if gotEntry.typ != wantEntry.typ {
			t.Fatalf("条目 %s 类型 = %q，期望 %q", rel, gotEntry.typ, wantEntry.typ)
		}
		if !bytes.Equal(gotEntry.data, wantEntry.data) {
			t.Fatalf("条目 %s 内容不一致：got %d 字节，want %d 字节", rel, len(gotEntry.data), len(wantEntry.data))
		}
	}
}

func compactSnapshotPaths(s compactRestoreSnapshot) []string {
	out := make([]string, 0, len(s))
	for p := range s {
		out = append(out, p)
	}
	return out
}

// compactRandomBytes 生成不可压缩的确定性内容，保证每次备份都产生新块。
func compactRandomBytes(n int, seed uint64) []byte {
	out := make([]byte, n)
	for off, i := 0, uint64(0); off < n; off, i = off+sha256.Size, i+1 {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], seed+i)
		digest := sha256.Sum256(append(buf[:], []byte("autobackup-compact-verify")...))
		copy(out[off:], digest[:])
	}
	return out
}

type compactRestoreHarness struct {
	t        *testing.T
	root     string
	source   string
	target   string
	indexDir string
	lockDir  string
	pipeline *incr.Pipeline
	task     config.Task
	now      time.Time

	// snapshots 按版本时间戳索引；恢复时用 fileset.Timestamp 精确匹配，
	// 避免“最新版本”随版本删除发生跳变。
	snapshots map[string]compactRestoreSnapshot
}

func newCompactRestoreHarness(t *testing.T) *compactRestoreHarness {
	t.Helper()
	root := t.TempDir()
	h := &compactRestoreHarness{
		t:         t,
		root:      root,
		source:    filepath.Join(root, "source"),
		target:    filepath.Join(root, "target"),
		indexDir:  filepath.Join(root, "data", "index"),
		lockDir:   filepath.Join(root, "data", "locks"),
		now:       time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC),
		snapshots: make(map[string]compactRestoreSnapshot),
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
		ID:               compactRestoreTaskID,
		Name:             compactRestoreTaskID,
		Type:             config.TaskTypeIncremental,
		Enabled:          true,
		SourcePath:       h.source,
		TargetPath:       h.target,
		Schedule:         "02:00",
		CompressionLevel: 6,
		Blocksize:        compactRestoreBlocksize,
		DblockSize:       compactRestoreDblockSize,
		KeepVersions:     compactRestoreKeep,
	}
	return h
}

func (h *compactRestoreHarness) write(rel string, data []byte) {
	h.t.Helper()
	abs := filepath.Join(h.source, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		h.t.Fatalf("创建父目录失败 %s: %v", rel, err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		h.t.Fatalf("写入文件失败 %s: %v", rel, err)
	}
}

func (h *compactRestoreHarness) remove(rel string) {
	h.t.Helper()
	if err := os.Remove(filepath.Join(h.source, filepath.FromSlash(rel))); err != nil {
		h.t.Fatalf("删除文件失败 %s: %v", rel, err)
	}
}

func (h *compactRestoreHarness) run() string {
	h.t.Helper()
	result, err := h.pipeline.Run(context.Background(), h.task)
	if err != nil {
		h.t.Fatalf("增量备份失败: %v", err)
	}
	if !result.NewVersion {
		h.t.Fatalf("第 %d 次备份未生成新版本", len(h.snapshots)+1)
	}
	h.snapshots[result.Timestamp] = compactCaptureSnapshot(h.t, h.source)
	h.now = h.now.Add(time.Hour)
	return result.Timestamp
}

// buildDataset 生成 60 个版本：每次新增一个 4KiB 文件形成一个 ~4KiB 小卷；
// stable.bin/sub/nested.bin/multi.bin 的块被多版本共享，victim.bin 在中途删除。
func (h *compactRestoreHarness) buildDataset() {
	h.write("stable.bin", compactRandomBytes(compactRestoreBlocksize, 1))
	h.write("sub/nested.bin", compactRandomBytes(compactRestoreBlocksize, 2))
	h.write("multi.bin", compactRandomBytes(3*compactRestoreBlocksize, 3)) // 多块文件 + blocklist 块
	h.write("victim.bin", compactRandomBytes(compactRestoreBlocksize, 4))
	h.run()

	for i := 1; i < compactRestoreRuns; i++ {
		h.write(fmt.Sprintf("add%03d.bin", i), compactRandomBytes(compactRestoreBlocksize, uint64(1000+i)))
		if i == compactRestoreDeleteAt {
			h.remove("victim.bin")
		}
		h.run()
	}
}

func (h *compactRestoreHarness) openDB() *index.DB {
	h.t.Helper()
	db, err := index.Open(filepath.Join(h.indexDir, h.task.ID+".db"))
	if err != nil {
		h.t.Fatalf("打开索引库失败: %v", err)
	}
	h.t.Cleanup(func() { _ = db.Close() })
	return db
}

func compactCountVolumes(t *testing.T, target, suffix string) int {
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

// compactAssertIndexCoversVolumes 确认索引库中的每个块都能定位到现存卷，
// 且所有块都出现在某个 dindex 的卷映射中（合并后新 dindex 覆盖迁移块）。
func compactAssertIndexCoversVolumes(t *testing.T, db *index.DB, target string) {
	t.Helper()
	ctx := context.Background()

	blocks, err := db.ListAllBlocks(ctx)
	if err != nil {
		t.Fatalf("读取块列表失败: %v", err)
	}
	if len(blocks) == 0 {
		t.Fatal("索引库中没有块")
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
		t.Fatalf("读取索引卷列表失败: %v", err)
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
			t.Errorf("块 %s 未被任何 dindex 覆盖", block.Hash)
		}
	}
}

// TestCompactSmallVolumesRestoreAllRetainedVersions 覆盖简报目标 1-3：
//   - 同一任务 60 次真实备份、每次新增少量文件、产生 60+ 小卷；
//   - 保留 5 个版本后调用 compact.Run 合并小卷；
//   - 逐版本恢复并与源快照逐字节比对，验证共享块、删除文件与版本隔离。
func TestCompactSmallVolumesRestoreAllRetainedVersions(t *testing.T) {
	h := newCompactRestoreHarness(t)
	h.buildDataset()

	ctx := context.Background()
	db := h.openDB()
	beforeSets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("读取版本列表失败: %v", err)
	}
	if len(beforeSets) != compactRestoreRuns {
		t.Fatalf("版本数 = %d，期望 %d", len(beforeSets), compactRestoreRuns)
	}

	beforeVolumes := compactCountVolumes(t, h.target, ".dblock.zip")
	if beforeVolumes < 60 {
		t.Fatalf("合并前 dblock 数量 = %d，期望至少 60 个小卷", beforeVolumes)
	}
	t.Logf("合并前保留 %d 个版本、%d 个小卷", len(beforeSets), beforeVolumes)

	retentionReport, err := retention.Apply(ctx, db, h.task, h.target, nil, func() time.Time { return h.now })
	if err != nil {
		t.Fatalf("保留清理失败: %v", err)
	}
	if got, want := len(retentionReport.DeletedVersions), compactRestoreRuns-compactRestoreKeep; got != want {
		t.Fatalf("保留清理删除版本数 = %d，期望 %d", got, want)
	}

	compactReport, err := compact.Run(ctx, db, h.task, h.target, nil, func() time.Time { return h.now })
	if err != nil {
		t.Fatalf("小卷合并失败: %v", err)
	}
	afterVolumes := compactCountVolumes(t, h.target, ".dblock.zip")
	t.Logf("合并后 dblock 数量 = %d；compact 报告 %+v", afterVolumes, compactReport)
	if afterVolumes >= beforeVolumes {
		t.Fatalf("小卷合并后 dblock 数量 = %d，未少于合并前 %d", afterVolumes, beforeVolumes)
	}
	if afterVolumes > 10 {
		t.Fatalf("小卷合并后仍有 %d 个 dblock，期望按 dblock_size 合并成少量新卷（<= 10）", afterVolumes)
	}
	compactAssertIndexCoversVolumes(t, db, h.target)

	sets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("读取保留版本失败: %v", err)
	}
	if len(sets) != compactRestoreKeep {
		t.Fatalf("保留版本数 = %d，期望 %d", len(sets), compactRestoreKeep)
	}

	var withVictim, withoutVictim int
	for i, set := range sets {
		want, ok := h.snapshots[set.Timestamp]
		if !ok {
			t.Fatalf("版本 %d 时间戳 %s 没有对应快照", i, set.Timestamp)
		}
		if _, ok := want["victim.bin"]; ok {
			withVictim++
		} else {
			withoutVictim++
		}

		dir := filepath.Join(h.root, fmt.Sprintf("restore-%d", i))
		engine := restore.New(restore.Options{
			IndexDir:  h.indexDir,
			TaskID:    h.task.ID,
			TargetDir: dir,
			Conflict:  restore.ConflictOverwrite,
		})
		report, err := engine.Restore(ctx, restore.Request{VersionID: set.ID}, h.task)
		if err != nil {
			t.Fatalf("恢复版本 %s 失败: %v", set.Timestamp, err)
		}
		if len(report.Errors) != 0 {
			t.Fatalf("恢复版本 %s 出现错误: %v", set.Timestamp, report.Errors)
		}
		var wantFiles int64
		for _, entry := range want {
			if entry.typ == "file" {
				wantFiles++
			}
		}
		if report.Restored != wantFiles {
			t.Errorf("版本 %s 恢复文件数 = %d，期望 %d", set.Timestamp, report.Restored, wantFiles)
		}
		compactCompareSnapshot(t, dir, want)
	}
	// victim.bin 必须只出现在删除前的版本中，确认各版本内容没有互相污染。
	if withVictim == 0 || withoutVictim == 0 {
		t.Fatalf("删除文件的时间语义异常：保留版本中包含 victim.bin 的有 %d 个，不包含的有 %d 个",
			withVictim, withoutVictim)
	}
}
