package retention

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/restore"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
)

// testNow 是测试使用的固定时钟。
func testNow() time.Time {
	return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
}

// testEnv 提供一个临时目标目录与索引库。
type testEnv struct {
	db        *index.DB
	indexDir  string
	targetDir string
	task      config.Task
	blockVol  *index.RemoteVolume
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	// 索引库放在 {dir}/index/task.db，便于 DeleteVersion 测试直接用
	// restore.Engine 读取同一任务索引库验证保留版本仍可恢复。
	indexDir := filepath.Join(dir, "index")
	db, err := index.Open(filepath.Join(indexDir, "task.db"))
	if err != nil {
		t.Fatalf("打开测试索引库失败: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("关闭测试索引库失败: %v", err)
		}
	})
	target := filepath.Join(dir, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}

	env := &testEnv{
		db:        db,
		indexDir:  indexDir,
		targetDir: target,
		task: config.Task{
			ID:           "task",
			Type:         config.TaskTypeIncremental,
			TargetPath:   target,
			Blocksize:    4,
			DblockSize:   1024,
			KeepVersions: 0,
		},
	}
	env.blockVol = env.insertVolume(t, "task_b1.dblock.zip", "blocks")
	return env
}

func (e *testEnv) insertVolume(t *testing.T, name, typ string) *index.RemoteVolume {
	t.Helper()
	v := &index.RemoteVolume{
		Name:      name,
		Type:      typ,
		Hash:      "hash-" + name,
		State:     "uploaded",
		CreatedAt: "2026-12-08T00:00:00Z",
		Size:      128,
	}
	if err := e.db.InsertVolume(context.Background(), v); err != nil {
		t.Fatalf("插入卷 %q 失败: %v", name, err)
	}
	return v
}

// newVersion 创建版本与对应的 dlist 卷，并在目标目录写出同名文件。
func (e *testEnv) newVersion(t *testing.T, at time.Time, name string) *index.FileSet {
	t.Helper()
	ctx := context.Background()
	vol := e.insertVolume(t, name, "files")
	if err := os.WriteFile(volume.Path(e.targetDir, name), []byte("dlist"), 0o644); err != nil {
		t.Fatalf("写测试 dlist 失败: %v", err)
	}
	fs := &index.FileSet{
		VolumeID:  vol.ID,
		Timestamp: at.UTC().Format(time.RFC3339),
		FileCount: 0,
		TotalSize: 0,
		IsFull:    true,
		SourceOS:  "windows",
	}
	if err := e.db.InsertFileSet(ctx, fs); err != nil {
		t.Fatalf("插入版本失败: %v", err)
	}
	return fs
}

func (e *testEnv) newBlockSet(t *testing.T, fullHash string, length int64) *index.BlockSet {
	t.Helper()
	bs := &index.BlockSet{FullHash: fullHash, Length: length}
	if err := e.db.InsertBlockSet(context.Background(), bs); err != nil {
		t.Fatalf("插入块序列失败: %v", err)
	}
	return bs
}

func (e *testEnv) newBlock(t *testing.T, hash string, size int64) *index.Block {
	t.Helper()
	b := &index.Block{Hash: hash, Size: size, VolumeID: e.blockVol.ID}
	if err := e.db.InsertBlock(context.Background(), b); err != nil {
		t.Fatalf("插入块失败: %v", err)
	}
	return b
}

func (e *testEnv) addFile(t *testing.T, fs *index.FileSet, path string, blocksetID int64, metaHash string) *index.FileLookup {
	t.Helper()
	ctx := context.Background()
	f, err := e.db.FindFileLookup(ctx, path, "file", blocksetID, metaHash)
	if err != nil {
		if !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("查询文件记录 %q 失败: %v", path, err)
		}
		f = &index.FileLookup{
			Path:       path,
			Type:       "file",
			Size:       4,
			MtimeNS:    1765000000123000000,
			MetaHash:   metaHash,
			MetaJSON:   `{"type":"file"}`,
			BlocksetID: blocksetID,
		}
		if err := e.db.InsertFileLookup(ctx, f); err != nil {
			t.Fatalf("插入文件记录 %q 失败: %v", path, err)
		}
	}
	if err := e.db.InsertFileSetEntry(ctx, fs.ID, f.ID); err != nil {
		t.Fatalf("插入版本条目 %q 失败: %v", path, err)
	}
	return f
}

