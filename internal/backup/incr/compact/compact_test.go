package compact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
)

// compactReadVolumeBlock 是测试用的块读取 helper，复用生产 BlockReader。
func compactReadVolumeBlock(t *testing.T, dir, volumeName, hash string) ([]byte, error) {
	t.Helper()
	reader, err := volume.NewBlockReader(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	return reader.ReadBlock(volumeName, hash)
}

// testEnv 是 compact 测试的索引库与目标目录。
type testEnv struct {
	db   *index.DB
	dir  string
	task config.Task
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	root := t.TempDir()
	db, err := index.Open(filepath.Join(root, "index.db"))
	if err != nil {
		t.Fatalf("打开测试索引库失败: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("关闭测试索引库失败: %v", err)
		}
	})
	dir := filepath.Join(root, "target")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	return &testEnv{
		db:  db,
		dir: dir,
		task: config.Task{
			ID:         "task",
			Type:       config.TaskTypeIncremental,
			TargetPath: dir,
			SourcePath: dir,
			Blocksize:  64,
			DblockSize: 4096,
		},
	}
}

// createdVolume 是测试中写出的一个 dblock + dindex。
type createdVolume struct {
	blockVol *index.RemoteVolume
	indexVol *index.RemoteVolume
	blocks   map[string]*index.Block
}

// writeDBlock 用真实卷写出 dblock/dindex 并登记索引库。
func (e *testEnv) writeDBlock(t *testing.T, contents map[string][]byte, listItems map[string][]byte) *createdVolume {
	t.Helper()
	ctx := context.Background()

	hashes := make([]string, 0, len(contents))
	for hash := range contents {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)

	writer, err := volume.NewBlockWriter(volume.BlockWriterOptions{
		TargetDir:  e.dir,
		TaskID:     e.task.ID,
		Blocksize:  e.task.Blocksize,
		DblockSize: e.task.DblockSize,
		SourceOS:   fsutil.OSName(),
	})
	if err != nil {
		t.Fatalf("创建测试数据卷失败: %v", err)
	}
	for _, hash := range hashes {
		if err := writer.Add(hash, contents[hash]); err != nil {
			t.Fatalf("写入测试块 %s 失败: %v", hash, err)
		}
	}
	sealed, err := writer.Seal()
	if err != nil {
		t.Fatalf("封存测试数据卷失败: %v", err)
	}
	indexVol, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
		TargetDir:   e.dir,
		TaskID:      e.task.ID,
		Blocksize:   e.task.Blocksize,
		SourceOS:    fsutil.OSName(),
		BlockVolume: *sealed,
		Blocks:      writer.Blocks(),
		ListItems:   listItems,
	})
	if err != nil {
		t.Fatalf("写测试索引卷失败: %v", err)
	}
	for _, item := range []struct{ name, path string }{
		{sealed.Name, sealed.Path},
		{indexVol.Name, indexVol.Path},
	} {
		if want := volume.Path(e.dir, item.name); item.path != want {
			t.Fatalf("卷 %s 写在 %s，期望新布局路径 %s", item.name, item.path, want)
		}
	}

	blockVol := &index.RemoteVolume{
		Name:      sealed.Name,
		Type:      "blocks",
		Size:      sealed.Size,
		Hash:      sealed.Hash,
		State:     "uploaded",
		CreatedAt: "2026-12-08T00:00:00Z",
	}
	if err := e.db.InsertVolume(ctx, blockVol); err != nil {
		t.Fatalf("插入测试数据卷记录失败: %v", err)
	}
	indexRec := &index.RemoteVolume{
		Name:      indexVol.Name,
		Type:      "index",
		Size:      indexVol.Size,
		Hash:      indexVol.Hash,
		State:     "uploaded",
		CreatedAt: "2026-12-08T00:00:00Z",
	}
	if err := e.db.InsertVolume(ctx, indexRec); err != nil {
		t.Fatalf("插入测试索引卷记录失败: %v", err)
	}

	blocks := make(map[string]*index.Block, len(contents))
	for _, ref := range writer.Blocks() {
		block := &index.Block{Hash: ref.Hash, Size: ref.Size, VolumeID: blockVol.ID}
		if err := e.db.InsertBlock(ctx, block); err != nil {
			t.Fatalf("插入测试块记录失败: %v", err)
		}
		blocks[ref.Hash] = block
	}
	if err := e.db.InsertIndexBlockLink(ctx, indexRec.ID, blockVol.ID); err != nil {
		t.Fatalf("插入测试索引关联失败: %v", err)
	}
	return &createdVolume{blockVol: blockVol, indexVol: indexRec, blocks: blocks}
}

