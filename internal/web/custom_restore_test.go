package web

import (
	"archive/zip"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// TestCustomRestoreSourceAPI 验证扫描自定义目录后，版本/文件/恢复接口都可用。
func TestCustomRestoreSourceAPI(t *testing.T) {
	env := restoreWebNewEnv(t)
	env.startManager()

	name := "full_20260101_010101.zip"
	file, err := os.Create(filepath.Join(env.backupDir, name))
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

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/restore/scan",
		map[string]string{"path": env.backupDir})
	if rec.Code != http.StatusOK {
		t.Fatalf("扫描目录 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	var scan customScanBody
	if err := json.Unmarshal(rec.Body.Bytes(), &scan); err != nil {
		t.Fatalf("解析扫描响应失败: %v", err)
	}
	if !scan.OK || scan.Source.Kind != "full" || scan.Source.TaskID != "full" || scan.Source.ID == "" {
		t.Fatalf("扫描结果 = %+v", scan)
	}

	taskPath := "/api/tasks/custom%3A" + scan.Source.ID
	rec = doJSONRequest(t, env.server, http.MethodGet, taskPath+"/versions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("自定义版本列表 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	var versions versionsBody
	if err := json.Unmarshal(rec.Body.Bytes(), &versions); err != nil {
		t.Fatalf("解析版本响应失败: %v", err)
	}
	if len(versions.Versions) != 1 || versions.Versions[0].Name != name {
		t.Fatalf("版本列表 = %+v", versions.Versions)
	}

	rec = doJSONRequest(t, env.server, http.MethodGet,
		taskPath+"/files?version="+name, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("自定义文件列表 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	var files filesBody
	if err := json.Unmarshal(rec.Body.Bytes(), &files); err != nil {
		t.Fatalf("解析文件响应失败: %v", err)
	}
	if len(files.Files) != 1 || files.Files[0].Path != "hello.txt" {
		t.Fatalf("文件列表 = %+v", files.Files)
	}

	restoreDir := filepath.Join(env.root, "restore")
	rec = doJSONRequest(t, env.server, http.MethodPost, taskPath+"/restore", map[string]any{
		"version":    name,
		"target_dir": restoreDir,
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("自定义恢复提交 = %d %s，期望 202", rec.Code, rec.Body.String())
	}

	if rec := doJSONRequest(t, env.server, http.MethodGet,
		"/api/tasks/custom%3Adeadbeef/versions", nil); rec.Code != http.StatusNotFound {
		t.Errorf("过期恢复源 = %d，期望 404", rec.Code)
	}
	if rec := doJSONRequest(t, env.server, http.MethodPost, "/api/restore/scan",
		map[string]string{"path": ""}); rec.Code != http.StatusBadRequest {
		t.Errorf("空路径扫描 = %d，期望 400", rec.Code)
	}
}
