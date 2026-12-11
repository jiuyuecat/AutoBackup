package incr

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
)

func TestPipelineFileLevelDedupe(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("dedupe")
	content := pipelinePattern(200*1024, 4)
	h.write("a.bin", content)
	h.write("b.bin", content)
	h.write("c.bin", []byte("different"))

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("应创建新版本")
	}
	// 内容去重由下面共享 blockset 的索引断言验证，不再依赖 Result 计数。
	db := h.openIndex(task.ID)
	ctx := context.Background()
	filesets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}
	lookups, err := db.ListFileLookupsByFileSet(ctx, filesets[0].ID)
	if err != nil {
		t.Fatalf("ListFileLookupsByFileSet: %v", err)
	}
	byPath := make(map[string]index.FileLookup, len(lookups))
	for _, lookup := range lookups {
		byPath[lookup.Path] = lookup
	}
	a := byPath["a.bin"]
	b := byPath["b.bin"]
	if a.BlocksetID == 0 || a.BlocksetID != b.BlocksetID {
		t.Fatalf("同内容文件应共享 blockset: a=%d, b=%d", a.BlocksetID, b.BlocksetID)
	}
	fullHash := core.HashBase64(content)
	shared, err := db.FindBlockSet(ctx, fullHash, int64(len(content)))
	if err != nil {
		t.Fatalf("FindBlockSet: %v", err)
	}
	if shared.ID != a.BlocksetID {
		t.Fatalf("blockset ID = %d, want %d", shared.ID, a.BlocksetID)
	}
	if got := pipelineQueryInt(t, h.dbPath(task.ID),
		"SELECT COUNT(*) FROM blockset WHERE full_hash = ? AND length = ?",
		fullHash, len(content)); got != 1 {
		t.Fatalf("同内容 blockset 行数 = %d, want 1", got)
	}

	_, dlist := pipelineFileSetAt(t, db, h.target, 0)
	records := pipelineDListMap(dlist)
	if records["a.bin"].BlockHash != records["b.bin"].BlockHash {
		t.Fatal("同内容文件的 blockhash 应一致")
	}
	if dlist.FileSet.FileCount != 3 {
		t.Fatalf("FileCount = %d, want 3", dlist.FileSet.FileCount)
	}
}

func TestPipelineEmptyFile(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("empty")
	h.write("empty.txt", nil)
	h.mustRun(task)

	if got := len(pipelineVolumeFiles(t, h.target, ".dblock.zip")); got != 0 {
		t.Fatalf("只有空文件时不应写 dblock，实际 %d 个", got)
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dindex.zip")); got != 0 {
		t.Fatalf("只有空文件时不应写 dindex，实际 %d 个", got)
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dlist.zip")); got != 1 {
		t.Fatalf("dlist 数量 = %d, want 1", got)
	}

	db := h.openIndex(task.ID)
	ctx := context.Background()

	_, dlist := pipelineFileSetAt(t, db, h.target, 0)
	record := pipelineDListMap(dlist)["empty.txt"]
	if record.Type != "file" || record.Size != 0 || record.BlockHash != "" || len(record.BlockLists) != 0 {
		t.Fatalf("空文件记录不正确: %+v", record)
	}

	filesets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}
	lookups, err := db.ListFileLookupsByFileSet(ctx, filesets[0].ID)
	if err != nil {
		t.Fatalf("ListFileLookupsByFileSet: %v", err)
	}
	if len(lookups) != 1 {
		t.Fatalf("条目数 = %d, want 1", len(lookups))
	}
	if lookups[0].BlocksetID != 0 {
		t.Fatalf("空文件 filelookup.blockset_id = %d, want NULL(0)", lookups[0].BlocksetID)
	}
	if got := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM blockset"); got != 0 {
		t.Fatalf("blockset 行数 = %d, want 0（空文件不建 blockset）", got)
	}
}