// addBlockSet 创建块序列，并把 blocks 按顺序写成 blocksetentry。
func (e *testEnv) addBlockSet(t *testing.T, fullHash string, length int64, listHashes []string, blocks ...*index.Block) *index.BlockSet {
	t.Helper()
	ctx := context.Background()
	bs := &index.BlockSet{FullHash: fullHash, Length: length}
	if err := e.db.InsertBlockSet(ctx, bs); err != nil {
		t.Fatalf("插入块序列失败: %v", err)
	}
	for i, block := range blocks {
		if err := e.db.InsertBlockSetEntry(ctx, bs.ID, i, block.ID); err != nil {
			t.Fatalf("插入块序列条目失败: %v", err)
		}
	}
	for i, hash := range listHashes {
		if err := e.db.InsertBlockListHash(ctx, bs.ID, i, hash); err != nil {
			t.Fatalf("插入 blocklist 哈希失败: %v", err)
		}
	}
	return bs
}

// addVersion 创建 dlist 卷、版本、文件记录与版本条目。
func (e *testEnv) addVersion(t *testing.T, name string, bs *index.BlockSet) *index.FileSet {
	t.Helper()
	ctx := context.Background()
	vol := &index.RemoteVolume{
		Name:      name,
		Type:      "files",
		State:     "uploaded",
		CreatedAt: "2026-12-08T00:00:00Z",
	}
	if err := e.db.InsertVolume(ctx, vol); err != nil {
		t.Fatalf("插入测试 dlist 卷失败: %v", err)
	}
	fs := &index.FileSet{
		VolumeID:  vol.ID,
		Timestamp: "2026-12-08T00:00:00Z",
		FileCount: 1,
		TotalSize: 8,
		IsFull:    true,
		SourceOS:  fsutil.OSName(),
	}
	if err := e.db.InsertFileSet(ctx, fs); err != nil {
		t.Fatalf("插入测试版本失败: %v", err)
	}
	file := &index.FileLookup{
		Path:       "data.bin",
		Type:       "file",
		Size:       8,
		MtimeNS:    1765000000123000000,
		MetaHash:   "meta",
		MetaJSON:   `{"type":"file"}`,
		BlocksetID: bs.ID,
	}
	if err := e.db.InsertFileLookup(ctx, file); err != nil {
		t.Fatalf("插入测试文件记录失败: %v", err)
	}
	if err := e.db.InsertFileSetEntry(ctx, fs.ID, file.ID); err != nil {
		t.Fatalf("插入测试版本条目失败: %v", err)
	}
	return fs
}

// assertNoTempFiles 断言 .tmp 目录不存在或为空。
func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, ".tmp"))
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("读取临时目录失败: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("临时目录应清空，实际包含 %d 个条目", len(entries))
	}
}

// listTargetFiles 返回目标目录中的普通文件名（排除 .tmp）。
func listTargetFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目标目录失败: %v", err)
	}
	names := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

