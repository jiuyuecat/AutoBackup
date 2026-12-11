package rebuild_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/rebuild"
	"autobackup/internal/backup/incr/restore"
	"autobackup/internal/backup/incr/verifytest"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
)

const (
	rebuildTestTaskID    = "rbtask"
	rebuildTestBlocksize = 4096
)

func rebuildTestNow() time.Time {
	return time.Date(2026, 12, 8, 3, 4, 5, 0, time.UTC)
}

// rebuildHarness 集中管理源目录、备份目标、索引目录与真实增量 Pipeline。
type rebuildHarness struct {
	t        *testing.T
	root     string
	source   string
	target   string
	indexes  string
	locks    string
	pipeline *incr.Pipeline
	task     config.Task
}

func rebuildNewHarness(t *testing.T) *rebuildHarness {
	t.Helper()
	root := t.TempDir()
	h := &rebuildHarness{
		t:       t,
		root:    root,
		source:  filepath.Join(root, "source"),
		target:  filepath.Join(root, "target"),
		indexes: filepath.Join(root, "data", "index"),
		locks:   filepath.Join(root, "data", "locks"),
	}
	if err := os.MkdirAll(h.source, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	if err := os.MkdirAll(h.target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	now := rebuildTestNow()
	h.pipeline = incr.New(incr.Options{
		IndexDir: h.indexes,
		LockDir:  h.locks,
		Now:      func() time.Time { return now },
	})
	h.task = config.Task{
		ID:               rebuildTestTaskID,
		Name:             rebuildTestTaskID,
		Type:             config.TaskTypeIncremental,
		Enabled:          true,
		SourcePath:       h.source,
		TargetPath:       h.target,
		Schedule:         "02:00",
		CompressionLevel: 6,
		Blocksize:        rebuildTestBlocksize,
		DblockSize:       1 << 20,
	}
	return h
}

func (h *rebuildHarness) write(rel string, data []byte) {
	h.t.Helper()
	abs := filepath.Join(h.source, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		h.t.Fatalf("创建父目录失败: %v", err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		h.t.Fatalf("写入文件 %s 失败: %v", rel, err)
	}
}

func (h *rebuildHarness) remove(rel string) {
	h.t.Helper()
	if err := os.Remove(filepath.Join(h.source, filepath.FromSlash(rel))); err != nil {
		h.t.Fatalf("删除文件 %s 失败: %v", rel, err)
	}
}

func (h *rebuildHarness) run() incr.Result {
	h.t.Helper()
	result, err := h.pipeline.Run(context.Background(), h.task)
	if err != nil {
		h.t.Fatalf("增量备份失败: %v", err)
	}
	if !result.NewVersion {
		h.t.Fatalf("预期生成新版本，实际没有变化")
	}
	return result
}

func (h *rebuildHarness) dbPath() string {
	return filepath.Join(h.indexes, h.task.ID+".db")
}

// rebuildPattern 生成可重复的测试内容。
func rebuildPattern(size int, seed int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte((i*31 + seed*17) % 251)
	}
	return data
}

// rebuildSourceSnapshot 是源目录的文件/目录/符号链接快照，用于恢复比对。
type rebuildSourceSnapshot map[string]rebuildSourceEntry

type rebuildSourceEntry struct {
	typ    string
	data   []byte
	target string
}

func rebuildCaptureSource(t *testing.T, root string) rebuildSourceSnapshot {
	t.Helper()
	snapshot := make(rebuildSourceSnapshot)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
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
		case entry.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			snapshot[rel] = rebuildSourceEntry{typ: "symlink", target: target}
		case entry.IsDir():
			snapshot[rel] = rebuildSourceEntry{typ: "dir"}
		case entry.Type().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			snapshot[rel] = rebuildSourceEntry{typ: "file", data: data}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("读取源目录快照失败: %v", err)
	}
	return snapshot
}

// rebuildFileInfo 是一个 filelookup 及其块序列的稳定表示。
type rebuildFileInfo struct {
	Path        string
	Type        string
	Size        int64
	MtimeNS     int64
	MetaHash    string
	MetaJSON    string
	LinkTarget  string
	FullHash    string
	Length      int64
	BlockHashes []string
	ListHashes  []string
}

type rebuildVersionInfo struct {
	Timestamp string
	FileCount int64
	TotalSize int64
	IsFull    bool
	SourceOS  string
	Files     []rebuildFileInfo
}

type rebuildDBInfo struct {
	Versions []rebuildVersionInfo // 按时间/ID 升序
	Volumes  []string             // "type|name|size|hash"
	Blocks   map[string]string    // "hash/size" -> dblock 名
	Links    []string             // "dindex=>dblock"
}

// rebuildCaptureDB 读取索引库中与重建结果相关的全部结构。
func rebuildCaptureDB(t *testing.T, db *index.DB) rebuildDBInfo {
	t.Helper()
	ctx := context.Background()

	filesets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("读取版本列表失败: %v", err)
	}
	info := rebuildDBInfo{Blocks: make(map[string]string)}
	for i := len(filesets) - 1; i >= 0; i-- {
		version := rebuildVersionInfo{
			Timestamp: filesets[i].Timestamp,
			FileCount: filesets[i].FileCount,
			TotalSize: filesets[i].TotalSize,
			IsFull:    filesets[i].IsFull,
			SourceOS:  filesets[i].SourceOS,
		}
		lookups, err := db.ListFileLookupsByFileSet(ctx, filesets[i].ID)
		if err != nil {
			t.Fatalf("读取版本 %d 的文件失败: %v", filesets[i].ID, err)
		}
		for _, lookup := range lookups {
			file := rebuildFileInfo{
				Path:       lookup.Path,
				Type:       lookup.Type,
				Size:       lookup.Size,
				MtimeNS:    lookup.MtimeNS,
				MetaHash:   lookup.MetaHash,
				MetaJSON:   lookup.MetaJSON,
				LinkTarget: lookup.LinkTarget,
			}
			if lookup.BlocksetID != 0 {
				blockSet, err := db.GetBlockSet(ctx, lookup.BlocksetID)
				if err != nil {
					t.Fatalf("读取块序列 %d 失败: %v", lookup.BlocksetID, err)
				}
				file.FullHash = blockSet.FullHash
				file.Length = blockSet.Length
				entries, err := db.ListBlockSetEntries(ctx, blockSet.ID)
				if err != nil {
					t.Fatalf("读取块序列条目失败: %v", err)
				}
				for _, entry := range entries {
					block, err := db.GetBlock(ctx, entry.BlockID)
					if err != nil {
						t.Fatalf("读取块 %d 失败: %v", entry.BlockID, err)
					}
					file.BlockHashes = append(file.BlockHashes,
						fmt.Sprintf("%s/%d", block.Hash, block.Size))
				}
				hashes, err := db.ListBlockListHashes(ctx, blockSet.ID)
				if err != nil {
					t.Fatalf("读取 blocklist 失败: %v", err)
				}
				for _, hash := range hashes {
					file.ListHashes = append(file.ListHashes, hash.Hash)
				}
			}
			version.Files = append(version.Files, file)
		}
		sort.Slice(version.Files, func(a, b int) bool {
			left, right := version.Files[a], version.Files[b]
			leftKey := left.Path + "\x00" + left.Type + "\x00" + left.MetaHash + "\x00" + left.FullHash
			rightKey := right.Path + "\x00" + right.Type + "\x00" + right.MetaHash + "\x00" + right.FullHash
			return leftKey < rightKey
		})
		info.Versions = append(info.Versions, version)
	}

	volumes, err := db.ListVolumes(ctx, "")
	if err != nil {
		t.Fatalf("读取卷列表失败: %v", err)
	}
	volumeNames := make(map[int64]string)
	for _, record := range volumes {
		info.Volumes = append(info.Volumes,
			fmt.Sprintf("%s|%s|%d|%s", record.Type, record.Name, record.Size, record.Hash))
		volumeNames[record.ID] = record.Name
	}
	sort.Strings(info.Volumes)

	for _, record := range volumes {
		switch record.Type {
		case "blocks":
			blocks, err := db.ListBlocksByVolume(ctx, record.ID)
			if err != nil {
				t.Fatalf("读取数据卷 %d 的块失败: %v", record.ID, err)
			}
			for _, block := range blocks {
				key := fmt.Sprintf("%s/%d", block.Hash, block.Size)
				info.Blocks[key] = record.Name
			}
		case "index":
			links, err := db.ListIndexBlockLinks(ctx, record.ID)
			if err != nil {
				t.Fatalf("读取索引卷 %d 的关联失败: %v", record.ID, err)
			}
			for _, link := range links {
				info.Links = append(info.Links,
					fmt.Sprintf("%s=>%s", record.Name, volumeNames[link.BlockVolumeID]))
			}
		}
	}
	sort.Strings(info.Links)
	return info
}