func TestParseKeepTime(t *testing.T) {
	// retention 与 Web 校验共用 config.ParseKeepTime；这里验证保留策略读取的
	// 解析结果与上限一致。
	for _, tc := range []struct {
		value   string
		want    time.Duration
		wantUse bool
	}{
		{value: "", want: 0, wantUse: false},
		{value: "30m", want: 30 * time.Minute, wantUse: true},
		{value: "12h", want: 12 * time.Hour, wantUse: true},
		{value: "30d", want: 30 * 24 * time.Hour, wantUse: true},
	} {
		got, use, err := config.ParseKeepTime(tc.value)
		if err != nil {
			t.Fatalf("config.ParseKeepTime(%q) 返回错误: %v", tc.value, err)
		}
		if got != tc.want || use != tc.wantUse {
			t.Fatalf("config.ParseKeepTime(%q) = %v, %v；期望 %v, %v", tc.value, got, use, tc.want, tc.wantUse)
		}
	}

	for _, bad := range []string{"30", "d", "0d", "-1d", "30D", "1.5h", "abc"} {
		if _, _, err := config.ParseKeepTime(bad); err == nil {
			t.Fatalf("config.ParseKeepTime(%q) 应返回错误", bad)
		}
	}

	// 上限与 Web 校验一致：超过 MaxKeepTimeDays 视为非法。
	overLimit := fmt.Sprintf("%dd", config.MaxKeepTimeDays+1)
	if _, _, err := config.ParseKeepTime(overLimit); err == nil {
		t.Fatalf("config.ParseKeepTime(%q) 应因超过上限返回错误", overLimit)
	}
}