func TestRunRewritesWastedVolumesAndKeepsBlockIDs(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	blockA := []byte("aaaa")
	blockB := []byte("bbbb")
	blockC := []byte("cccc")
	blockD := []byte("dddd")

	v1 := env.writeDBlock(t, map[string][]byte{
		core.HashBase64(blockA): blockA,
		core.HashBase64(blockB): blockB,
	}, nil)
	v2 := env.writeDBlock(t, map[string][]byte{
		core.HashBase64(blockC): blockC,
		core.HashBase64(blockD): blockD,
	}, nil)

	// A、C 被版本引用；B、D 是浪费块。
	bs := env.addBlockSet(t, "full-hash", 8, nil,
		v1.blocks[core.HashBase64(blockA)], v2.blocks[core.HashBase64(blockC)])
	env.addVersion(t, "task_20261208_000000.dlist.zip", bs)

	blockAID := v1.blocks[core.HashBase64(blockA)].ID
	blockCID := v2.blocks[core.HashBase64(blockC)].ID

	report, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.RewrittenVolumes != 2 {
		t.Fatalf("RewrittenVolumes = %d，期望 2", report.RewrittenVolumes)
	}
	if report.MovedBlocks != 2 {
		t.Fatalf("MovedBlocks = %d，期望 2", report.MovedBlocks)
	}
	if report.DeletedVolumes != 4 {
		t.Fatalf("DeletedVolumes = %d，期望 4", report.DeletedVolumes)
	}
	if report.NewVolumeBytes <= 0 {
		t.Fatalf("NewVolumeBytes = %d，期望大于 0", report.NewVolumeBytes)
	}
	if report.ReclaimedBytes != report.DeletedVolumeBytes-report.NewVolumeBytes {
		t.Fatalf("ReclaimedBytes = %d，与删除/新增字节不一致", report.ReclaimedBytes)
	}

	// 旧卷记录与文件都应删除。
	for _, old := range []*index.RemoteVolume{v1.blockVol, v1.indexVol, v2.blockVol, v2.indexVol} {
		if _, err := env.db.GetVolume(ctx, old.ID); !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("旧卷记录 %s 仍存在，err = %v", old.Name, err)
		}
		if _, err := os.Stat(volume.Path(env.dir, old.Name)); !os.IsNotExist(err) {
			t.Fatalf("旧卷文件 %s 仍存在，err = %v", old.Name, err)
		}
	}
	if _, err := env.db.GetBlock(ctx, v1.blocks[core.HashBase64(blockB)].ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("死亡块 B 仍存在，err = %v", err)
	}
	if _, err := env.db.GetBlock(ctx, v2.blocks[core.HashBase64(blockD)].ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("死亡块 D 仍存在，err = %v", err)
	}

	// 存活块 ID 不变、volume_id 指向新卷，且新卷能读回原始内容。
	for hash, wantID := range map[string]int64{
		core.HashBase64(blockA): blockAID,
		core.HashBase64(blockC): blockCID,
	} {
		block, err := env.db.GetBlock(ctx, wantID)
		if err != nil {
			t.Fatalf("读取存活块 %s 失败: %v", hash, err)
		}
		if block.Hash != hash {
			t.Fatalf("块 %d 哈希 = %s，期望 %s", wantID, block.Hash, hash)
		}
		newVol, err := env.db.GetVolume(ctx, block.VolumeID)
		if err != nil {
			t.Fatalf("读取块 %s 的新卷失败: %v", hash, err)
		}
		data, err := compactReadVolumeBlock(t, env.dir, newVol.Name, hash)
		if err != nil {
			t.Fatalf("从新卷读取块 %s 失败: %v", hash, err)
		}
		if string(data) != map[string]string{
			core.HashBase64(blockA): string(blockA),
			core.HashBase64(blockC): string(blockC),
		}[hash] {
			t.Fatalf("新卷中块 %s 内容不匹配: %q", hash, data)
		}
		links, err := env.db.ListIndexBlockLinksByBlockVolume(ctx, newVol.ID)
		if err != nil || len(links) != 1 {
			t.Fatalf("新卷 %s 的索引关联 = %v, %v；期望 1 条", newVol.Name, links, err)
		}
		indexVol, err := env.db.GetVolume(ctx, links[0].IndexVolumeID)
		if err != nil {
			t.Fatalf("读取新索引卷失败: %v", err)
		}
		dindex, err := volume.ReadIndexVolume(volume.Path(env.dir, indexVol.Name))
		if err != nil {
			t.Fatalf("读取新索引卷失败: %v", err)
		}
		if dindex.Volume.Volume != newVol.Name {
			t.Fatalf("新索引卷映射 %s，期望 %s", dindex.Volume.Volume, newVol.Name)
		}
	}

	// 旧版本的 blockset 仍按原 block ID 解析。
	entries, err := env.db.ListBlockSetEntries(ctx, bs.ID)
	if err != nil {
		t.Fatalf("ListBlockSetEntries: %v", err)
	}
	if len(entries) != 2 || entries[0].BlockID != blockAID || entries[1].BlockID != blockCID {
		t.Fatalf("blocksetentry = %+v，期望块 ID [%d %d]", entries, blockAID, blockCID)
	}

	// 第二次运行没有可回收空间，幂等。
	blockCount := len(listTargetFiles(t, env.dir))
	again, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now)
	if err != nil {
		t.Fatalf("第二次 Run: %v", err)
	}
	if again.RewrittenVolumes != 0 || again.DeletedVolumes != 0 || again.MovedBlocks != 0 {
		t.Fatalf("第二次 Run 不应有动作，实际 %+v", again)
	}
	if got := len(listTargetFiles(t, env.dir)); got != blockCount {
		t.Fatalf("第二次 Run 后文件数 = %d，期望 %d", got, blockCount)
	}
	assertNoTempFiles(t, env.dir)
}

func TestRunDeletesEmptyVolume(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	blockX := []byte("xxxx")
	empty := env.writeDBlock(t, map[string][]byte{core.HashBase64(blockX): blockX}, nil)
	blockLive := []byte("yyyy")
	live := env.writeDBlock(t, map[string][]byte{core.HashBase64(blockLive): blockLive}, nil)
	env.addBlockSet(t, "live-full", 4, nil, live.blocks[core.HashBase64(blockLive)])

	// 该卷在 deletedblock 中的历史记录也应随卷清理。
	if err := env.db.InsertDeletedBlockIgnore(ctx, &index.DeletedBlock{
		Hash: "history", Size: 4, VolumeID: empty.blockVol.ID,
	}); err != nil {
		t.Fatalf("插入测试 deletedblock 失败: %v", err)
	}

	report, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.RewrittenVolumes != 0 {
		t.Fatalf("RewrittenVolumes = %d，期望 0（空卷只删除）", report.RewrittenVolumes)
	}
	if report.DeletedVolumes != 2 || report.MovedBlocks != 0 {
		t.Fatalf("Report = %+v，期望删除 2 个旧卷、迁移 0 块", report)
	}
	if _, err := env.db.GetVolume(ctx, empty.blockVol.ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("空卷记录仍存在，err = %v", err)
	}
	if _, err := env.db.GetBlock(ctx, empty.blocks[core.HashBase64(blockX)].ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("空卷块记录仍存在，err = %v", err)
	}
	if kept, err := env.db.DeleteDeletedBlocksByVolume(ctx, empty.blockVol.ID); err != nil {
		t.Fatalf("清理 deletedblock: %v", err)
	} else if kept != 0 {
		t.Fatalf("deletedblock 记录仍存在 %d 条", kept)
	}
	for _, name := range []string{empty.blockVol.Name, empty.indexVol.Name} {
		if _, err := os.Stat(volume.Path(env.dir, name)); !os.IsNotExist(err) {
			t.Fatalf("空卷文件 %s 仍存在，err = %v", name, err)
		}
	}
	// 无浪费的卷不受影响。
	if _, err := env.db.GetVolume(ctx, live.blockVol.ID); err != nil {
		t.Fatalf("存活卷不应被删除: %v", err)
	}
	assertNoTempFiles(t, env.dir)
}

