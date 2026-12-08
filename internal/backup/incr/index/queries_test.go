package index

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestConfigCRUD(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	if _, err := d.GetConfig(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("读取不存在的配置错误 = %v，期望 ErrNotFound", err)
	} else if !strings.Contains(err.Error(), "配置项") {
		t.Fatalf("错误信息缺少中文上下文: %v", err)
	}

	if err := d.SetConfig(ctx, "format_version", "1"); err != nil {
		t.Fatalf("写入配置失败: %v", err)
	}
	value, err := d.GetConfig(ctx, "format_version")
	if err != nil {
		t.Fatalf("读取配置失败: %v", err)
	}
	if value != "1" {
		t.Fatalf("format_version = %q，期望 1", value)
	}

	if err := d.SetConfig(ctx, "format_version", "2"); err != nil {
		t.Fatalf("更新配置失败: %v", err)
	}
	value, err = d.GetConfig(ctx, "format_version")
	if err != nil {
		t.Fatalf("更新后读取配置失败: %v", err)
	}
	if value != "2" {
		t.Fatalf("format_version = %q，期望 2", value)
	}

	if err := d.SetConfig(ctx, "hash_algorithm", "SHA256"); err != nil {
		t.Fatalf("写入配置失败: %v", err)
	}
	values, err := d.GetConfigMap(ctx)
	if err != nil {
		t.Fatalf("读取配置表失败: %v", err)
	}
	if len(values) != 2 || values["format_version"] != "2" || values["hash_algorithm"] != "SHA256" {
		t.Fatalf("配置表内容 = %v", values)
	}
}

func TestVolumeCRUD(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	blocks := insertTestVolume(t, d, "dblock-1.zip", "blocks")
	index := insertTestVolume(t, d, "dindex-1.zip", "index")
	files := insertTestVolume(t, d, "dlist-1.zip", "files")

	if blocks.ID == 0 || index.ID == 0 || files.ID == 0 {
		t.Fatal("插入卷未回填 ID")
	}
	if index.ID <= blocks.ID {
		t.Fatalf("卷 ID 未按插入顺序递增: blocks=%d index=%d", blocks.ID, index.ID)
	}

	got, err := d.GetVolume(ctx, blocks.ID)
	if err != nil {
		t.Fatalf("按 ID 读取卷失败: %v", err)
	}
	if got.Name != blocks.Name || got.Type != "blocks" || got.State != "uploaded" ||
		got.Hash != blocks.Hash || got.Size != blocks.Size || got.CreatedAt != blocks.CreatedAt {
		t.Fatalf("读取的卷与写入不一致: %+v", got)
	}

	byName, err := d.GetVolumeByName(ctx, "dindex-1.zip")
	if err != nil {
		t.Fatalf("按名称读取卷失败: %v", err)
	}
	if byName.ID != index.ID {
		t.Fatalf("按名称读取的卷 ID = %d，期望 %d", byName.ID, index.ID)
	}

	all, err := d.ListVolumes(ctx, "")
	if err != nil {
		t.Fatalf("读取全部卷失败: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("卷数量 = %d，期望 3", len(all))
	}
	onlyBlocks, err := d.ListVolumes(ctx, "blocks")
	if err != nil {
		t.Fatalf("按类型读取卷失败: %v", err)
	}
	if len(onlyBlocks) != 1 || onlyBlocks[0].Name != "dblock-1.zip" {
		t.Fatalf("blocks 类型卷 = %+v", onlyBlocks)
	}

	for _, state := range []string{"temporary", "uploaded", "deleting", "deleted", "missing"} {
		if err := d.UpdateVolumeState(ctx, files.ID, state); err != nil {
			t.Fatalf("更新卷状态为 %q 失败: %v", state, err)
		}
		got, err := d.GetVolume(ctx, files.ID)
		if err != nil {
			t.Fatalf("读取更新后的卷失败: %v", err)
		}
		if got.State != state {
			t.Fatalf("卷状态 = %q，期望 %q", got.State, state)
		}
	}

	if err := d.InsertVolume(ctx, &RemoteVolume{
		Name: "dblock-1.zip", Type: "blocks", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z",
	}); err == nil {
		t.Fatal("重复卷名应触发唯一约束")
	}

	if err := d.InsertVolume(ctx, &RemoteVolume{
		Name: "bad.zip", Type: "archive", State: "uploaded", CreatedAt: "2026-12-08T00:00:00Z",
	}); err == nil {
		t.Fatal("非法卷类型应触发 CHECK 约束")
	}

	if err := d.DeleteVolume(ctx, files.ID); err != nil {
		t.Fatalf("删除卷失败: %v", err)
	}
	if _, err := d.GetVolume(ctx, files.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后读取卷错误 = %v，期望 ErrNotFound", err)
	}
	if err := d.DeleteVolume(ctx, files.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除卷错误 = %v，期望 ErrNotFound", err)
	}
}

func TestVolumeNotFound(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	if _, err := d.GetVolume(ctx, 42); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetVolume 错误 = %v，期望 ErrNotFound", err)
	}
	if _, err := d.GetVolumeByName(ctx, "nope.zip"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetVolumeByName 错误 = %v，期望 ErrNotFound", err)
	}
	if err := d.UpdateVolumeState(ctx, 42, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateVolumeState 错误 = %v，期望 ErrNotFound", err)
	}
}