func TestVersionsToDelete(t *testing.T) {
	now := testNow()
	sets := []index.FileSet{
		{ID: 3, Timestamp: now.Add(-1 * time.Hour).Format(time.RFC3339)},
		{ID: 2, Timestamp: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{ID: 1, Timestamp: now.Add(-90 * 24 * time.Hour).Format(time.RFC3339)},
	}

	for _, tc := range []struct {
		name string
		task config.Task
		sets []index.FileSet
		want []int64
	}{
		{
			name: "未配置策略保留全部",
			task: config.Task{},
			sets: sets,
			want: nil,
		},
		{
			name: "keep_versions 保留最新",
			task: config.Task{KeepVersions: 2},
			sets: sets,
			want: []int64{1},
		},
		{
			name: "keep_versions 大于版本数不删除",
			task: config.Task{KeepVersions: 5},
			sets: sets,
			want: nil,
		},
		{
			name: "keep_time 删除过期版本",
			task: config.Task{KeepTime: "30d"},
			sets: sets,
			want: []int64{1},
		},
		{
			name: "两者取并集",
			task: config.Task{KeepVersions: 1, KeepTime: "30d"},
			sets: sets,
			want: []int64{1},
		},
		{
			name: "并集保留任一条件满足的版本",
			task: config.Task{KeepVersions: 2, KeepTime: "5d"},
			sets: sets,
			// 最新 2 个（id 3、2）与 5 天内的 id 3 取并集，删除 id 1。
			want: []int64{1},
		},
		{
			name: "最新版本永远保留",
			task: config.Task{KeepTime: "1m"},
			sets: []index.FileSet{
				{ID: 9, Timestamp: now.Add(-365 * 24 * time.Hour).Format(time.RFC3339)},
			},
			want: nil,
		},
		{
			name: "输入顺序不限",
			task: config.Task{KeepVersions: 2},
			sets: []index.FileSet{sets[1], sets[2], sets[0]},
			want: []int64{1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := VersionsToDelete(tc.sets, tc.task, now)
			if err != nil {
				t.Fatalf("VersionsToDelete: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("返回 %v，期望 %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("返回 %v，期望 %v", got, tc.want)
				}
			}
		})
	}
}

func TestVersionsToDeleteErrors(t *testing.T) {
	now := testNow()
	sets := []index.FileSet{{ID: 1, Timestamp: now.Format(time.RFC3339)}}

	if _, err := VersionsToDelete(sets, config.Task{KeepTime: "30x"}, now); err == nil ||
		!strings.Contains(err.Error(), "保留时间") {
		t.Fatalf("非法 keep_time 应返回保留时间错误，实际 %v", err)
	}
	if _, err := VersionsToDelete(sets, config.Task{KeepVersions: -1}, now); err == nil ||
		!strings.Contains(err.Error(), "保留版本数") {
		t.Fatalf("负数 keep_versions 应返回错误，实际 %v", err)
	}
	bad := []index.FileSet{{ID: 7, Timestamp: "not-a-time"}}
	if _, err := VersionsToDelete(bad, config.Task{KeepVersions: 1}, now); err == nil ||
		!strings.Contains(err.Error(), "版本 7") {
		t.Fatalf("非法时间应返回带版本 ID 的错误，实际 %v", err)
	}
}

func TestApplyDeletesVersionsAndUnreferencedData(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := testNow()

	oldSet := env.newVersion(t, now.Add(-40*24*time.Hour), "task_20261029_120000.dlist.zip")
	newSet := env.newVersion(t, now.Add(-1*time.Hour), "task_20261208_110000.dlist.zip")

	// 旧版本独有的文件与块。
	oldBlockset := env.newBlockSet(t, "old-full", 4)
	oldBlock := env.newBlock(t, "old-block", 4)
	if err := env.db.InsertBlockSetEntry(ctx, oldBlockset.ID, 0, oldBlock.ID); err != nil {
		t.Fatalf("插入旧块序列条目失败: %v", err)
	}
	env.addFile(t, oldSet, "old-only.txt", oldBlockset.ID, "meta-old")

	// 两个版本共享的文件与块。
	sharedBlockset := env.newBlockSet(t, "shared-full", 4)
	sharedBlock := env.newBlock(t, "shared-block", 4)
	if err := env.db.InsertBlockSetEntry(ctx, sharedBlockset.ID, 0, sharedBlock.ID); err != nil {
		t.Fatalf("插入共享块序列条目失败: %v", err)
	}
	env.addFile(t, oldSet, "shared.txt", sharedBlockset.ID, "meta-shared")
	env.addFile(t, newSet, "shared.txt", sharedBlockset.ID, "meta-shared")

	// 保留版本仅通过 blocklisthash 引用的块必须保留。
	newListSet := env.newBlockSet(t, "new-list-full", 8)
	env.newBlock(t, "list-block", 4)
	if err := env.db.InsertBlockListHash(ctx, newListSet.ID, 0, "list-block"); err != nil {
		t.Fatalf("插入保留版本 blocklist 失败: %v", err)
	}
	env.addFile(t, newSet, "list.dat", newListSet.ID, "meta-list")

	// 被删除版本仅通过 blocklisthash 引用的块应随 blockset 一起清理。
	oldListSet := env.newBlockSet(t, "old-list-full", 8)
	env.newBlock(t, "old-list-block", 4)
	if err := env.db.InsertBlockListHash(ctx, oldListSet.ID, 0, "old-list-block"); err != nil {
		t.Fatalf("插入旧版本 blocklist 失败: %v", err)
	}
	env.addFile(t, oldSet, "old-list.dat", oldListSet.ID, "meta-old-list")

	env.task.KeepVersions = 1
	report, err := Apply(ctx, env.db, env.task, env.targetDir, nil, func() time.Time { return now })
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(report.DeletedVersions) != 1 || report.DeletedVersions[0] != oldSet.ID {
		t.Fatalf("DeletedVersions = %v，期望 [%d]", report.DeletedVersions, oldSet.ID)
	}
	if report.DeletedFiles != 2 {
		t.Fatalf("DeletedFiles = %d，期望 2", report.DeletedFiles)
	}
	if report.DeletedBlocksets != 2 {
		t.Fatalf("DeletedBlocksets = %d，期望 2", report.DeletedBlocksets)
	}
	if report.DeletedBlocks != 2 {
		t.Fatalf("DeletedBlocks = %d，期望 2", report.DeletedBlocks)
	}

	// 旧版本、旧 dlist 卷记录与文件都应删除。
	if _, err := env.db.GetFileSet(ctx, oldSet.ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("旧版本仍存在，err = %v", err)
	}
	if _, err := env.db.GetVolume(ctx, oldSet.VolumeID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("旧 dlist 卷记录仍存在，err = %v", err)
	}
	if _, err := os.Stat(volume.Path(env.targetDir, "task_20261029_120000.dlist.zip")); !os.IsNotExist(err) {
		t.Fatalf("旧 dlist 文件仍存在，err = %v", err)
	}
	if _, err := os.Stat(volume.Path(env.targetDir, "task_20261208_110000.dlist.zip")); err != nil {
		t.Fatalf("保留版本的 dlist 文件不应删除: %v", err)
	}

	// 旧版本独有的 filelookup/blockset/block 删除，共享数据保留。
	if _, err := env.db.FindFileLookup(ctx, "old-only.txt", "file", oldBlockset.ID, "meta-old"); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("旧文件记录仍存在，err = %v", err)
	}
	if _, err := env.db.GetBlockSet(ctx, oldBlockset.ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("旧块序列仍存在，err = %v", err)
	}
	if _, err := env.db.FindBlock(ctx, "old-block", 4); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("旧块记录仍存在，err = %v", err)
	}
	deleted, err := env.db.DeleteDeletedBlocksByVolume(ctx, env.blockVol.ID)
	if err != nil {
		t.Fatalf("DeleteDeletedBlocksByVolume: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deletedblock 行数 = %d，期望 2（old-block 与 old-list-block）", deleted)
	}

	if _, err := env.db.FindFileLookup(ctx, "shared.txt", "file", sharedBlockset.ID, "meta-shared"); err != nil {
		t.Fatalf("共享文件记录不应删除: %v", err)
	}
	if _, err := env.db.GetBlockSet(ctx, sharedBlockset.ID); err != nil {
		t.Fatalf("共享块序列不应删除: %v", err)
	}
	if _, err := env.db.FindBlock(ctx, "shared-block", 4); err != nil {
		t.Fatalf("共享块不应删除: %v", err)
	}
	if _, err := env.db.GetBlockSet(ctx, newListSet.ID); err != nil {
		t.Fatalf("保留版本的块序列不应删除: %v", err)
	}
	if _, err := env.db.FindBlock(ctx, "list-block", 4); err != nil {
		t.Fatalf("保留版本的 blocklist 块不应删除: %v", err)
	}

	// 幂等：第二次没有删除。
	again, err := Apply(ctx, env.db, env.task, env.targetDir, nil, func() time.Time { return now })
	if err != nil {
		t.Fatalf("第二次 Apply: %v", err)
	}
	if len(again.DeletedVersions) != 0 || again.DeletedFiles != 0 ||
		again.DeletedBlocksets != 0 || again.DeletedBlocks != 0 {
		t.Fatalf("第二次 Apply 不应有删除，实际 %+v", again)
	}
}