func TestPipelineSymlink(t *testing.T) {
	h := pipelineNewHarness(t)
	h.write("target.txt", []byte("target content"))
	task := h.task("symlink")

	linkPath := filepath.Join(h.source, "link.txt")
	if err := os.Symlink("target.txt", linkPath); err != nil {
		t.Skipf("当前环境不允许创建符号链接: %v", err)
	}

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("应创建新版本")
	}

	db := h.openIndex(task.ID)
	_, dlist := pipelineFileSetAt(t, db, h.target, 0)
	record, ok := pipelineDListMap(dlist)["link.txt"]
	if !ok {
		t.Fatal("dlist 缺少符号链接条目")
	}
	if record.Type != "symlink" {
		t.Fatalf("link.txt 类型 = %q, want symlink", record.Type)
	}
	if record.Size != 0 {
		t.Fatalf("符号链接大小 = %d, want 0", record.Size)
	}
	if record.LinkTarget != "target.txt" {
		t.Fatalf("link_target = %q, want target.txt", record.LinkTarget)
	}
	pipelineVerifyVersion(t, db, h.target, dlist, task.Blocksize,
		map[string][]byte{"target.txt": []byte("target content")})
}

func TestPipelineIndexBlocksizeMismatch(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("mismatch")
	h.write("a.txt", []byte("alpha"))
	h.mustRun(task)

	changed := task
	changed.Blocksize = 2 << 20
	_, err := h.run(changed)
	if err == nil {
		t.Fatal("块大小不一致时应返回错误")
	}
	if !strings.Contains(err.Error(), "块大小") || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("错误信息应说明块大小不一致，实际: %v", err)
	}

	db := h.openIndex(task.ID)
	filesets, err := db.ListFileSets(context.Background())
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}
	if len(filesets) != 1 {
		t.Fatalf("版本数 = %d, want 1", len(filesets))
	}
}

func TestPipelineTargetAutoCreate(t *testing.T) {
	h := pipelineNewHarness(t)
	h.target = filepath.Join(h.root, "nested", "backup-target")
	task := h.task("autocreate")
	h.write("a.txt", []byte("alpha"))

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("应创建新版本")
	}
	pipelineCheckDir(t, h.target)
	if got := len(pipelineVolumeFiles(t, h.target, ".dlist.zip")); got != 1 {
		t.Fatalf("dlist 数量 = %d, want 1", got)
	}
}

func TestPipelineDefaultBlockSizes(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("defaults")
	task.Blocksize = 0
	task.DblockSize = 0
	h.write("a.txt", []byte("alpha"))

	if result := h.mustRun(task); !result.NewVersion {
		t.Fatal("应创建新版本")
	}

	db := h.openIndex(task.ID)
	values, err := db.GetConfigMap(context.Background())
	if err != nil {
		t.Fatalf("GetConfigMap: %v", err)
	}
	if values["blocksize"] != "1048576" {
		t.Fatalf("默认 blocksize 写入 %q, want 1048576", values["blocksize"])
	}
}

func TestPipelineTmpCleanup(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("tmpclean")
	h.write("a.txt", []byte("alpha"))

	tmpDir := volume.TempDir(h.target)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("创建 tmp 失败: %v", err)
	}
	taskFiles := []string{
		"tmpclean_dblock.tmp-123",
		"tmpclean_babcdef.dblock.zip.tmp-456",
	}
	for _, name := range taskFiles {
		pipelineWriteFile(t, tmpDir, name, []byte("stale"))
	}
	if err := os.MkdirAll(filepath.Join(tmpDir, "tmpclean_stale_dir"), 0o755); err != nil {
		t.Fatalf("创建本任务残留目录失败: %v", err)
	}
	pipelineWriteFile(t, tmpDir, "other_dblock.tmp-789", []byte("keep"))

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("应创建新版本")
	}
	for _, name := range taskFiles {
		if _, err := os.Stat(filepath.Join(tmpDir, name)); err == nil {
			t.Fatalf("本任务残留 %s 应被删除", name)
		}
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "other_dblock.tmp-789")); err != nil {
		t.Fatalf("其他任务的临时文件不应被删除: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "tmpclean_stale_dir")); err != nil {
		t.Fatalf("本任务残留目录不应被删除: %v", err)
	}
	if !pipelineContainsSubstring(result.Warnings, "跳过临时目录") {
		t.Fatalf("应记录跳过目录的 warning，实际: %v", result.Warnings)
	}
	if info, err := os.Stat(tmpDir); err != nil || !info.IsDir() {
		t.Fatalf("非空 tmp 应保留，stat 错误 = %v", err)
	}
}