func rebuildOpenDB(t *testing.T, path string) *index.DB {
	t.Helper()
	db, err := index.Open(path)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func rebuildCountBlockRows(t *testing.T, db *index.DB) int {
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
			t.Fatalf("读取数据卷块失败: %v", err)
		}
		total += len(blocks)
	}
	return total
}

// TestRunRebuildsAllVersionsFromVolumes 覆盖真实备份的三次运行（首次、
// 修改、删除），重建后逐版本比对索引结构、恢复内容并用 verify 校验。
func TestRunRebuildsAllVersionsFromVolumes(t *testing.T) {
	h := rebuildNewHarness(t)

	h.write("empty.txt", nil)
	h.write("single.txt", rebuildPattern(2000, 1))
	h.write("multi.bin", rebuildPattern(10000, 2))
	h.write("sub/nested.bin", rebuildPattern(5000, 3))
	h.write("中文/文件 名.txt", rebuildPattern(100, 4))
	h.write("keep.txt", rebuildPattern(3000, 5))

	if err := os.Symlink("single.txt", filepath.Join(h.source, "link.txt")); err != nil {
		t.Logf("当前环境不支持创建符号链接，跳过符号链接条目: %v", err)
	}

	var snapshots []rebuildSourceSnapshot
	h.run()
	snapshots = append(snapshots, rebuildCaptureSource(t, h.source))

	h.write("multi.bin", rebuildPattern(10001, 6))
	h.write("single.txt", rebuildPattern(2001, 7))
	h.write("added.txt", rebuildPattern(9, 8))
	h.run()
	snapshots = append(snapshots, rebuildCaptureSource(t, h.source))

	h.remove("empty.txt")
	h.remove("sub/nested.bin")
	h.write("中文/文件 名.txt", rebuildPattern(101, 9))
	h.run()
	snapshots = append(snapshots, rebuildCaptureSource(t, h.source))

	originalDB := rebuildOpenDB(t, h.dbPath())
	original := rebuildCaptureDB(t, originalDB)
	if len(original.Versions) != 3 {
		t.Fatalf("原始索引库版本数 = %d，期望 3", len(original.Versions))
	}
	originalBlocks := rebuildCountBlockRows(t, originalDB)

	rebuildDir := filepath.Join(h.root, "rebuild")
	newIndexPath := filepath.Join(rebuildDir, h.task.ID+".db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID:    h.task.ID,
		TargetDir: h.target,
		IndexPath: newIndexPath,
		Now:       func() time.Time { return rebuildTestNow() },
	})
	if err != nil {
		t.Fatalf("重建索引失败: %v", err)
	}
	if report.Versions != 3 {
		t.Fatalf("Report.Versions = %d，期望 3", report.Versions)
	}
	if report.Warnings != nil {
		t.Logf("重建警告: %v", report.Warnings)
	}
	if report.Blocks != int64(originalBlocks) {
		t.Fatalf("Report.Blocks = %d，原始索引库块数 = %d", report.Blocks, originalBlocks)
	}

	rebuiltDB := rebuildOpenDB(t, newIndexPath)
	rebuilt := rebuildCaptureDB(t, rebuiltDB)
	if !reflect.DeepEqual(original, rebuilt) {
		for i := range original.Versions {
			if i >= len(rebuilt.Versions) {
				t.Fatalf("重建缺少第 %d 个版本", i+1)
			}
			if !reflect.DeepEqual(original.Versions[i], rebuilt.Versions[i]) {
				t.Fatalf("第 %d 个版本不一致\n原始: %#v\n重建: %#v",
					i+1, original.Versions[i], rebuilt.Versions[i])
			}
		}
		if !reflect.DeepEqual(original.Volumes, rebuilt.Volumes) {
			t.Fatalf("卷记录不一致\n原始: %v\n重建: %v", original.Volumes, rebuilt.Volumes)
		}
		if !reflect.DeepEqual(original.Blocks, rebuilt.Blocks) {
			t.Fatalf("块记录不一致\n原始: %v\n重建: %v", original.Blocks, rebuilt.Blocks)
		}
		if !reflect.DeepEqual(original.Links, rebuilt.Links) {
			t.Fatalf("索引卷关联不一致\n原始: %v\n重建: %v", original.Links, rebuilt.Links)
		}
		t.Fatalf("索引库结构不一致")
	}

	// 逐版本恢复并与当时的源目录快照比对。
	ids := rebuildVersionIDs(t, rebuiltDB)
	if len(ids) != len(snapshots) {
		t.Fatalf("重建版本数 = %d，期望 %d", len(ids), len(snapshots))
	}
	for i, want := range snapshots {
		target := filepath.Join(h.root, fmt.Sprintf("restore-%d", i))
		engine := restore.New(restore.Options{
			IndexDir:  rebuildDir,
			TaskID:    h.task.ID,
			TargetDir: target,
		})
		result, err := engine.Restore(context.Background(), restore.Request{VersionID: ids[i]}, h.task)
		if err != nil {
			t.Fatalf("恢复第 %d 个版本失败: %v", i+1, err)
		}
		if len(result.Errors) > 0 {
			t.Fatalf("恢复第 %d 个版本有错误: %v", i+1, result.Errors)
		}
		got := rebuildCaptureSource(t, target)
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("第 %d 个版本恢复内容与源快照不一致\n期望: %v\n实际: %v",
				i+1, want, got)
		}
	}
	// 用 verify 复核新索引库与卷的一致性。
	verifyReport, err := verifytest.Run(context.Background(), verifytest.Options{
		Task:      config.Task{ID: h.task.ID, TargetPath: h.target},
		IndexPath: newIndexPath,
	})
	if err != nil {
		t.Fatalf("verify 失败: %v", err)
	}
	if len(verifyReport.Errors) > 0 {
		t.Fatalf("verify 发现 %d 个错误: %v", len(verifyReport.Errors), verifyReport.Errors)
	}
	if len(verifyReport.Warnings) > 0 {
		t.Logf("verify 警告: %v", verifyReport.Warnings)
	}
	if verifyReport.FilesChecked == 0 {
		t.Fatalf("verify 未检查任何文件")
	}
}

