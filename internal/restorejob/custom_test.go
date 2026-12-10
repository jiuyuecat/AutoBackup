package restorejob

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"autobackup/internal/backup/incr"
	"autobackup/internal/config"
)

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
	if _, err := os.Stat(filepath.Join(h.dataDir, customCacheDir, info.ID, task.ID+".db")); err != nil {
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
