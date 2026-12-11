package restorejob

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/config"
)

// restorejobPrepareIncrementalSource 生成一个增量备份并删除索引库，模拟
// 需要从卷重建缓存的自定义恢复目录。
func restorejobPrepareIncrementalSource(t *testing.T, h *restorejobHarness) config.Task {
	t.Helper()
	source := filepath.Join(h.root, "source")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	for rel, data := range map[string][]byte{
		"a.txt":     []byte("alpha"),
		"dir/b.txt": []byte("bravo"),
	} {
		path := filepath.Join(source, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("创建源目录失败: %v", err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatalf("写入源文件失败: %v", err)
		}
	}
	task := h.task(func(task *config.Task) {
		task.ID = "incr"
		task.Type = config.TaskTypeIncremental
		task.SourcePath = source
	})
	pipeline := incr.New(incr.Options{
		IndexDir: filepath.Join(h.dataDir, "index"),
		LockDir:  filepath.Join(h.dataDir, "locks"),
	})
	if _, err := pipeline.Run(context.Background(), task); err != nil {
		t.Fatalf("生成增量备份失败: %v", err)
	}
	// 模拟索引库丢失：自定义恢复源必须只依赖目标目录中的卷。
	if err := os.Remove(filepath.Join(h.dataDir, "index", task.ID+".db")); err != nil {
		t.Fatalf("删除索引库失败: %v", err)
	}
	return task
}

// restorejobMarkCacheInUse 在 manager 内登记一个使用指定索引目录的作业。
func restorejobMarkCacheInUse(t *testing.T, m *Manager, id, indexDir string, status Status) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.jobs[id]
	if entry == nil {
		entry = &jobEntry{done: make(chan struct{}), job: Job{ID: id}}
		m.jobs[id] = entry
	}
	entry.indexDir = indexDir
	entry.job.Status = status
}

// restorejobTouchDList 改变 dlist 的 mtime，使目录签名变化。
func restorejobTouchDList(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "*.dlist.zip"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("查找 dlist 失败: %v（%d 个）", err, len(matches))
	}
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(matches[0], future, future); err != nil {
		t.Fatalf("修改 dlist mtime 失败: %v", err)
	}
}