func TestRunPreservesBlockListEntries(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.task.Blocksize = 64
	env.task.DblockSize = 4096

	blockA := make([]byte, 64)
	blockB := make([]byte, 64)
	for i := range blockA {
		blockA[i] = 'a'
		blockB[i] = 'b'
	}
	listData := append(rawHash(blockA), rawHash(blockB)...)
	listHash := core.HashBase64(listData)

	dead := []byte("dead")
	v1 := env.writeDBlock(t, map[string][]byte{
		core.HashBase64(blockA): blockA,
		core.HashBase64(blockB): blockB,
		listHash:                listData,
		core.HashBase64(dead):   dead,
	}, map[string][]byte{listHash: listData})
	v2 := env.writeDBlock(t, map[string][]byte{core.HashBase64([]byte("gone")): []byte("gone")}, nil)

	bs := env.addBlockSet(t, "multi-block-full", 128, []string{listHash},
		v1.blocks[core.HashBase64(blockA)], v1.blocks[core.HashBase64(blockB)])
	env.addVersion(t, "task_20261208_000000.dlist.zip", bs)

	report, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.RewrittenVolumes != 1 || report.DeletedVolumes != 4 {
		t.Fatalf("Report = %+v，期望重写 1 个卷、删除 4 个旧卷", report)
	}

	listBlock, err := env.db.FindBlock(ctx, listHash, int64(len(listData)))
	if err != nil {
		t.Fatalf("blocklist 块记录不存在: %v", err)
	}
	newVol, err := env.db.GetVolume(ctx, listBlock.VolumeID)
	if err != nil {
		t.Fatalf("读取 blocklist 块的新卷失败: %v", err)
	}
	data, err := compactReadVolumeBlock(t, env.dir, newVol.Name, listHash)
	if err != nil {
		t.Fatalf("从新卷读取 blocklist 块失败: %v", err)
	}
	if string(data) != string(listData) {
		t.Fatalf("blocklist 块内容不匹配")
	}

	links, err := env.db.ListIndexBlockLinksByBlockVolume(ctx, newVol.ID)
	if err != nil || len(links) != 1 {
		t.Fatalf("新卷索引关联 = %v, %v；期望 1 条", links, err)
	}
	indexVol, err := env.db.GetVolume(ctx, links[0].IndexVolumeID)
	if err != nil {
		t.Fatalf("读取新索引卷失败: %v", err)
	}
	dindex, err := volume.ReadIndexVolume(volume.Path(env.dir, indexVol.Name))
	if err != nil {
		t.Fatalf("读取新索引卷失败: %v", err)
	}
	if string(dindex.Lists[listHash]) != string(listData) {
		t.Fatalf("新 dindex 缺少/损坏 list/%s 条目", listHash)
	}
	if _, err := env.db.GetVolume(ctx, v2.blockVol.ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("空卷记录仍存在，err = %v", err)
	}
	assertNoTempFiles(t, env.dir)
}

func TestRunFailureBeforeCommitKeepsOldVolumes(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	v1 := env.writeDBlock(t, map[string][]byte{
		core.HashBase64([]byte("aaaa")): []byte("aaaa"),
		core.HashBase64([]byte("bbbb")): []byte("bbbb"),
	}, nil)
	env.writeDBlock(t, map[string][]byte{
		core.HashBase64([]byte("cccc")): []byte("cccc"),
		core.HashBase64([]byte("dddd")): []byte("dddd"),
	}, nil)
	env.addBlockSet(t, "full", 4, nil, v1.blocks[core.HashBase64([]byte("aaaa"))])

	before, err := env.db.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatalf("读取卷列表失败: %v", err)
	}
	originalIDs := make(map[int64]int64)
	for _, block := range mustListBlocks(t, env.db) {
		originalIDs[block.ID] = block.VolumeID
	}
	originalFiles := listTargetFiles(t, env.dir)

	compactTestHook = func(stage, volumeName string) error {
		if stage == "before-commit" {
			return errors.New("注入的提交失败")
		}
		return nil
	}
	t.Cleanup(func() { compactTestHook = nil })

	if _, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now); err == nil ||
		!strings.Contains(err.Error(), "注入的提交失败") {
		t.Fatalf("期望注入错误，实际 %v", err)
	}

	// 旧卷记录、块归属与文件都保持不变。
	after, err := env.db.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatalf("读取卷列表失败: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("块卷数量 = %d，期望 %d", len(after), len(before))
	}
	for _, block := range mustListBlocks(t, env.db) {
		if got := originalIDs[block.ID]; got != block.VolumeID {
			t.Fatalf("块 %d 的 volume_id = %d，期望 %d", block.ID, block.VolumeID, got)
		}
	}
	if got, want := listTargetFiles(t, env.dir), originalFiles; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("目标目录文件 = %v，期望 %v", got, want)
	}
	assertNoTempFiles(t, env.dir)
}