func TestFileSetCRUDAndOrdering(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volume := insertTestVolume(t, d, "dlist-1.zip", "files")
	first := insertTestFileSet(t, d, volume.ID, "2026-12-08T01:00:00Z")
	second := &FileSet{
		VolumeID:  volume.ID,
		Timestamp: "2026-12-08T02:00:00Z",
		FileCount: 3,
		TotalSize: 300,
		IsFull:    false,
		SourceOS:  "linux",
	}
	if err := d.InsertFileSet(ctx, second); err != nil {
		t.Fatalf("插入版本失败: %v", err)
	}
	// 同 timestamp 时以 id DESC 决定先后，模拟同一秒内多次运行。
	third := insertTestFileSet(t, d, volume.ID, "2026-12-08T02:00:00Z")

	latest, err := d.LatestFileSet(ctx)
	if err != nil {
		t.Fatalf("读取最新版本失败: %v", err)
	}
	if latest.ID != third.ID {
		t.Fatalf("最新版本 ID = %d，期望 %d", latest.ID, third.ID)
	}

	list, err := d.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("读取版本列表失败: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("版本数量 = %d，期望 3", len(list))
	}
	wantIDs := []int64{third.ID, second.ID, first.ID}
	for i, want := range wantIDs {
		if list[i].ID != want {
			t.Fatalf("版本列表第 %d 项 = %d，期望 %d", i, list[i].ID, want)
		}
	}

	got, err := d.GetFileSet(ctx, second.ID)
	if err != nil {
		t.Fatalf("读取版本失败: %v", err)
	}
	if got.Timestamp != second.Timestamp || got.FileCount != 3 || got.TotalSize != 300 ||
		got.IsFull || got.SourceOS != "linux" || got.VolumeID != volume.ID {
		t.Fatalf("读取的版本与写入不一致: %+v", got)
	}

	if err := d.DeleteFileSet(ctx, first.ID); err != nil {
		t.Fatalf("删除版本失败: %v", err)
	}
	if _, err := d.GetFileSet(ctx, first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后读取版本错误 = %v，期望 ErrNotFound", err)
	}
	if err := d.DeleteFileSet(ctx, first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除版本错误 = %v，期望 ErrNotFound", err)
	}
}

func TestLatestFileSetEmpty(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.LatestFileSet(context.Background()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("空库 LatestFileSet 错误 = %v，期望 ErrNotFound", err)
	}
}