// rebuildVersionIDs 按升序返回重建库的 fileset ID。
func rebuildVersionIDs(t *testing.T, db *index.DB) []int64 {
	t.Helper()
	filesets, err := db.ListFileSets(context.Background())
	if err != nil {
		t.Fatalf("读取版本失败: %v", err)
	}
	ids := make([]int64, len(filesets))
	for i := range filesets {
		ids[i] = filesets[len(filesets)-1-i].ID
	}
	return ids
}

func TestRunRejectsExistingIndexPath(t *testing.T) {
	h := rebuildNewHarness(t)
	indexPath := filepath.Join(h.root, "existing.db")
	const content = "existing sqlite"
	if err := os.WriteFile(indexPath, []byte(content), 0o644); err != nil {
		t.Fatalf("写入现有索引库失败: %v", err)
	}

	_, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("预期拒绝覆盖现有索引库，实际 err = %v", err)
	}
	data, err := os.ReadFile(indexPath)
	if err != nil || string(data) != content {
		t.Fatalf("现有索引库被修改: %q, err=%v", data, err)
	}
}

func TestRunRejectsInvalidOptions(t *testing.T) {
	h := rebuildNewHarness(t)
	longID := strings.Repeat("a", 65)

	cases := []struct {
		name string
		opts rebuild.Options
	}{
		{"任务 ID 为空", rebuild.Options{TaskID: "", TargetDir: h.target, IndexPath: filepath.Join(h.root, "a.db")}},
		{"任务 ID 非法字符", rebuild.Options{TaskID: "../bad", TargetDir: h.target, IndexPath: filepath.Join(h.root, "b.db")}},
		{"任务 ID 过长", rebuild.Options{TaskID: longID, TargetDir: h.target, IndexPath: filepath.Join(h.root, "c.db")}},
		{"目标目录为空", rebuild.Options{TaskID: h.task.ID, TargetDir: "", IndexPath: filepath.Join(h.root, "d.db")}},
		{"目标目录不存在", rebuild.Options{TaskID: h.task.ID, TargetDir: filepath.Join(h.root, "none"), IndexPath: filepath.Join(h.root, "e.db")}},
		{"索引路径为空", rebuild.Options{TaskID: h.task.ID, TargetDir: h.target, IndexPath: ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := rebuild.Run(context.Background(), tc.opts); err == nil {
				t.Fatalf("预期返回错误，实际为 nil")
			}
		})
	}
}