func TestRunCorruptDBlockReturnsErrorAndKeepsIndex(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	blockA := []byte("aaaa")
	v1 := env.writeDBlock(t, map[string][]byte{
		core.HashBase64(blockA):         blockA,
		core.HashBase64([]byte("bbbb")): []byte("bbbb"),
	}, nil)
	env.writeDBlock(t, map[string][]byte{core.HashBase64([]byte("cccc")): []byte("cccc")}, nil)
	env.addBlockSet(t, "full", 4, nil, v1.blocks[core.HashBase64(blockA)])

	// 破坏旧 dblock，模拟磁盘损坏。
	if err := os.WriteFile(volume.Path(env.dir, v1.blockVol.Name), []byte("not a zip"), 0o644); err != nil {
		t.Fatalf("破坏测试卷失败: %v", err)
	}

	if _, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now); err == nil {
		t.Fatal("损坏的数据卷应返回错误")
	}
	if _, err := env.db.GetVolume(ctx, v1.blockVol.ID); err != nil {
		t.Fatalf("旧卷记录应保留: %v", err)
	}
	block, err := env.db.GetBlock(ctx, v1.blocks[core.HashBase64(blockA)].ID)
	if err != nil {
		t.Fatalf("旧块记录应保留: %v", err)
	}
	if block.VolumeID != v1.blockVol.ID {
		t.Fatalf("块 volume_id = %d，期望 %d", block.VolumeID, v1.blockVol.ID)
	}
	assertNoTempFiles(t, env.dir)
}