func TestApplyKeepsLatestVersionWhenExpired(t *testing.T) {
	env := newTestEnv(t)
	now := testNow()
	set := env.newVersion(t, now.Add(-365*24*time.Hour), "task_20251208_120000.dlist.zip")

	env.task.KeepTime = "1m"
	report, err := Apply(context.Background(), env.db, env.task, env.targetDir, nil,
		func() time.Time { return now })
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(report.DeletedVersions) != 0 {
		t.Fatalf("最新版本不应删除，实际 %v", report.DeletedVersions)
	}
	if _, err := env.db.GetFileSet(context.Background(), set.ID); err != nil {
		t.Fatalf("最新版本应保留: %v", err)
	}
	if _, err := os.Stat(volume.Path(env.targetDir, "task_20251208_120000.dlist.zip")); err != nil {
		t.Fatalf("最新版本 dlist 应保留: %v", err)
	}
}

func TestApplyWarnsOnUnsafeDListName(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := testNow()

	// 旧版本使用路径穿越形式的清单卷名，验证不会删除目标目录外的文件。
	unsafeVol := env.insertVolume(t, "../evil.dlist.zip", "files")
	oldSet := &index.FileSet{
		VolumeID:  unsafeVol.ID,
		Timestamp: now.Add(-40 * 24 * time.Hour).UTC().Format(time.RFC3339),
		IsFull:    true,
		SourceOS:  "windows",
	}
	if err := env.db.InsertFileSet(ctx, oldSet); err != nil {
		t.Fatalf("插入旧版本失败: %v", err)
	}
	env.newVersion(t, now.Add(-1*time.Hour), "task_20261208_110000.dlist.zip")

	env.task.KeepVersions = 1
	report, err := Apply(ctx, env.db, env.task, env.targetDir, nil, func() time.Time { return now })
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "不是安全的文件名") {
		t.Fatalf("Warnings = %v，期望包含安全文件名警告", report.Warnings)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(env.targetDir), "evil.dlist.zip")); !os.IsNotExist(err) {
		t.Fatalf("不应删除目标目录外的文件，err = %v", err)
	}
}