// TestPipelineRemovesEmptyTmpDir 验证成功运行后空的 tmp 目录被删除。
func TestPipelineRemovesEmptyTmpDir(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("tmpempty")
	h.write("a.txt", []byte("alpha"))

	if result := h.mustRun(task); !result.NewVersion {
		t.Fatal("应创建新版本")
	}
	if _, err := os.Stat(volume.TempDir(h.target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("空的 tmp 应删除，stat 错误 = %v", err)
	}
}

// TestPipelineRemovesEmptyTmpDirOnNoChanges 验证“无变化”返回路径也会删除空的 tmp。
func TestPipelineRemovesEmptyTmpDirOnNoChanges(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("tmpnochange")
	h.write("a.txt", []byte("alpha"))
	h.mustRun(task)

	result, err := h.run(task)
	if err != nil {
		t.Fatalf("第二次 Run 失败: %v", err)
	}
	if result.NewVersion {
		t.Fatal("无变化时不应创建新版本")
	}
	if _, err := os.Stat(volume.TempDir(h.target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("无变化返回后空的 tmp 应删除，stat 错误 = %v", err)
	}
}

// TestPipelineMigratesLegacyTmpDir 验证旧版 .tmp 中的 pending 清单与临时文件
// 会在下次运行开始时迁移到 tmp，并按新目录清理。
func TestPipelineMigratesLegacyTmpDir(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("legacytmp")
	h.write("a.txt", []byte("alpha"))

	legacy := filepath.Join(h.target, volume.LegacyDirTemp)
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatalf("创建旧临时目录失败: %v", err)
	}
	journalPath := filepath.Join(legacy, task.ID+".pending.json")
	journalData := []byte(`{"task_id":"legacytmp","volumes":[]}`)
	if err := os.WriteFile(journalPath, journalData, 0o644); err != nil {
		t.Fatalf("写入旧 pending 清单失败: %v", err)
	}
	stale := filepath.Join(legacy, task.ID+"_dblock.tmp-1")
	if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
		t.Fatalf("写入旧临时文件失败: %v", err)
	}

	if result := h.mustRun(task); !result.NewVersion {
		t.Fatal("应创建新版本")
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("旧 .tmp 应迁移后删除，stat 错误 = %v", err)
	}
	if _, err := os.Stat(volume.TempDir(h.target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("迁移后可清理的 tmp 应删除，stat 错误 = %v", err)
	}
}

// TestPipelineKeepsTmpPathThatIsFile 验证 tmp 被普通文件占用时不会被删掉，
// 备份按读取临时目录失败返回错误。
func TestPipelineKeepsTmpPathThatIsFile(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("tmpfile")
	h.write("a.txt", []byte("alpha"))

	tmpPath := volume.TempDir(h.target)
	pipelineWriteFile(t, h.target, volume.DirTemp, []byte("not-a-dir"))
	if _, err := h.run(task); err == nil {
		t.Fatal("tmp 是普通文件时应返回错误")
	}
	if got, err := os.ReadFile(tmpPath); err != nil || string(got) != "not-a-dir" {
		t.Fatalf("tmp 普通文件不应被删除: %q, %v", got, err)
	}
}

func pipelineContainsSubstring(values []string, substr string) bool {
	for _, value := range values {
		if strings.Contains(value, substr) {
			return true
		}
	}
	return false
}

func TestPipelinePrecheckFailureCleanup(t *testing.T) {
	h := pipelineNewHarness(t)
	h.write("a.txt", []byte("alpha"))

	// 目标位置是一个普通文件：预检失败，不应产生任何卷或新版本。
	targetFile := filepath.Join(h.root, "target-file")
	pipelineWriteFile(t, h.root, "target-file", []byte("not a directory"))
	h.target = targetFile
	task := h.task("precheckfail")

	_, err := h.run(task)
	if err == nil {
		t.Fatal("目标路径是文件时应返回错误")
	}
	if !strings.Contains(err.Error(), "目标路径不是目录") {
		t.Fatalf("错误信息不符合预期: %v", err)
	}
	info, statErr := os.Stat(targetFile)
	if statErr != nil || info.IsDir() {
		t.Fatalf("目标文件不应被修改")
	}
	if _, statErr := os.Stat(volume.TempDir(h.target)); statErr == nil {
		t.Fatal("失败后不应在目标文件下创建 tmp")
	}
}

func TestPipelineRejectsWrongTaskType(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("wrongtype")
	task.Type = config.TaskTypeFull
	h.write("a.txt", []byte("alpha"))

	_, err := h.run(task)
	if err == nil {
		t.Fatal("full 任务不应被增量引擎接受")
	}
	if !strings.Contains(err.Error(), "只支持 incremental") {
		t.Fatalf("错误信息不符合预期: %v", err)
	}
}

func TestPipelineRejectsNestedTarget(t *testing.T) {
	h := pipelineNewHarness(t)
	h.write("a.txt", []byte("alpha"))
	h.target = filepath.Join(h.source, "target-inside-source")
	task := h.task("nested")

	_, err := h.run(task)
	if err == nil {
		t.Fatal("目标目录位于源目录内部时应返回错误")
	}
	if !strings.Contains(err.Error(), "目标目录不能位于源目录内部") {
		t.Fatalf("错误信息不符合预期: %v", err)
	}
	if _, statErr := os.Stat(h.target); statErr == nil {
		t.Fatal("预检失败时不应创建目标目录")
	}
}

func TestPipelineLogs(t *testing.T) {
	h := pipelineNewHarness(t)
	logDir := filepath.Join(h.root, "logs")
	logger, err := logfile.Open(logfile.Options{Dir: logDir, Level: "info"})
	if err != nil {
		t.Fatalf("打开测试日志失败: %v", err)
	}
	fixed := pipelineTestClock()
	h.p = New(Options{
		IndexDir: h.indexDir,
		LockDir:  h.lockDir,
		Log:      logger,
		Bus:      h.bus,
		Now:      func() time.Time { return fixed },
	})

	task := h.task("logs")
	h.write("a.txt", []byte("alpha"))
	h.mustRun(task)
	h.mustRun(task) // 第二次无变化
	if err := logger.Close(); err != nil {
		t.Fatalf("关闭测试日志失败: %v", err)
	}

	entries, err := os.ReadDir(logDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("日志目录内容异常: %v, %v", entries, err)
	}
	data, err := os.ReadFile(filepath.Join(logDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("读取日志文件失败: %v", err)
	}
	content := string(data)
	for _, want := range []string{
		"[扫描] 正在统计文件",
		"[切块] a.txt",
		"[去重] 新块 1, 复用 0",
		"[写卷] ",
		".dblock.zip",
		"[" + task.ID + "] 完成 — 1 files",
		"[" + task.ID + "] 无变化，跳过新版本",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("日志缺少 %q\n日志内容:\n%s", want, content)
		}
	}
}

func TestPipelineTaskLockConflict(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("locked")
	h.write("a.txt", []byte("alpha"))

	lock, err := fsutil.NewLock(filepath.Join(h.lockDir, task.ID+".lock"))
	if err != nil {
		t.Fatalf("创建测试锁失败: %v", err)
	}
	if err := lock.Lock(); err != nil {
		_ = lock.Close()
		t.Fatalf("获取测试锁失败: %v", err)
	}
	defer func() { _ = lock.Close() }()

	_, runErr := h.run(task)
	if runErr == nil {
		t.Fatal("任务锁被占用时应返回错误")
	}
	if !strings.Contains(runErr.Error(), "运行锁") {
		t.Fatalf("错误信息不符合预期: %v", runErr)
	}
	if got := len(pipelineVolumeFiles(t, h.target, ".dlist.zip")); got != 0 {
		t.Fatalf("锁冲突时不应创建 dlist，实际 %d 个", got)
	}
}

func TestPipelineCancellation(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("cancel")
	// 小块 + 小卷，使取消前已有若干卷提交，覆盖“已提交卷也要清理”的分支。
	task.Blocksize = 64 << 10
	task.DblockSize = 256 << 10

	for i := 0; i < 20; i++ {
		h.write(pipelineCancelName("old", i), pipelinePattern(4096, i))
	}
	h.mustRun(task)

	db := h.openIndex(task.ID)
	ctx := context.Background()
	filesets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}
	if len(filesets) != 1 {
		t.Fatalf("初始版本数 = %d, want 1", len(filesets))
	}
	oldDListPath, err := db.GetVolume(ctx, filesets[0].VolumeID)
	if err != nil {
		t.Fatalf("GetVolume: %v", err)
	}
	oldDList, err := volume.ReadFileList(volume.Path(h.target, oldDListPath.Name))
	if err != nil {
		t.Fatalf("读取旧 dlist 失败: %v", err)
	}
	beforeBlocks := pipelineVolumeFiles(t, h.target, ".dblock.zip")
	beforeIndexes := pipelineVolumeFiles(t, h.target, ".dindex.zip")
	beforeLists := pipelineVolumeFiles(t, h.target, ".dlist.zip")
	beforeVolumes, err := db.ListVolumes(ctx, "")
	if err != nil {
		t.Fatalf("ListVolumes: %v", err)
	}
	beforeBlockRows := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM block")
	beforeLinks := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM indexblocklink")

	// 增加大量小文件，保证取消发生在 processing 阶段。内容使用随机字节，
	// 避免高压缩率导致小卷迟迟不触发封卷。
	for i := 0; i < 600; i++ {
		h.write(pipelineCancelName("new", i), pipelineRandomBytes(t, 8192))
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelDone := make(chan struct{})
	var canceledAtFiles int64
	go func() {
		defer close(cancelDone)
		deadline := time.After(20 * time.Second)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-deadline:
				return
			case <-ticker.C:
				for _, active := range h.bus.Snapshot().Active {
					// 处理到 80 个文件时至少已封存过几个小卷。
					if active.TaskID == task.ID && active.Phase == "processing" && active.FilesDone >= 80 {
						canceledAtFiles = active.FilesDone
						cancel()
						return
					}
				}
			}
		}
	}()

	result, runErr := h.p.Run(runCtx, task)
	<-cancelDone

	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("取消后应返回 context.Canceled，实际: %v", runErr)
	}
	if result.NewVersion {
		t.Fatal("取消的运行不应创建新版本")
	}
	if canceledAtFiles < 80 {
		t.Fatalf("取消前已处理文件数 = %d，期望至少 80", canceledAtFiles)
	}

	afterFilesets, err := db.ListFileSets(ctx)
	if err != nil {
		t.Fatalf("ListFileSets: %v", err)
	}
	if len(afterFilesets) != 1 {
		t.Fatalf("取消后版本数 = %d, want 1", len(afterFilesets))
	}
	if got := pipelineVolumeFiles(t, h.target, ".dlist.zip"); len(got) != len(beforeLists) {
		t.Fatalf("取消后 dlist 数量变化: %d -> %d", len(beforeLists), len(got))
	}
	if got := pipelineVolumeFiles(t, h.target, ".dblock.zip"); len(got) != len(beforeBlocks) {
		t.Fatalf("取消后 dblock 数量变化: %d -> %d", len(beforeBlocks), len(got))
	}
	if got := pipelineVolumeFiles(t, h.target, ".dindex.zip"); len(got) != len(beforeIndexes) {
		t.Fatalf("取消后 dindex 数量变化: %d -> %d", len(beforeIndexes), len(got))
	}
	if residue := pipelineTmpResidue(t, h.target, task.ID); len(residue) != 0 {
		t.Fatalf("取消后仍有临时文件残留: %v", residue)
	}

	afterVolumes, err := db.ListVolumes(ctx, "")
	if err != nil {
		t.Fatalf("ListVolumes: %v", err)
	}
	if len(afterVolumes) != len(beforeVolumes) {
		t.Fatalf("取消后卷记录数变化: %d -> %d", len(beforeVolumes), len(afterVolumes))
	}
	if got := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM block"); got != beforeBlockRows {
		t.Fatalf("取消后块记录数变化: %d -> %d", beforeBlockRows, got)
	}
	if got := pipelineQueryInt(t, h.dbPath(task.ID), "SELECT COUNT(*) FROM indexblocklink"); got != beforeLinks {
		t.Fatalf("取消后索引关联数变化: %d -> %d", beforeLinks, got)
	}

	// 旧版本仍可读。
	oldByPath := pipelineDListMap(oldDList)
	if len(oldByPath) == 0 {
		t.Fatal("旧版本 dlist 为空")
	}
	for i := 0; i < 20; i++ {
		name := pipelineCancelName("old", i)
		record, ok := oldByPath[name]
		if !ok {
			t.Fatalf("旧版本缺少 %s", name)
		}
		want := pipelinePattern(4096, i)
		got := pipelineReadRecord(t, db, h.target, record, task.Blocksize)
		if !bytes.Equal(got, want) {
			t.Fatalf("旧版本文件 %s 内容不一致", name)
		}
	}
}

func pipelineCancelName(prefix string, i int) string {
	return prefix + "-" + strconv.Itoa(i) + ".bin"
}

// pipelineRandomBytes 生成不可压缩的测试内容，用于触发小卷封卷。
func pipelineRandomBytes(t *testing.T, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatalf("生成随机测试数据失败: %v", err)
	}
	return data
}