func TestRunRequiresDList(t *testing.T) {
	h := rebuildNewHarness(t)
	// 目标目录里只有本任务的一个 dblock，没有 dlist。
	dblockPath := volume.Path(h.target, h.task.ID+"_b0123456789abcdef0123456789abcdef.dblock.zip")
	if err := os.MkdirAll(filepath.Dir(dblockPath), 0o755); err != nil {
		t.Fatalf("创建 dblock 子目录失败: %v", err)
	}
	if err := os.WriteFile(dblockPath, []byte("x"), 0o644); err != nil {
		t.Fatalf("写入测试卷失败: %v", err)
	}
	indexPath := filepath.Join(h.root, "no-dlist.db")
	_, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err == nil || !strings.Contains(err.Error(), "清单卷") {
		t.Fatalf("预期提示没有清单卷，实际 err = %v", err)
	}
	if _, statErr := os.Stat(indexPath); !os.IsNotExist(statErr) {
		t.Fatalf("失败后不应留下索引库文件，stat err = %v", statErr)
	}
}

func TestRunRejectsCorruptDList(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("a.txt", rebuildPattern(1000, 1))
	h.run()

	dlist := rebuildFindVolume(t, h.target, ".dlist.zip")
	if err := os.WriteFile(dlist, []byte("not a zip"), 0o644); err != nil {
		t.Fatalf("损坏清单卷失败: %v", err)
	}

	indexPath := filepath.Join(h.root, "corrupt-dlist.db")
	_, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err == nil {
		t.Fatalf("清单卷损坏时应返回错误")
	}
	rebuildAssertIndexRemoved(t, indexPath)
}

