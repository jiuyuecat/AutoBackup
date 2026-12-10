package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"autobackup/internal/config"
)

func writeTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatalf("写入测试文件 %s 失败: %v", path, err)
	}
}

func TestRemoveTaskArtifacts(t *testing.T) {
	dataDir := t.TempDir()
	target := t.TempDir()
	task := config.Task{ID: "alpha", Type: config.TaskTypeIncremental, TargetPath: target}

	indexDir := filepath.Join(dataDir, "index")
	keptIndex := []string{
		filepath.Join(indexDir, "other.db"),
	}
	removedIndex := []string{
		filepath.Join(indexDir, "alpha.db"),
		filepath.Join(indexDir, "alpha.db-wal"),
		filepath.Join(indexDir, "alpha.db.bak-20260101_010203"),
		filepath.Join(indexDir, ".alpha.rebuild-job1.db"),
	}
	for _, path := range append(removedIndex, keptIndex...) {
		writeTestFile(t, path)
	}

	keptTarget := []string{
		filepath.Join(target, "alpha_notes.zip"),
		filepath.Join(target, "alphabet_20260101_010203.zip"),
		filepath.Join(target, "other_abc.dblock.zip"),
		filepath.Join(target, ".tmp", "other_abc.tmp"),
	}
	removedTarget := []string{
		filepath.Join(target, "alpha_20260101_010203.zip"),
		filepath.Join(target, "alpha_abc.dblock.zip"),
		filepath.Join(target, "alpha_def.dindex.zip"),
		filepath.Join(target, "alpha_ghi.dlist.zip"),
		filepath.Join(target, ".tmp", "alpha_volume.tmp"),
		filepath.Join(target, ".tmp", "alpha.pending.json"),
	}
	for _, path := range append(removedTarget, keptTarget...) {
		writeTestFile(t, path)
	}

	result := removeTaskArtifacts(task, dataDir, true, true)
	if result.indexRemoved != len(removedIndex) {
		t.Errorf("indexRemoved = %d，期望 %d", result.indexRemoved, len(removedIndex))
	}
	if result.backupRemoved != 4 {
		t.Errorf("backupRemoved = %d，期望 4（全量 + 3 类卷）", result.backupRemoved)
	}
	if len(result.warnings) != 0 {
		t.Errorf("warnings = %v，期望为空", result.warnings)
	}
	for _, path := range removedIndex {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("索引文件未删除: %s", path)
		}
	}
	for _, path := range keptIndex {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("不应删除索引文件 %s: %v", path, err)
		}
	}
	for _, path := range removedTarget {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("备份文件未删除: %s", path)
		}
	}
	for _, path := range keptTarget {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("不应删除文件 %s: %v", path, err)
		}
	}
}

func TestDeleteTaskWithArtifacts(t *testing.T) {
	env := newTaskEnv(t)
	env.server.dataDir = t.TempDir()
	source := t.TempDir()
	target := t.TempDir()

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks",
		sampleTask("alpha", source, target))
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}

	writeTestFile(t, filepath.Join(env.server.dataDir, "index", "alpha.db"))
	writeTestFile(t, filepath.Join(target, "alpha_20260101_010203.zip"))
	writeTestFile(t, filepath.Join(target, "alpha_abc.dblock.zip"))
	writeTestFile(t, filepath.Join(target, "alpha_notes.zip"))

	rec = doJSONRequest(t, env.server, http.MethodDelete,
		"/api/tasks/alpha?delete_index=1&delete_backup=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var body deleteTaskBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析删除响应失败: %v，响应 %s", err, rec.Body.String())
	}
	if !body.OK || body.IndexRemoved != 1 || body.BackupRemoved != 2 {
		t.Errorf("删除结果 = %+v，期望索引 1、备份 2", body)
	}
	if _, err := os.Stat(filepath.Join(env.server.dataDir, "index", "alpha.db")); !os.IsNotExist(err) {
		t.Error("索引库未删除")
	}
	if _, err := os.Stat(filepath.Join(target, "alpha_abc.dblock.zip")); !os.IsNotExist(err) {
		t.Error("备份卷未删除")
	}
	if _, err := os.Stat(filepath.Join(target, "alpha_notes.zip")); err != nil {
		t.Errorf("不应删除非任务产物: %v", err)
	}
}