// TestCustomIncrementalSource 验证索引库丢失时仍能从自定义目录重建并恢复。
func TestCustomIncrementalSource(t *testing.T) {
	h := restorejobNewHarness(t)
	source := filepath.Join(h.root, "source")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	files := map[string][]byte{
		"a.txt":     []byte("alpha"),
		"dir/b.txt": []byte("bravo"),
	}
	for rel, data := range files {
		path := filepath.Join(source, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("创建源目录失败: %v", err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatalf("写入源文件失败: %v", err)
		}
	}
	task := h.task(func(task *config.Task) {
		task.ID = "incr"
		task.Type = config.TaskTypeIncremental
		task.SourcePath = source
	})
	pipeline := incr.New(incr.Options{
		IndexDir: filepath.Join(h.dataDir, "index"),
		LockDir:  filepath.Join(h.dataDir, "locks"),
	})
	if _, err := pipeline.Run(context.Background(), task); err != nil {
		t.Fatalf("生成增量备份失败: %v", err)
	}
	// 模拟索引库丢失：自定义恢复源必须只依赖目标目录中的卷。
	if err := os.Remove(filepath.Join(h.dataDir, "index", task.ID+".db")); err != nil {
		t.Fatalf("删除索引库失败: %v", err)
	}

	m := h.manager(Options{})
	restorejobStartManager(t, m)

	info, err := m.ScanCustomSource(context.Background(), h.backupDir)
	if err != nil {
		t.Fatalf("扫描自定义目录失败: %v", err)
	}
	if info.Kind != config.TaskTypeIncremental || info.TaskID != task.ID || info.ID == "" {
		t.Fatalf("扫描结果 = %+v", info)
	}
	cachedSource, ok := m.GetCustomSource(info.ID)
	if !ok || cachedSource.IndexDir == "" {
		t.Fatalf("自定义恢复源缺少索引目录: %+v", cachedSource)
	}
	if _, err := os.Stat(filepath.Join(cachedSource.IndexDir, task.ID+".db")); err != nil {
		t.Fatalf("临时索引库未生成: %v", err)
	}

	// 再次扫描应复用缓存并返回同一 ID。
	again, err := m.ScanCustomSource(context.Background(), h.backupDir)
	if err != nil || again.ID != info.ID {
		t.Fatalf("重复扫描 = %+v, err=%v", again, err)
	}

	restoreDir := filepath.Join(h.root, "restore")
	job, _, err := m.Submit(SubmitRequest{
		SourceID:  info.ID,
		VersionID: 0,
		TargetDir: restoreDir,
	})
	if err != nil {
		t.Fatalf("提交自定义恢复失败: %v", err)
	}
	if job.Kind != "incremental" || job.TaskID != task.ID {
		t.Fatalf("作业元数据 = %+v", job)
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	for rel, want := range files {
		got := restorejobReadFile(t, filepath.Join(restoreDir, filepath.FromSlash(rel)))
		if !bytes.Equal(got, want) {
			t.Fatalf("%s 内容 = %q，期望 %q", rel, got, want)
		}
	}

	// 自定义来源同样支持导出 zip 到目标目录。
	exportDir := filepath.Join(h.root, "export")
	exportJob, _, err := m.Submit(SubmitRequest{
		SourceID:  info.ID,
		VersionID: 0,
		TargetDir: exportDir,
		ExportZip: true,
	})
	if err != nil {
		t.Fatalf("提交自定义导出失败: %v", err)
	}
	exported := restorejobWaitJob(t, m, exportJob.ID)
	if exported.Status != StatusDone {
		t.Fatalf("导出作业状态 = %s，错误 %s", exported.Status, exported.Error)
	}
	if exported.OutputPath == "" {
		t.Fatal("导出作业缺少输出路径")
	}
	if _, err := os.Stat(exported.OutputPath); err != nil {
		t.Fatalf("导出文件不存在: %v", err)
	}
}

// TestCustomFullSource 验证未注册的全量 zip 目录可以直接恢复。
func TestCustomFullSource(t *testing.T) {
	h := restorejobNewHarness(t)
	name := "full_20260101_010101.zip"
	zipPath := filepath.Join(h.backupDir, name)
	file, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("创建 zip 失败: %v", err)
	}
	zw := zip.NewWriter(file)
	entry, err := zw.Create("hello.txt")
	if err != nil {
		t.Fatalf("创建 zip 条目失败: %v", err)
	}
	if _, err := entry.Write([]byte("world")); err != nil {
		t.Fatalf("写入 zip 条目失败: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 zip 失败: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("关闭文件失败: %v", err)
	}

	m := h.manager(Options{})
	restorejobStartManager(t, m)

	info, err := m.ScanCustomSource(context.Background(), h.backupDir)
	if err != nil {
		t.Fatalf("扫描全量目录失败: %v", err)
	}
	if info.Kind != config.TaskTypeFull || info.TaskID != "full" {
		t.Fatalf("扫描结果 = %+v", info)
	}

	restoreDir := filepath.Join(h.root, "restore")
	job, _, err := m.Submit(SubmitRequest{
		SourceID:  info.ID,
		Version:   name,
		TargetDir: restoreDir,
	})
	if err != nil {
		t.Fatalf("提交全量自定义恢复失败: %v", err)
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if got := restorejobReadFile(t, filepath.Join(restoreDir, "hello.txt")); string(got) != "world" {
		t.Fatalf("恢复内容 = %q", got)
	}
}

// TestCustomFullSourceSameSecondSuffix 验证只存在同秒冲突 `_2` 全量文件时
// 自定义目录仍能识别为合法备份。
func TestCustomFullSourceSameSecondSuffix(t *testing.T) {
	h := restorejobNewHarness(t)
	dir := filepath.Join(h.root, "custom-full-suffix")
	name := "full_20260101_010101_2.zip"
	restorejobWriteZip(t, filepath.Join(dir, name), map[string][]byte{"hello.txt": []byte("world")})

	m := h.manager(Options{})
	restorejobStartManager(t, m)
	info, err := m.ScanCustomSource(context.Background(), dir)
	if err != nil {
		t.Fatalf("扫描含 _2 后缀的全量目录失败: %v", err)
	}
	if info.Kind != config.TaskTypeFull || info.TaskID != "full" {
		t.Fatalf("扫描结果 = %+v", info)
	}
}

// TestManagerRepeatStartKeepsCustomCache 重复 Start 失败时不能清理已有缓存。
func TestManagerRepeatStartKeepsCustomCache(t *testing.T) {
	h := restorejobNewHarness(t)
	task := restorejobPrepareIncrementalSource(t, h)

	m := h.manager(Options{})
	restorejobStartManager(t, m)
	info, err := m.ScanCustomSource(context.Background(), h.backupDir)
	if err != nil {
		t.Fatalf("扫描自定义目录失败: %v", err)
	}
	source, ok := m.GetCustomSource(info.ID)
	if !ok || source.IndexDir == "" {
		t.Fatalf("自定义恢复源缺少索引目录: %+v", source)
	}
	dbPath := filepath.Join(source.IndexDir, task.ID+".db")
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("临时索引库未生成: %v", err)
	}

	if err := m.Start(context.Background()); err == nil {
		t.Fatal("重复 Start 应返回错误")
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("重复 Start 不应清理恢复缓存: %v", err)
	}
}

// TestCustomCacheRescanKeepsInUseDir 重扫同一目录时，运行中作业使用的旧缓存
// 不能被删除；没有作业使用后，旧缓存可以清理。
func TestCustomCacheRescanKeepsInUseDir(t *testing.T) {
	h := restorejobNewHarness(t)
	task := restorejobPrepareIncrementalSource(t, h)

	m := h.manager(Options{})
	info, err := m.ScanCustomSource(context.Background(), h.backupDir)
	if err != nil {
		t.Fatalf("扫描自定义目录失败: %v", err)
	}
	first, _ := m.GetCustomSource(info.ID)
	oldDir := first.IndexDir
	restorejobMarkCacheInUse(t, m, "in-use", oldDir, StatusRunning)

	restorejobTouchDList(t, h.backupDir)
	again, err := m.ScanCustomSource(context.Background(), h.backupDir)
	if err != nil {
		t.Fatalf("重扫自定义目录失败: %v", err)
	}
	if again.ID != info.ID {
		t.Fatalf("同一目录的 token 变化: %q -> %q", info.ID, again.ID)
	}
	second, _ := m.GetCustomSource(info.ID)
	if second.IndexDir == oldDir {
		t.Fatal("签名变化后应使用新的版本化缓存目录")
	}
	if _, err := os.Stat(filepath.Join(second.IndexDir, task.ID+".db")); err != nil {
		t.Fatalf("新缓存索引库未生成: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldDir, task.ID+".db")); err != nil {
		t.Fatalf("运行中作业使用的旧缓存不应被删除: %v", err)
	}

	// 作业结束后再次重扫，上一版缓存可以清理。
	restorejobMarkCacheInUse(t, m, "in-use", oldDir, StatusDone)
	restorejobTouchDList(t, h.backupDir)
	if _, err := m.ScanCustomSource(context.Background(), h.backupDir); err != nil {
		t.Fatalf("第二次重扫失败: %v", err)
	}
	if _, err := os.Stat(second.IndexDir); !os.IsNotExist(err) {
		t.Fatalf("无作业使用的旧缓存应被清理，err=%v", err)
	}
}

// TestForgetCustomSourcesSkipsInUseDir 作业使用中的缓存不能被 Forget 删除；
// 作业结束后可以正常清理。
func TestForgetCustomSourcesSkipsInUseDir(t *testing.T) {
	h := restorejobNewHarness(t)
	task := restorejobPrepareIncrementalSource(t, h)

	m := h.manager(Options{})
	info, err := m.ScanCustomSource(context.Background(), h.backupDir)
	if err != nil {
		t.Fatalf("扫描自定义目录失败: %v", err)
	}
	source, _ := m.GetCustomSource(info.ID)
	restorejobMarkCacheInUse(t, m, "in-use", source.IndexDir, StatusQueued)

	m.ForgetCustomSources(h.backupDir)
	if _, ok := m.GetCustomSource(info.ID); !ok {
		t.Fatal("作业使用中应保留恢复源注册表条目")
	}
	if _, err := os.Stat(filepath.Join(source.IndexDir, task.ID+".db")); err != nil {
		t.Fatalf("作业使用中的缓存不应被删除: %v", err)
	}

	restorejobMarkCacheInUse(t, m, "in-use", source.IndexDir, StatusDone)
	m.ForgetCustomSources(h.backupDir)
	if _, ok := m.GetCustomSource(info.ID); ok {
		t.Fatal("没有活动作业后应删除恢复源条目")
	}
	if _, err := os.Stat(source.IndexDir); !os.IsNotExist(err) {
		t.Fatalf("没有活动作业后应删除缓存目录，err=%v", err)
	}
}

// TestScanCustomSourceRejects 覆盖目录校验的常见错误。
func TestScanCustomSourceRejects(t *testing.T) {
	h := restorejobNewHarness(t)
	m := h.manager(Options{})
	restorejobStartManager(t, m)

	if _, err := m.ScanCustomSource(context.Background(), ""); err == nil {
		t.Error("空路径应报错")
	}
	empty := t.TempDir()
	if _, err := m.ScanCustomSource(context.Background(), empty); err == nil {
		t.Error("空目录应报错")
	}
	// 两个任务前缀。
	for _, name := range []string{"a_20260101_010101.zip", "b_20260101_010101.zip"} {
		if err := os.WriteFile(filepath.Join(h.backupDir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("写入文件失败: %v", err)
		}
	}
	if _, err := m.ScanCustomSource(context.Background(), h.backupDir); err == nil {
		t.Error("多个任务前缀应报错")
	}
}