func TestRunNoWasteDoesNothing(t *testing.T) {
	env := newTestEnv(t)
	block := []byte("aaaa")
	v1 := env.writeDBlock(t, map[string][]byte{core.HashBase64(block): block}, nil)
	env.addBlockSet(t, "full", 4, nil, v1.blocks[core.HashBase64(block)])

	before := listTargetFiles(t, env.dir)
	report, err := Run(context.Background(), env.db, env.task, env.dir, nil, time.Now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.RewrittenVolumes != 0 || report.DeletedVolumes != 0 {
		t.Fatalf("无浪费时不应触发 compact，实际 %+v", report)
	}
	if got := listTargetFiles(t, env.dir); strings.Join(got, ",") != strings.Join(before, ",") {
		t.Fatalf("目标目录文件 = %v，期望 %v", got, before)
	}
}

// rawHash 返回 SHA256 的原始 32 字节。
func rawHash(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

func mustListBlocks(t *testing.T, db *index.DB) []index.Block {
	t.Helper()
	blocks, err := db.ListAllBlocks(context.Background())
	if err != nil {
		t.Fatalf("ListAllBlocks: %v", err)
	}
	return blocks
}

// compactCompressibleBlocks 生成 n 个 64 字节、低熵但互不相同的块。
func compactCompressibleBlocks(prefix byte, n int) (map[string][]byte, []string) {
	contents := make(map[string][]byte, n)
	hashes := make([]string, 0, n)
	for i := 0; i < n; i++ {
		data := make([]byte, 64)
		data[0] = prefix
		data[1] = byte(i)
		data[2] = byte(i >> 8)
		hash := core.HashBase64(data)
		contents[hash] = data
		hashes = append(hashes, hash)
	}
	return contents, hashes
}

// TestRunStreamsCompressibleVolumes 大、高压缩比卷重写后全部存活块仍可读，
// 死亡块被删除；覆盖逐块读取→写入的流式路径。
func TestRunStreamsCompressibleVolumes(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	blocks1, hashes1 := compactCompressibleBlocks(1, 1000)
	blocks2, hashes2 := compactCompressibleBlocks(2, 1000)
	v1 := env.writeDBlock(t, blocks1, nil)
	v2 := env.writeDBlock(t, blocks2, nil)

	// 每卷只引用前 500 块，其余为浪费空间。
	var refs []*index.Block
	for _, hash := range hashes1[:500] {
		refs = append(refs, v1.blocks[hash])
	}
	for _, hash := range hashes2[:500] {
		refs = append(refs, v2.blocks[hash])
	}
	bs := env.addBlockSet(t, "compressible", int64(64*len(refs)), nil, refs...)
	env.addVersion(t, "task_20261208_000000.dlist.zip", bs)

	report, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.RewrittenVolumes != 2 {
		t.Fatalf("RewrittenVolumes = %d，期望 2", report.RewrittenVolumes)
	}
	if report.MovedBlocks != int64(len(refs)) {
		t.Fatalf("MovedBlocks = %d，期望 %d", report.MovedBlocks, len(refs))
	}

	reader, err := volume.NewBlockReader(env.dir)
	if err != nil {
		t.Fatalf("创建块读取器失败: %v", err)
	}
	defer func() { _ = reader.Close() }()

	for i := 0; i < 10; i++ {
		hash := hashes1[i]
		block, err := env.db.FindBlock(ctx, hash, 64)
		if err != nil {
			t.Fatalf("读取块 %s 记录失败: %v", hash, err)
		}
		vol, err := env.db.GetVolume(ctx, block.VolumeID)
		if err != nil {
			t.Fatalf("读取块 %s 的新卷失败: %v", hash, err)
		}
		data, err := reader.ReadBlock(vol.Name, hash)
		if err != nil {
			t.Fatalf("读取新卷中的块 %s 失败: %v", hash, err)
		}
		if !bytes.Equal(data, blocks1[hash]) {
			t.Fatalf("块 %s 内容不一致", hash)
		}
	}

	dead := hashes1[len(hashes1)-1]
	if _, err := env.db.FindBlock(ctx, dead, 64); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("死亡块 %s 应已删除，err = %v", dead, err)
	}
}

// smallVolumeFixture 是一组“一卷一块”的小卷样本，块的原始大小 64 字节，
// 远小于测试任务的 dblockSize/10（409 字节）。
type smallVolumeFixture struct {
	volumes  []*createdVolume
	hashes   []string
	contents map[string][]byte
	blocks   []*index.Block
}

func newSmallVolumeFixture(t *testing.T, env *testEnv, n int) *smallVolumeFixture {
	t.Helper()
	fx := &smallVolumeFixture{
		volumes:  make([]*createdVolume, 0, n),
		hashes:   make([]string, 0, n),
		contents: make(map[string][]byte, n),
		blocks:   make([]*index.Block, 0, n),
	}
	for i := 0; i < n; i++ {
		data := make([]byte, 64)
		data[0] = 7
		data[1] = byte(i)
		data[2] = byte(i >> 8)
		hash := core.HashBase64(data)
		fx.contents[hash] = data
		fx.hashes = append(fx.hashes, hash)
		vol := env.writeDBlock(t, map[string][]byte{hash: data}, nil)
		fx.volumes = append(fx.volumes, vol)
		fx.blocks = append(fx.blocks, vol.blocks[hash])
	}
	return fx
}

// listVolumeFiles 返回目标目录下全部普通文件的相对路径（含 dblock/、
// dindex/ 等子目录），用于核对失败/取消后没有新增或残留卷文件。
func listVolumeFiles(t *testing.T, dir string) []string {
	t.Helper()
	names := make([]string, 0)
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		names = append(names, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("遍历目标目录失败: %v", err)
	}
	sort.Strings(names)
	return names
}

// snapshotBlockVolumes 记录所有块的 volume_id，用于断言回滚后索引未变。
func snapshotBlockVolumes(t *testing.T, env *testEnv) map[int64]int64 {
	t.Helper()
	snapshot := make(map[int64]int64)
	for _, block := range mustListBlocks(t, env.db) {
		snapshot[block.ID] = block.VolumeID
	}
	return snapshot
}

func assertRollbackUnchanged(t *testing.T, env *testEnv, fx *smallVolumeFixture,
	before map[int64]int64, filesBefore []string) {
	t.Helper()
	ctx := context.Background()
	after := snapshotBlockVolumes(t, env)
	if len(after) != len(before) {
		t.Fatalf("块数量 = %d，期望 %d", len(after), len(before))
	}
	for id, volumeID := range before {
		if after[id] != volumeID {
			t.Fatalf("块 %d 的 volume_id = %d，回滚后期望 %d", id, after[id], volumeID)
		}
	}
	for _, vol := range fx.volumes {
		for _, old := range []*index.RemoteVolume{vol.blockVol, vol.indexVol} {
			if _, err := env.db.GetVolume(ctx, old.ID); err != nil {
				t.Fatalf("旧卷记录 %s 应保留，err = %v", old.Name, err)
			}
		}
	}
	if got := listVolumeFiles(t, env.dir); strings.Join(got, ",") != strings.Join(filesBefore, ",") {
		t.Fatalf("回滚后卷文件 = %v，期望 %v", got, filesBefore)
	}
	assertNoTempFiles(t, env.dir)
}

// TestRunMergesSmallVolumes 构造超过阈值的小卷，验证合并后卷数显著减少、
// 块 ID 与 blocklisthash 引用仍可解析，且 dindex 的 list 条目完整。
func TestRunMergesSmallVolumes(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	fx := newSmallVolumeFixture(t, env, smallVolumeMinCount+10)
	// 额外放一个 blocklist 块，验证合并后仍能按哈希解析到新卷。
	listData := append(rawHash(fx.contents[fx.hashes[0]]), rawHash(fx.contents[fx.hashes[1]])...)
	listHash := core.HashBase64(listData)
	listVol := env.writeDBlock(t, map[string][]byte{listHash: listData}, nil)
	fx.contents[listHash] = listData
	fx.hashes = append(fx.hashes, listHash)
	fx.blocks = append(fx.blocks, listVol.blocks[listHash])

	bs := env.addBlockSet(t, "small-volumes-full", 64*int64(len(fx.blocks)),
		[]string{listHash}, fx.blocks[:len(fx.blocks)-1]...)
	env.addVersion(t, "task_20261208_000000.dlist.zip", bs)

	report, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.RewrittenVolumes != len(fx.hashes) {
		t.Fatalf("RewrittenVolumes = %d，期望 %d", report.RewrittenVolumes, len(fx.hashes))
	}
	if report.MovedBlocks != int64(len(fx.hashes)) {
		t.Fatalf("MovedBlocks = %d，期望 %d", report.MovedBlocks, len(fx.hashes))
	}
	if want := 2 * len(fx.hashes); report.DeletedVolumes != want {
		t.Fatalf("DeletedVolumes = %d，期望 %d", report.DeletedVolumes, want)
	}
	if report.NewVolumeBytes <= 0 || report.ReclaimedBytes != report.DeletedVolumeBytes-report.NewVolumeBytes {
		t.Fatalf("字节统计不一致: %+v", report)
	}

	newVols, err := env.db.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatalf("读取合并后的数据卷失败: %v", err)
	}
	if len(newVols) >= len(fx.hashes)/4 {
		t.Fatalf("合并后数据卷数量 = %d，期望显著少于 %d", len(newVols), len(fx.hashes))
	}
	for _, vol := range fx.volumes {
		for _, old := range []*index.RemoteVolume{vol.blockVol, vol.indexVol} {
			if _, err := env.db.GetVolume(ctx, old.ID); !errors.Is(err, index.ErrNotFound) {
				t.Fatalf("旧卷记录 %s 应删除，err = %v", old.Name, err)
			}
		}
	}
	if _, err := env.db.GetVolume(ctx, listVol.blockVol.ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("旧 blocklist 数据卷应删除，err = %v", err)
	}
	if _, err := env.db.GetVolume(ctx, listVol.indexVol.ID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("旧 blocklist 索引卷应删除，err = %v", err)
	}

	// 块 ID 不变、volume_id 指向新卷，且每个块都能按原哈希读回。
	reader, err := volume.NewBlockReader(env.dir)
	if err != nil {
		t.Fatalf("创建块读取器失败: %v", err)
	}
	defer func() { _ = reader.Close() }()
	for i, hash := range fx.hashes {
		got, err := env.db.GetBlock(ctx, fx.blocks[i].ID)
		if err != nil {
			t.Fatalf("读取块 %s 失败: %v", hash, err)
		}
		if got.Hash != hash || got.Size != int64(len(fx.contents[hash])) {
			t.Fatalf("块 %d = %+v，期望哈希 %s 大小 %d", got.ID, got, hash, len(fx.contents[hash]))
		}
		newVol, err := env.db.GetVolume(ctx, got.VolumeID)
		if err != nil {
			t.Fatalf("读取块 %s 的新卷失败: %v", hash, err)
		}
		data, err := reader.ReadBlock(newVol.Name, hash)
		if err != nil {
			t.Fatalf("从新卷读取块 %s 失败: %v", hash, err)
		}
		if !bytes.Equal(data, fx.contents[hash]) {
			t.Fatalf("块 %s 内容不一致", hash)
		}
		links, err := env.db.ListIndexBlockLinksByBlockVolume(ctx, newVol.ID)
		if err != nil || len(links) != 1 {
			t.Fatalf("新卷 %s 的索引关联 = %v, %v；期望 1 条", newVol.Name, links, err)
		}
	}

	// blocklisthash 仍解析到块记录，且新 dindex 保留了 list/<hash> 条目。
	listHashes, err := env.db.ListBlockListHashes(ctx, bs.ID)
	if err != nil || len(listHashes) != 1 || listHashes[0].Hash != listHash {
		t.Fatalf("blocklisthash = %v, %v；期望引用 %s", listHashes, err, listHash)
	}
	listBlock, err := env.db.FindBlock(ctx, listHash, int64(len(listData)))
	if err != nil {
		t.Fatalf("blocklist 块记录不存在: %v", err)
	}
	listNewVol, err := env.db.GetVolume(ctx, listBlock.VolumeID)
	if err != nil {
		t.Fatalf("读取 blocklist 块的新卷失败: %v", err)
	}
	links, err := env.db.ListIndexBlockLinksByBlockVolume(ctx, listNewVol.ID)
	if err != nil || len(links) != 1 {
		t.Fatalf("blocklist 新卷索引关联 = %v, %v", links, err)
	}
	indexVol, err := env.db.GetVolume(ctx, links[0].IndexVolumeID)
	if err != nil {
		t.Fatalf("读取新索引卷失败: %v", err)
	}
	dindex, err := volume.ReadIndexVolume(volume.Path(env.dir, indexVol.Name))
	if err != nil {
		t.Fatalf("读取新索引卷失败: %v", err)
	}
	if string(dindex.Lists[listHash]) != string(listData) {
		t.Fatalf("新 dindex 缺少/损坏 list/%s 条目", listHash)
	}

	entries, err := env.db.ListBlockSetEntries(ctx, bs.ID)
	if err != nil || len(entries) != len(fx.hashes)-1 {
		t.Fatalf("blocksetentry 数量 = %d, %v；期望 %d", len(entries), err, len(fx.hashes)-1)
	}
	for i, entry := range entries {
		if entry.BlockID != fx.blocks[i].ID {
			t.Fatalf("第 %d 个 blocksetentry 的块 ID = %d，期望 %d", i, entry.BlockID, fx.blocks[i].ID)
		}
	}

	// 合并后的卷不再是小卷，第二次 Run 幂等。
	again, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now)
	if err != nil {
		t.Fatalf("第二次 Run: %v", err)
	}
	if again.RewrittenVolumes != 0 || again.DeletedVolumes != 0 || again.MovedBlocks != 0 {
		t.Fatalf("第二次 Run 不应有动作，实际 %+v", again)
	}
	assertNoTempFiles(t, env.dir)
}