func TestRunFailsWhenDBlockMissing(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("a.txt", rebuildPattern(3000, 1))
	h.write("multi.bin", rebuildPattern(9000, 2))
	h.run()

	for _, name := range rebuildFindVolumes(t, h.target, ".dblock.zip") {
		if err := os.Remove(volume.Path(h.target, name)); err != nil {
			t.Fatalf("删除数据卷失败: %v", err)
		}
	}

	indexPath := filepath.Join(h.root, "missing-dblock.db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err == nil {
		t.Fatalf("缺失数据卷时应返回错误")
	}
	if !rebuildContainsWarning(report.Warnings, "缺少索引卷") &&
		!rebuildContainsWarning(report.Warnings, "不存在") {
		t.Fatalf("预期有缺失数据卷的警告，实际 %v", report.Warnings)
	}
	rebuildAssertIndexRemoved(t, indexPath)
}

func TestRunFailsWhenDIndexCorrupt(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("multi.bin", rebuildPattern(12000, 1))
	h.run()

	dindex := rebuildFindVolume(t, h.target, ".dindex.zip")
	if err := os.WriteFile(dindex, []byte("broken"), 0o644); err != nil {
		t.Fatalf("损坏索引卷失败: %v", err)
	}

	indexPath := filepath.Join(h.root, "corrupt-dindex.db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err == nil {
		t.Fatalf("索引卷损坏导致块无法定位时应返回错误")
	}
	if !rebuildContainsWarning(report.Warnings, "索引卷") {
		t.Fatalf("预期有索引卷损坏的警告，实际 %v", report.Warnings)
	}
	rebuildAssertIndexRemoved(t, indexPath)
}