func TestApplyCancelled(t *testing.T) {
	env := newTestEnv(t)
	now := testNow()
	oldSet := env.newVersion(t, now.Add(-40*24*time.Hour), "task_20261029_120000.dlist.zip")
	env.newVersion(t, now.Add(-1*time.Hour), "task_20261208_110000.dlist.zip")
	env.task.KeepVersions = 1

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Apply(ctx, env.db, env.task, env.targetDir, nil,
		func() time.Time { return now }); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后应返回 context.Canceled，实际 %v", err)
	}
	if _, err := env.db.GetFileSet(context.Background(), oldSet.ID); err != nil {
		t.Fatalf("取消后版本应保留: %v", err)
	}
}

// newContentFile 创建真实可恢复的文件：数据块、块序列、文件记录与版本条目。
// dblock 条目由调用方最后统一写出（见 writeDBlock）。
func (e *testEnv) newContentFile(t *testing.T, set *index.FileSet, path string, data []byte) (*index.FileLookup, *index.Block) {
	t.Helper()
	ctx := context.Background()
	hash := core.HashBase64(data)

	block := &index.Block{Hash: hash, Size: int64(len(data)), VolumeID: e.blockVol.ID}
	if err := e.db.InsertBlock(ctx, block); err != nil {
		t.Fatalf("插入数据块 %q 失败: %v", path, err)
	}
	bs := &index.BlockSet{FullHash: hash, Length: int64(len(data))}
	if err := e.db.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("插入块序列 %q 失败: %v", path, err)
	}
	if err := e.db.InsertBlockSetEntry(ctx, bs.ID, 0, block.ID); err != nil {
		t.Fatalf("插入块序列条目 %q 失败: %v", path, err)
	}

	metaJSON, metaHash, err := core.MetaJSON(fsutil.Meta{
		Type: "file",
		Size: int64(len(data)),
		Mode: 0o644,
	})
	if err != nil {
		t.Fatalf("编码元数据 %q 失败: %v", path, err)
	}
	lookup := &index.FileLookup{
		Path:       path,
		Type:       "file",
		Size:       int64(len(data)),
		MtimeNS:    1765000000123000000,
		MetaHash:   metaHash,
		MetaJSON:   metaJSON,
		BlocksetID: bs.ID,
	}
	if err := e.db.InsertFileLookup(ctx, lookup); err != nil {
		t.Fatalf("插入文件记录 %q 失败: %v", path, err)
	}
	if err := e.db.InsertFileSetEntry(ctx, set.ID, lookup.ID); err != nil {
		t.Fatalf("插入版本条目 %q 失败: %v", path, err)
	}
	return lookup, block
}