// TestRunWasteTriggerTakesPriorityOverMerge 验证同一次 Run 不混用两条路径：
// 常规浪费触发成立时，即使小卷数量已达阈值，也只走逐卷重写。
func TestRunWasteTriggerTakesPriorityOverMerge(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	fx := newSmallVolumeFixture(t, env, smallVolumeMinCount)
	smallBS := env.addBlockSet(t, "small-full", 64*int64(len(fx.blocks)), nil, fx.blocks...)
	env.addVersion(t, "task_20261208_000000.dlist.zip", smallBS)

	// 两个各含 100 个死亡块、1 个存活块的卷：总浪费比例远超 25%。
	var wasteRefs []*index.Block
	for i := 0; i < 2; i++ {
		blocks, hashes := compactCompressibleBlocks(byte(8+i), 101)
		vol := env.writeDBlock(t, blocks, nil)
		wasteRefs = append(wasteRefs, vol.blocks[hashes[0]])
	}
	wasteBS := env.addBlockSet(t, "waste-full", 64, nil, wasteRefs...)
	env.addVersion(t, "task_20261208_000001.dlist.zip", wasteBS)

	report, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.RewrittenVolumes != 2 || report.MovedBlocks != 2 || report.DeletedVolumes != 4 {
		t.Fatalf("应只走常规重写路径，实际 %+v", report)
	}
	// 小卷未被合并：卷记录、块归属与文件内容都保持原样。
	for i, vol := range fx.volumes {
		if _, err := env.db.GetVolume(ctx, vol.blockVol.ID); err != nil {
			t.Fatalf("小卷 %s 不应被合并，err = %v", vol.blockVol.Name, err)
		}
		block, err := env.db.GetBlock(ctx, fx.blocks[i].ID)
		if err != nil {
			t.Fatalf("读取小卷块 %d 失败: %v", fx.blocks[i].ID, err)
		}
		if block.VolumeID != vol.blockVol.ID {
			t.Fatalf("小卷块 %d 归属卷 = %d，期望 %d", block.ID, block.VolumeID, vol.blockVol.ID)
		}
		data, err := compactReadVolumeBlock(t, env.dir, vol.blockVol.Name, fx.hashes[i])
		if err != nil || string(data) != string(fx.contents[fx.hashes[i]]) {
			t.Fatalf("小卷块 %s 内容变化: %q, %v", fx.hashes[i], data, err)
		}
	}
	assertNoTempFiles(t, env.dir)
}