// TestRunSkipsUnreadableDIndexRecord 不可读的索引卷不登记进新库，避免出现
// uploaded 但没有 indexblocklink 的永久垃圾记录；文件保留在磁盘上供孤儿分析。
func TestRunSkipsUnreadableDIndexRecord(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("only.txt", []byte("content"))
	h.run()

	brokenName := fmt.Sprintf("%s_i%s.dindex.zip", h.task.ID, strings.Repeat("a", 32))
	brokenPath := filepath.Join(h.target, volume.DirIndexes, brokenName)
	if err := os.WriteFile(brokenPath, []byte("broken"), 0o644); err != nil {
		t.Fatalf("写入损坏索引卷失败: %v", err)
	}

	indexPath := filepath.Join(h.root, "skip-broken-dindex.db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err != nil {
		t.Fatalf("单个不可读索引卷不应导致重建失败: %v", err)
	}
	if !rebuildContainsWarning(report.Warnings, "无法读取") {
		t.Fatalf("预期有索引卷无法读取的警告，实际 %v", report.Warnings)
	}

	db := rebuildOpenDB(t, indexPath)
	volumes, err := db.ListVolumes(context.Background(), "index")
	if err != nil {
		t.Fatalf("读取索引卷记录失败: %v", err)
	}
	for _, record := range volumes {
		if record.Name == brokenName {
			t.Fatalf("不可读的索引卷不应登记为 uploaded: %+v", record)
		}
	}
}

func TestRunCancelledContext(t *testing.T) {
	h := rebuildNewHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	indexPath := filepath.Join(h.root, "cancelled.db")
	_, err := rebuild.Run(ctx, rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("预期 context.Canceled，实际 err = %v", err)
	}
	rebuildAssertIndexRemoved(t, indexPath)
}

func TestRunNilContext(t *testing.T) {
	h := rebuildNewHarness(t)
	if _, err := rebuild.Run(nil, rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: filepath.Join(h.root, "nil.db"),
	}); err == nil {
		t.Fatalf("nil context 应返回错误")
	}
}

// TestRunDuplicateBlockVolume 验证同一块出现在两个数据卷时只记录一次并给出警告。
func TestRunDuplicateBlockVolume(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("a.txt", rebuildPattern(3000, 1))
	h.write("multi.bin", rebuildPattern(9000, 2))
	h.run()

	originalDB := rebuildOpenDB(t, h.dbPath())
	originalBlocks := rebuildCountBlockRows(t, originalDB)

	dblockName := rebuildFindVolumes(t, h.target, ".dblock.zip")[0]
	dindexName := rebuildFindVolumes(t, h.target, ".dindex.zip")[0]
	originalDIndex, err := volume.ReadIndexVolume(volume.Path(h.target, dindexName))
	if err != nil {
		t.Fatalf("读取索引卷失败: %v", err)
	}
	blockPath := volume.Path(h.target, dblockName)
	size, digest, err := rebuildHashFile(blockPath)
	if err != nil {
		t.Fatalf("计算数据卷哈希失败: %v", err)
	}

	duplicateName := h.task.ID + "_b" + strings.Repeat("a", 32) + ".dblock.zip"
	if err := os.WriteFile(volume.Path(h.target, duplicateName), rebuildReadFile(t, blockPath), 0o644); err != nil {
		t.Fatalf("复制数据卷失败: %v", err)
	}
	_, err = volume.WriteIndexVolume(volume.WriteIndexOptions{
		TargetDir: h.target,
		TaskID:    h.task.ID,
		Blocksize: h.task.Blocksize,
		SourceOS:  "windows",
		Now:       rebuildTestNow,
		BlockVolume: volume.SealedVolume{
			Name: duplicateName,
			Size: size,
			Hash: digest,
		},
		Blocks:    originalDIndex.Volume.Blocks,
		ListItems: originalDIndex.Lists,
	})
	if err != nil {
		t.Fatalf("写重复索引卷失败: %v", err)
	}

	indexPath := filepath.Join(h.root, "duplicate.db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err != nil {
		t.Fatalf("重复块场景重建失败: %v", err)
	}
	if !rebuildContainsWarning(report.Warnings, "重复") {
		t.Fatalf("预期重复块警告，实际 %v", report.Warnings)
	}
	if report.Blocks != int64(originalBlocks) {
		t.Fatalf("重复块导致块数变化：Report.Blocks = %d，原始 %d", report.Blocks, originalBlocks)
	}
}

// ------------------------------ 测试辅助函数 ------------------------------