// writeDBlock 在备份目标目录的 dblock/ 写出一个 dblock zip，条目名是块哈希。
func (e *testEnv) writeDBlock(t *testing.T, entries map[string][]byte) {
	t.Helper()
	path := volume.Path(e.targetDir, e.blockVol.Name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建 dblock 目录失败: %v", err)
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatalf("创建 dblock 失败: %v", err)
	}
	zw := zip.NewWriter(out)
	for hash, data := range entries {
		w, err := zw.Create(hash)
		if err != nil {
			t.Fatalf("写入 dblock 条目 %s 失败: %v", hash, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("写入 dblock 内容 %s 失败: %v", hash, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 dblock 失败: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("关闭 dblock 文件失败: %v", err)
	}
}

func TestDeleteVersionKeepsOtherVersionsRestorable(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := testNow()

	oldSet := env.newVersion(t, now.Add(-2*time.Hour), "task_20261208_100000.dlist.zip")
	newSet := env.newVersion(t, now.Add(-1*time.Hour), "task_20261208_110000.dlist.zip")

	newData := []byte("new!")
	sharedData := []byte("shared")
	oldData := []byte("old!")

	// 保留版本独有的数据与两个版本共享的数据。
	_, newBlock := env.newContentFile(t, newSet, "new.txt", newData)
	sharedLookup, sharedBlock := env.newContentFile(t, oldSet, "shared.txt", sharedData)
	if err := env.db.InsertFileSetEntry(ctx, newSet.ID, sharedLookup.ID); err != nil {
		t.Fatalf("把共享文件加入保留版本失败: %v", err)
	}

	// 被删除版本独有的数据。
	_, oldBlock := env.newContentFile(t, oldSet, "old.txt", oldData)

	env.writeDBlock(t, map[string][]byte{
		newBlock.Hash:    newData,
		sharedBlock.Hash: sharedData,
		oldBlock.Hash:    oldData,
	})

	report, err := DeleteVersion(ctx, env.db, env.task, env.targetDir, oldSet.ID, nil,
		func() time.Time { return now })
	if err != nil {
		t.Fatalf("DeleteVersion: %v", err)
	}
	if len(report.DeletedVersions) != 1 || report.DeletedVersions[0] != oldSet.ID {
		t.Fatalf("DeletedVersions = %v，期望 [%d]", report.DeletedVersions, oldSet.ID)
	}
	if report.DeletedFiles != 1 || report.DeletedBlocksets != 1 || report.DeletedBlocks != 1 {
		t.Fatalf("删除统计 = %+v，期望各 1", report)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("Warnings = %v，期望为空", report.Warnings)
	}

	// 版本、dlist 卷记录与 dlist 文件都应删除。
	if _, err := env.db.GetFileSet(ctx, oldSet.ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("被删除版本仍存在，err = %v", err)
	}
	if _, err := env.db.GetVolume(ctx, oldSet.VolumeID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("被删除版本的 dlist 卷记录仍存在，err = %v", err)
	}
	if _, err := os.Stat(volume.Path(env.targetDir, "task_20261208_100000.dlist.zip")); !os.IsNotExist(err) {
		t.Fatalf("被删除版本的 dlist 文件仍存在，err = %v", err)
	}

	// 保留版本与其 dlist 文件仍存在，共享文件与共享块必须保留。
	if _, err := env.db.GetFileSet(ctx, newSet.ID); err != nil {
		t.Fatalf("保留版本应存在: %v", err)
	}
	if _, err := os.Stat(volume.Path(env.targetDir, "task_20261208_110000.dlist.zip")); err != nil {
		t.Fatalf("保留版本的 dlist 文件不应删除: %v", err)
	}
	lookups, err := env.db.ListFileLookupsByFileSet(ctx, newSet.ID)
	if err != nil {
		t.Fatalf("ListFileLookupsByFileSet: %v", err)
	}
	if len(lookups) != 2 {
		t.Fatalf("保留版本文件数 = %d，期望 2: %+v", len(lookups), lookups)
	}
	if _, err := env.db.FindFileLookup(ctx, "shared.txt", "file", sharedLookup.BlocksetID, sharedLookup.MetaHash); err != nil {
		t.Fatalf("共享文件记录不应删除: %v", err)
	}
	if _, err := env.db.FindBlock(ctx, sharedBlock.Hash, sharedBlock.Size); err != nil {
		t.Fatalf("共享块不应删除: %v", err)
	}
	if _, err := env.db.FindBlock(ctx, newBlock.Hash, newBlock.Size); err != nil {
		t.Fatalf("保留版本的数据块不应删除: %v", err)
	}

	// 被删除版本的独有文件/块清理，块移入 deletedblock。
	if _, err := env.db.FindBlock(ctx, oldBlock.Hash, oldBlock.Size); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("被删除版本的块仍存在，err = %v", err)
	}
	deleted, err := env.db.DeleteDeletedBlocksByVolume(ctx, env.blockVol.ID)
	if err != nil {
		t.Fatalf("DeleteDeletedBlocksByVolume: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deletedblock 行数 = %d，期望 1（%s）", deleted, oldBlock.Hash)
	}

	// 保留版本必须仍可完整恢复（逐字节校验）。
	restoreDir := filepath.Join(t.TempDir(), "restore")
	engine := restore.New(restore.Options{
		IndexDir:  env.indexDir,
		TaskID:    env.task.ID,
		TargetDir: restoreDir,
	})
	restoreReport, err := engine.Restore(ctx, restore.Request{VersionID: newSet.ID}, env.task)
	if err != nil {
		t.Fatalf("恢复保留版本失败: %v", err)
	}
	if restoreReport.Restored != 2 || len(restoreReport.Errors) != 0 {
		t.Fatalf("恢复结果 = %+v，期望 2 个文件且无错误", restoreReport)
	}
	for name, want := range map[string][]byte{"new.txt": newData, "shared.txt": sharedData} {
		got, err := os.ReadFile(filepath.Join(restoreDir, name))
		if err != nil {
			t.Fatalf("读取恢复文件 %s 失败: %v", name, err)
		}
		if string(got) != string(want) {
			t.Fatalf("恢复文件 %s = %q，期望 %q", name, got, want)
		}
	}

	// 幂等：重复删除返回 ErrNotFound，且不产生新的删除。
	if _, err := DeleteVersion(ctx, env.db, env.task, env.targetDir, oldSet.ID, nil,
		func() time.Time { return now }); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("重复删除应返回 ErrNotFound，实际 %v", err)
	}
}

func TestDeleteVersionRefusesLatestMissingAndCancelled(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := testNow()

	oldSet := env.newVersion(t, now.Add(-2*time.Hour), "task_20261208_100000.dlist.zip")
	newSet := env.newVersion(t, now.Add(-1*time.Hour), "task_20261208_110000.dlist.zip")

	// 最新版本默认拒绝删除。
	if _, err := DeleteVersion(ctx, env.db, env.task, env.targetDir, newSet.ID, nil, nil); !errors.Is(err, ErrLatestVersion) {
		t.Fatalf("删除最新版本应返回 ErrLatestVersion，实际 %v", err)
	}
	for _, set := range []*index.FileSet{oldSet, newSet} {
		if _, err := env.db.GetFileSet(ctx, set.ID); err != nil {
			t.Fatalf("拒绝删除后版本 %d 应保留: %v", set.ID, err)
		}
	}

	// 版本不存在返回 ErrNotFound。
	if _, err := DeleteVersion(ctx, env.db, env.task, env.targetDir, 99999, nil, nil); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("删除不存在版本应返回 ErrNotFound，实际 %v", err)
	}

	// 非法版本 ID。
	if _, err := DeleteVersion(ctx, env.db, env.task, env.targetDir, 0, nil, nil); err == nil {
		t.Fatal("版本 ID 为 0 应返回错误")
	}

	// 取消后不产生任何删除。
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := DeleteVersion(cancelled, env.db, env.task, env.targetDir, oldSet.ID, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后应返回 context.Canceled，实际 %v", err)
	}
	if _, err := env.db.GetFileSet(ctx, oldSet.ID); err != nil {
		t.Fatalf("取消后版本应保留: %v", err)
	}
}