func TestRunMergeCancelRollsBack(t *testing.T) {
	env := newTestEnv(t)
	fx := newSmallVolumeFixture(t, env, smallVolumeMinCount)
	bs := env.addBlockSet(t, "small-full", 64*int64(len(fx.blocks)), nil, fx.blocks...)
	env.addVersion(t, "task_20261208_000000.dlist.zip", bs)

	before := snapshotBlockVolumes(t, env)
	filesBefore := listVolumeFiles(t, env.dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	compactTestHook = func(stage, volumeName string) error {
		if stage == "after-write" {
			cancel()
		}
		return nil
	}
	t.Cleanup(func() { compactTestHook = nil })

	if _, err := Run(ctx, env.db, env.task, env.dir, nil, time.Now); !errors.Is(err, context.Canceled) {
		t.Fatalf("期望取消错误，实际 %v", err)
	}
	assertRollbackUnchanged(t, env, fx, before, filesBefore)
}

func TestRunMergeFailureBeforeCommitKeepsOldVolumes(t *testing.T) {
	env := newTestEnv(t)
	fx := newSmallVolumeFixture(t, env, smallVolumeMinCount+1)
	bs := env.addBlockSet(t, "small-full", 64*int64(len(fx.blocks)), nil, fx.blocks...)
	env.addVersion(t, "task_20261208_000000.dlist.zip", bs)

	before := snapshotBlockVolumes(t, env)
	filesBefore := listVolumeFiles(t, env.dir)
	compactTestHook = func(stage, volumeName string) error {
		if stage == "before-commit" {
			return errors.New("注入的合并提交失败")
		}
		return nil
	}
	t.Cleanup(func() { compactTestHook = nil })

	if _, err := Run(context.Background(), env.db, env.task, env.dir, nil, time.Now); err == nil ||
		!strings.Contains(err.Error(), "注入的合并提交失败") {
		t.Fatalf("期望注入错误，实际 %v", err)
	}
	assertRollbackUnchanged(t, env, fx, before, filesBefore)
}