func rebuildFindVolumes(t *testing.T, dir, suffix string) []string {
	t.Helper()
	files, err := volume.ScanLayout(dir)
	if err != nil {
		t.Fatalf("扫描目标目录失败: %v", err)
	}
	names := make([]string, 0)
	for _, file := range files {
		if !strings.HasSuffix(file.Name, suffix) {
			continue
		}
		names = append(names, file.Name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatalf("目标目录中没有 %s 卷", suffix)
	}
	return names
}

func rebuildFindVolume(t *testing.T, dir, suffix string) string {
	t.Helper()
	return volume.Path(dir, rebuildFindVolumes(t, dir, suffix)[0])
}

func rebuildReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取文件失败: %v", err)
	}
	return data
}

func rebuildHashFile(path string) (int64, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, "", err
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func rebuildAssertIndexRemoved(t *testing.T, path string) {
	t.Helper()
	for _, item := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(item); !os.IsNotExist(err) {
			t.Fatalf("失败后不应留下索引库文件 %s（stat err = %v）", item, err)
		}
	}
}

func rebuildContainsWarning(warnings []string, substring string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, substring) {
			return true
		}
	}
	return false
}

func TestRunIgnoresNonFormalVolumeNames(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("a.txt", rebuildPattern(500, 1))
	h.run()

	ignored := []string{
		h.task.ID + "_b0123456789abcdef0123456789abcdef.dblock.zip.bak",
		h.task.ID + "_b0123456789ABCDEF0123456789abcdef.dblock.zip",
		h.task.ID + "_i0123.dindex.zip",
		h.task.ID + "_20261208_030405_0.dlist.zip",
		"other_b0123456789abcdef0123456789abcdef.dblock.zip",
	}
	for _, name := range ignored {
		path := volume.Path(h.target, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("创建测试卷目录失败: %v", err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("写入测试文件失败: %v", err)
		}
	}

	indexPath := filepath.Join(h.root, "strict-names.db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err != nil {
		t.Fatalf("重建失败: %v", err)
	}
	if !rebuildContainsWarning(report.Warnings, "命名不符合") {
		t.Fatalf("预期有命名不符合格式的警告，实际 %v", report.Warnings)
	}
}

func TestRunRebuildsVersionWithoutBlocks(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("empty.txt", nil)
	if err := os.MkdirAll(filepath.Join(h.source, "only-dir"), 0o755); err != nil {
		t.Fatalf("创建空目录失败: %v", err)
	}
	h.run()

	indexPath := filepath.Join(h.root, "no-blocks.db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err != nil {
		t.Fatalf("重建失败: %v", err)
	}
	if report.Versions != 1 || report.Blocks != 0 || report.BlockSets != 0 {
		t.Fatalf("Report = %+v，期望 1 个版本且没有块", report)
	}

	verifyReport, err := verifytest.Run(context.Background(), verifytest.Options{
		Task:      config.Task{ID: h.task.ID, TargetPath: h.target},
		IndexPath: indexPath,
	})
	if err != nil {
		t.Fatalf("verify 失败: %v", err)
	}
	if len(verifyReport.Errors) > 0 {
		t.Fatalf("verify 错误: %v", verifyReport.Errors)
	}
}

// TestRunFallsBackToDBlockForMissingListEntry 验证 dindex 缺少 list 条目时，
// 重建可以从 dblock 读取 blocklist 块解析数据块顺序。
func TestRunFallsBackToDBlockForMissingListEntry(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("multi.bin", rebuildPattern(10000, 1))
	h.run()

	dindexName := rebuildFindVolumes(t, h.target, ".dindex.zip")[0]
	dindexPath := volume.Path(h.target, dindexName)
	dindex, err := volume.ReadIndexVolume(dindexPath)
	if err != nil {
		t.Fatalf("读取索引卷失败: %v", err)
	}
	if len(dindex.Lists) == 0 {
		t.Fatalf("测试索引卷不包含 blocklist 条目")
	}
	var removed string
	for hash := range dindex.Lists {
		removed = hash
		break
	}
	delete(dindex.Lists, removed)

	if _, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
		TargetDir: h.target,
		TaskID:    h.task.ID,
		Blocksize: h.task.Blocksize,
		SourceOS:  "windows",
		Now:       rebuildTestNow,
		BlockVolume: volume.SealedVolume{
			Name: dindex.Volume.Volume,
			Size: dindex.Volume.VolumeSize,
			Hash: dindex.Volume.VolumeHash,
		},
		Blocks:    dindex.Volume.Blocks,
		ListItems: dindex.Lists,
	}); err != nil {
		t.Fatalf("重写索引卷失败: %v", err)
	}
	if err := os.Remove(dindexPath); err != nil {
		t.Fatalf("删除原索引卷失败: %v", err)
	}

	indexPath := filepath.Join(h.root, "fallback.db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err != nil {
		t.Fatalf("缺少 list 条目时重建失败: %v", err)
	}
	_ = report

	db := rebuildOpenDB(t, indexPath)
	fileset, err := db.LatestFileSet(context.Background())
	if err != nil {
		t.Fatalf("读取版本失败: %v", err)
	}
	lookups, err := db.ListFileLookupsByFileSet(context.Background(), fileset.ID)
	if err != nil {
		t.Fatalf("读取文件失败: %v", err)
	}
	if len(lookups) != 1 || lookups[0].Path != "multi.bin" {
		t.Fatalf("文件记录不正确: %+v", lookups)
	}
	blockSet, err := db.GetBlockSet(context.Background(), lookups[0].BlocksetID)
	if err != nil {
		t.Fatalf("读取块序列失败: %v", err)
	}
	data := rebuildPattern(10000, 1)
	if want := core.HashBase64(data); blockSet.FullHash != want {
		t.Fatalf("full_hash = %s，期望 %s", blockSet.FullHash, want)
	}
}