func TestDeleteVersionKeepsSharedDListVolume(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := testNow()

	env.newVersion(t, now.Add(-1*time.Hour), "task_20261208_110000.dlist.zip")
	sharedVol := env.insertVolume(t, "task_shared.dlist.zip", "files")
	if err := os.WriteFile(volume.Path(env.targetDir, sharedVol.Name), []byte("dlist"), 0o644); err != nil {
		t.Fatalf("写共享 dlist 文件失败: %v", err)
	}
	middleSet := &index.FileSet{
		VolumeID:  sharedVol.ID,
		Timestamp: now.Add(-2 * time.Hour).UTC().Format(time.RFC3339),
		IsFull:    true,
		SourceOS:  "windows",
	}
	if err := env.db.InsertFileSet(ctx, middleSet); err != nil {
		t.Fatalf("插入中间版本失败: %v", err)
	}
	oldSet := &index.FileSet{
		VolumeID:  sharedVol.ID,
		Timestamp: now.Add(-3 * time.Hour).UTC().Format(time.RFC3339),
		IsFull:    true,
		SourceOS:  "windows",
	}
	if err := env.db.InsertFileSet(ctx, oldSet); err != nil {
		t.Fatalf("插入旧版本失败: %v", err)
	}

	report, err := DeleteVersion(ctx, env.db, env.task, env.targetDir, middleSet.ID, nil,
		func() time.Time { return now })
	if err != nil {
		t.Fatalf("DeleteVersion: %v", err)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("Warnings = %v，期望为空", report.Warnings)
	}
	// 旧版本仍引用同一 dlist 卷，卷记录与文件都不能删除。
	if _, err := env.db.GetFileSet(ctx, middleSet.ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("中间版本仍存在，err = %v", err)
	}
	if _, err := env.db.GetVolume(ctx, sharedVol.ID); err != nil {
		t.Fatalf("共享 dlist 卷记录不应删除: %v", err)
	}
	if _, err := os.Stat(volume.Path(env.targetDir, sharedVol.Name)); err != nil {
		t.Fatalf("共享 dlist 文件不应删除: %v", err)
	}
	if _, err := env.db.GetFileSet(ctx, oldSet.ID); err != nil {
		t.Fatalf("旧版本应保留: %v", err)
	}
}
