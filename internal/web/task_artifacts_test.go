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

func TestValidateTaskDataRemoval(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	target := filepath.Join(root, "backup")
	writeTestFile(t, filepath.Join(target, "keep.txt"))

	base := config.Task{ID: "alpha", TargetPath: target}
	if err := validateTaskDataRemoval(base, dataDir, []config.Task{base}); err != nil {
		t.Fatalf("普通目标目录应允许删除: %v", err)
	}

	shared := base
	shared.ID = "beta"
	if err := validateTaskDataRemoval(base, dataDir, []config.Task{base, shared}); err == nil {
		t.Error("共用目标目录应拒绝删除")
	}

	withSource := base
	withSource.SourcePath = filepath.Join(target, "source")
	if err := validateTaskDataRemoval(withSource, dataDir, []config.Task{withSource}); err == nil {
		t.Error("目标目录包含源目录时应拒绝删除")
	}

	insideData := base
	insideData.TargetPath = filepath.Join(dataDir, "backup")
	if err := validateTaskDataRemoval(insideData, dataDir, []config.Task{insideData}); err == nil {
		t.Error("目标目录位于数据目录内时应拒绝删除")
	}

	volumeRoot := filepath.VolumeName(target) + string(filepath.Separator)
	rootTask := base
	rootTask.TargetPath = volumeRoot
	if err := validateTaskDataRemoval(rootTask, dataDir, []config.Task{rootTask}); err == nil {
		t.Error("文件系统根目录应拒绝删除")
	}
}

func TestDeleteTaskWithData(t *testing.T) {
	env := newTaskEnv(t)
	env.server.dataDir = t.TempDir()
	source := t.TempDir()
	target := filepath.Join(t.TempDir(), "backup")
	writeTestFile(t, filepath.Join(target, "alpha_20260101_010203.zip"))
	writeTestFile(t, filepath.Join(target, ".tmp", "alpha_volume.tmp"))
	writeTestFile(t, filepath.Join(env.server.dataDir, "index", "alpha.db"))
	writeTestFile(t, filepath.Join(env.server.dataDir, "index", "alpha.db-wal"))

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks",
		sampleTask("alpha", source, target))
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}

	rec = doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha?delete_data=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var body deleteTaskBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析删除响应失败: %v，响应 %s", err, rec.Body.String())
	}
	if !body.OK || !body.DataRemoved {
		t.Errorf("删除结果 = %+v，期望 data_removed=true", body)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Error("备份目录未整体删除")
	}
	if _, err := os.Stat(filepath.Join(env.server.dataDir, "index", "alpha.db")); !os.IsNotExist(err) {
		t.Error("索引库未删除")
	}
}

func TestDeleteTaskKeepsDataByDefault(t *testing.T) {
	env := newTaskEnv(t)
	env.server.dataDir = t.TempDir()
	source := t.TempDir()
	target := t.TempDir()
	writeTestFile(t, filepath.Join(target, "alpha_20260101_010203.zip"))
	writeTestFile(t, filepath.Join(env.server.dataDir, "index", "alpha.db"))

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks",
		sampleTask("alpha", source, target))
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	rec = doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(target, "alpha_20260101_010203.zip")); err != nil {
		t.Errorf("未勾选删除数据时备份文件应保留: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.server.dataDir, "index", "alpha.db")); err != nil {
		t.Errorf("未勾选删除数据时索引库应保留: %v", err)
	}
}