// TestRunFallsBackToHashingDBlockWithoutDIndex 删除 dindex（并移除引用其块的
// 旧版本）后，重建必须回退到完整读取 dblock 计算整体哈希。
func TestRunFallsBackToHashingDBlockWithoutDIndex(t *testing.T) {
	h := rebuildNewHarness(t)
	h.write("data.bin", rebuildPattern(2*rebuildTestBlocksize, 7))
	h.run()

	dlists, err := filepath.Glob(filepath.Join(h.target, "*.dlist.zip"))
	if err != nil || len(dlists) != 1 {
		t.Fatalf("dlist = %v，期望 1 个", dlists)
	}
	oldDList := dlists[0]

	// 生成一个空版本，再删除引用旧 dblock 的 dlist 与全部 dindex。
	h.remove("data.bin")
	h.run()
	if err := os.Remove(oldDList); err != nil {
		t.Fatalf("删除旧 dlist 失败: %v", err)
	}
	dindexes, err := filepath.Glob(filepath.Join(h.target, volume.DirIndexes, "*.dindex.zip"))
	if err != nil {
		t.Fatalf("查找 dindex 失败: %v", err)
	}
	for _, path := range dindexes {
		if err := os.Remove(path); err != nil {
			t.Fatalf("删除 dindex %s 失败: %v", path, err)
		}
	}

	indexPath := filepath.Join(h.root, "fallback-hash.db")
	report, err := rebuild.Run(context.Background(), rebuild.Options{
		TaskID: h.task.ID, TargetDir: h.target, IndexPath: indexPath,
	})
	if err != nil {
		t.Fatalf("无 dindex 的未引用 dblock 不应导致重建失败: %v", err)
	}
	if !rebuildContainsWarning(report.Warnings, "缺少索引卷") {
		t.Fatalf("预期有缺少索引卷的警告，实际 %v", report.Warnings)
	}

	db := rebuildOpenDB(t, indexPath)
	ctx := context.Background()
	volumes, err := db.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatalf("读取数据卷记录失败: %v", err)
	}
	if len(volumes) != 1 {
		t.Fatalf("数据卷记录数 = %d，期望 1", len(volumes))
	}
	data, err := os.ReadFile(volume.Path(h.target, volumes[0].Name))
	if err != nil {
		t.Fatalf("读取 dblock 失败: %v", err)
	}
	sum := sha256.Sum256(data)
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	if volumes[0].Hash != want {
		t.Fatalf("回退计算的哈希 = %s，期望 %s", volumes[0].Hash, want)
	}
}