func TestFileSetDeleteCascadesEntries(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volume := insertTestVolume(t, d, "dlist-1.zip", "files")
	fs := insertTestFileSet(t, d, volume.ID, "2026-12-08T00:00:00Z")
	fileA := insertTestFile(t, d, "a.txt", "file", 0, "meta-a")
	fileB := insertTestFile(t, d, "b.txt", "file", 0, "meta-b")

	if err := d.InsertFileSetEntry(ctx, fs.ID, fileA.ID); err != nil {
		t.Fatalf("写入版本条目失败: %v", err)
	}
	if err := d.InsertFileSetEntry(ctx, fs.ID, fileB.ID); err != nil {
		t.Fatalf("写入版本条目失败: %v", err)
	}
	if err := d.InsertFileSetEntry(ctx, fs.ID, fileA.ID); err == nil {
		t.Fatal("重复版本条目应触发主键约束")
	}

	entries, err := d.ListFileSetEntries(ctx, fs.ID)
	if err != nil {
		t.Fatalf("读取版本条目失败: %v", err)
	}
	if len(entries) != 2 || entries[0].FileID != fileA.ID || entries[1].FileID != fileB.ID {
		t.Fatalf("版本条目 = %+v", entries)
	}

	if err := d.DeleteFileSet(ctx, fs.ID); err != nil {
		t.Fatalf("删除版本失败: %v", err)
	}
	entries, err = d.ListFileSetEntries(ctx, fs.ID)
	if err != nil {
		t.Fatalf("删除版本后读取条目失败: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("filesetentry 未级联删除: %+v", entries)
	}
	// 级联只删关联，文件记录本身应保留。
	if _, err := d.FindFileLookup(ctx, "a.txt", "file", 0, "meta-a"); err != nil {
		t.Fatalf("删除版本不应删除 filelookup: %v", err)
	}
}

func TestDeleteFileSetEntries(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volume := insertTestVolume(t, d, "dlist-1.zip", "files")
	fs := insertTestFileSet(t, d, volume.ID, "2026-12-08T00:00:00Z")
	file := insertTestFile(t, d, "a.txt", "file", 0, "meta-a")
	if err := d.InsertFileSetEntry(ctx, fs.ID, file.ID); err != nil {
		t.Fatalf("写入版本条目失败: %v", err)
	}

	if err := d.DeleteFileSetEntries(ctx, fs.ID); err != nil {
		t.Fatalf("删除版本条目失败: %v", err)
	}
	entries, err := d.ListFileSetEntries(ctx, fs.ID)
	if err != nil {
		t.Fatalf("读取版本条目失败: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("版本条目未删除: %+v", entries)
	}
	if _, err := d.GetFileSet(ctx, fs.ID); err != nil {
		t.Fatalf("删除条目不应删除版本: %v", err)
	}
	if err := d.InsertFileSetEntry(ctx, fs.ID, file.ID); err != nil {
		t.Fatalf("删除后可重新写入条目失败: %v", err)
	}
}

func TestFileLookupNullBlocksetAndUnique(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	dir := &FileLookup{
		Path:     "docs",
		Type:     "dir",
		Size:     0,
		MtimeNS:  1765000000000000000,
		MetaHash: "meta-dir",
		MetaJSON: `{"type":"dir"}`,
	}
	if err := d.InsertFileLookup(ctx, dir); err != nil {
		t.Fatalf("插入目录记录失败: %v", err)
	}
	if dir.ID == 0 {
		t.Fatal("插入文件记录未回填 ID")
	}

	found, err := d.FindFileLookup(ctx, "docs", "dir", 0, "meta-dir")
	if err != nil {
		t.Fatalf("查找 blockset_id 为 NULL 的记录失败: %v", err)
	}
	if found.ID != dir.ID || found.BlocksetID != 0 {
		t.Fatalf("查找到的目录记录 = %+v", found)
	}
	if _, err := d.FindFileLookup(ctx, "docs", "dir", 5, "meta-dir"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blockset 不匹配时错误 = %v，期望 ErrNotFound", err)
	}

	if err := d.InsertFileLookup(ctx, &FileLookup{
		Path: "docs", Type: "dir", MetaHash: "meta-dir", MetaJSON: `{"type":"dir"}`,
	}); err == nil {
		t.Fatal("重复 (path,type,ifnull(blockset),meta_hash) 应触发唯一约束")
	}

	if err := d.InsertFileLookup(ctx, &FileLookup{
		Path: "docs", Type: "dir", Size: 1, MetaHash: "meta-dir", MetaJSON: `{"type":"dir"}`, BlocksetID: 7,
	}); err != nil {
		t.Fatalf("blockset 不同的记录应允许插入: %v", err)
	}
	if _, err := d.FindFileLookup(ctx, "docs", "dir", 7, "meta-dir"); err != nil {
		t.Fatalf("按 blockset=7 查找失败: %v", err)
	}

	// 空文件：size=0、blockset_id 为 NULL，仍可查找。
	empty := &FileLookup{
		Path: "empty.txt", Type: "file", Size: 0, MtimeNS: 1, MetaHash: "meta-empty", MetaJSON: `{}`,
	}
	if err := d.InsertFileLookup(ctx, empty); err != nil {
		t.Fatalf("插入空文件记录失败: %v", err)
	}
	if _, err := d.FindFileLookup(ctx, "empty.txt", "file", 0, "meta-empty"); err != nil {
		t.Fatalf("查找空文件记录失败: %v", err)
	}

	// 符号链接：link_target 原样存取。
	link := &FileLookup{
		Path: "link", Type: "symlink", Size: 5, MtimeNS: 2, MetaHash: "meta-link",
		MetaJSON: `{"type":"symlink"}`, LinkTarget: "docs",
	}
	if err := d.InsertFileLookup(ctx, link); err != nil {
		t.Fatalf("插入符号链接记录失败: %v", err)
	}
	found, err = d.FindFileLookup(ctx, "link", "symlink", 0, "meta-link")
	if err != nil {
		t.Fatalf("查找符号链接记录失败: %v", err)
	}
	if found.LinkTarget != "docs" {
		t.Fatalf("link_target = %q，期望 docs", found.LinkTarget)
	}

	if err := d.InsertFileLookup(ctx, &FileLookup{Path: "x", Type: "socket", MetaHash: "m"}); err == nil {
		t.Fatal("非法文件类型应触发 CHECK 约束")
	}
}

func TestListFileLookupsByFileSet(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volume := insertTestVolume(t, d, "dlist-1.zip", "files")
	fs := insertTestFileSet(t, d, volume.ID, "2026-12-08T00:00:00Z")
	fileB := insertTestFile(t, d, "b.txt", "file", 0, "meta-b")
	fileA := insertTestFile(t, d, "a.txt", "file", 0, "meta-a")
	notInSet := insertTestFile(t, d, "c.txt", "file", 0, "meta-c")

	for _, f := range []*FileLookup{fileB, fileA} {
		if err := d.InsertFileSetEntry(ctx, fs.ID, f.ID); err != nil {
			t.Fatalf("写入版本条目失败: %v", err)
		}
	}

	files, err := d.ListFileLookupsByFileSet(ctx, fs.ID)
	if err != nil {
		t.Fatalf("读取版本文件列表失败: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("版本文件数量 = %d，期望 2", len(files))
	}
	if files[0].ID != fileA.ID || files[1].ID != fileB.ID {
		t.Fatalf("文件列表顺序或内容错误: %+v", files)
	}
	for _, f := range files {
		if f.ID == notInSet.ID {
			t.Fatal("未加入版本的文件不应出现在列表")
		}
	}

	// 不存在的版本返回空列表而不是错误。
	files, err = d.ListFileLookupsByFileSet(ctx, 999)
	if err != nil {
		t.Fatalf("读取不存在版本的文件列表失败: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("不存在版本应返回空列表: %+v", files)
	}
}

func TestDeleteOrphanFileLookups(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	volume := insertTestVolume(t, d, "dlist-1.zip", "files")
	fs := insertTestFileSet(t, d, volume.ID, "2026-12-08T00:00:00Z")
	referenced := insertTestFile(t, d, "kept.txt", "file", 0, "meta-kept")
	insertTestFile(t, d, "orphan-1.txt", "file", 0, "meta-o1")
	insertTestFile(t, d, "orphan-2.txt", "file", 0, "meta-o2")

	if err := d.InsertFileSetEntry(ctx, fs.ID, referenced.ID); err != nil {
		t.Fatalf("写入版本条目失败: %v", err)
	}

	deleted, err := d.DeleteOrphanFileLookups(ctx)
	if err != nil {
		t.Fatalf("删除孤儿文件记录失败: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("删除孤儿数量 = %d，期望 2", deleted)
	}
	if _, err := d.FindFileLookup(ctx, "kept.txt", "file", 0, "meta-kept"); err != nil {
		t.Fatalf("被引用的文件记录被误删: %v", err)
	}
	if _, err := d.FindFileLookup(ctx, "orphan-1.txt", "file", 0, "meta-o1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("孤儿文件记录未删除，错误 = %v", err)
	}
	deleted, err = d.DeleteOrphanFileLookups(ctx)
	if err != nil {
		t.Fatalf("第二次删除孤儿文件记录失败: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("第二次删除孤儿数量 = %d，期望 0", deleted)
	}

	// 删除版本后，原被引用记录变为孤儿。
	if err := d.DeleteFileSet(ctx, fs.ID); err != nil {
		t.Fatalf("删除版本失败: %v", err)
	}
	deleted, err = d.DeleteOrphanFileLookups(ctx)
	if err != nil {
		t.Fatalf("删除版本后清理孤儿失败: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("删除版本后孤儿数量 = %d，期望 1", deleted)
	}
}

func TestDeletedBlockAndIndexBlockLink(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	index1 := insertTestVolume(t, d, "dindex-1.zip", "index")
	index2 := insertTestVolume(t, d, "dindex-2.zip", "index")
	block1 := insertTestVolume(t, d, "dblock-1.zip", "blocks")
	block2 := insertTestVolume(t, d, "dblock-2.zip", "blocks")

	deleted := &DeletedBlock{Hash: "h1", Size: 10, VolumeID: block1.ID}
	if err := d.InsertDeletedBlock(ctx, deleted); err != nil {
		t.Fatalf("写入已删除块失败: %v", err)
	}
	if deleted.ID == 0 {
		t.Fatal("已删除块未回填 ID")
	}
	if err := d.InsertDeletedBlock(ctx, &DeletedBlock{
		Hash: "h1", Size: 10, VolumeID: block1.ID,
	}); err == nil {
		t.Fatal("重复 (hash,size,volume_id) 应触发唯一约束")
	}
	if err := d.InsertDeletedBlock(ctx, &DeletedBlock{
		Hash: "h1", Size: 11, VolumeID: block1.ID,
	}); err != nil {
		t.Fatalf("同 hash 不同 size 的已删除块应允许插入: %v", err)
	}

	if err := d.InsertIndexBlockLink(ctx, index1.ID, block1.ID); err != nil {
		t.Fatalf("写入索引卷关联失败: %v", err)
	}
	if err := d.InsertIndexBlockLink(ctx, index1.ID, block2.ID); err != nil {
		t.Fatalf("写入索引卷关联失败: %v", err)
	}
	if err := d.InsertIndexBlockLink(ctx, index2.ID, block1.ID); err != nil {
		t.Fatalf("写入索引卷关联失败: %v", err)
	}
	if err := d.InsertIndexBlockLink(ctx, index1.ID, block1.ID); err == nil {
		t.Fatal("重复索引卷关联应触发主键约束")
	}

	links, err := d.ListIndexBlockLinks(ctx, index1.ID)
	if err != nil {
		t.Fatalf("读取索引卷关联失败: %v", err)
	}
	if len(links) != 2 || links[0].BlockVolumeID != block1.ID || links[1].BlockVolumeID != block2.ID {
		t.Fatalf("索引卷关联 = %+v", links)
	}
	links, err = d.ListIndexBlockLinks(ctx, index2.ID)
	if err != nil {
		t.Fatalf("读取索引卷关联失败: %v", err)
	}
	if len(links) != 1 || links[0].BlockVolumeID != block1.ID {
		t.Fatalf("索引卷 2 关联 = %+v", links)
	}

	if err := d.InsertIndexBlockLink(ctx, 999, block1.ID); err == nil {
		t.Fatal("关联不存在的索引卷应触发外键约束")
	}
}
