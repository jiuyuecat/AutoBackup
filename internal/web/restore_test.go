package web

import (
	"archive/zip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/restorejob"
	"autobackup/internal/state"
)

// restoreWebEnv 组合应用数据库、恢复管理器与 Web Server。
type restoreWebEnv struct {
	t         *testing.T
	root      string
	dataDir   string
	backupDir string
	store     *config.Store
	manager   *restorejob.Manager
	server    *Server
}

func restoreWebNewEnv(t *testing.T) *restoreWebEnv {
	t.Helper()
	root := t.TempDir()
	env := &restoreWebEnv{
		t:         t,
		root:      root,
		dataDir:   filepath.Join(root, "data"),
		backupDir: filepath.Join(root, "backup"),
	}
	if err := os.MkdirAll(env.backupDir, 0o755); err != nil {
		t.Fatalf("创建备份目录失败: %v", err)
	}
	store, err := config.Open(filepath.Join(env.dataDir, "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	env.store = store
	t.Cleanup(func() { _ = store.Close() })

	bus := state.New(20)
	env.manager = restorejob.New(restorejob.Options{
		DataDir: env.dataDir,
		Store:   store,
		Bus:     bus,
	})
	env.server = New(Options{Bus: bus, Store: store, Restore: env.manager, Version: "test-version"})
	return env
}

func (e *restoreWebEnv) startManager() {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := e.manager.Start(ctx); err != nil {
		cancel()
		e.t.Fatalf("启动恢复管理器失败: %v", err)
	}
	e.t.Cleanup(func() {
		cancel()
		e.manager.Wait()
	})
}

func (e *restoreWebEnv) createTask(mutate func(*config.Task)) config.Task {
	e.t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	task := config.Task{
		ID:               "task",
		Name:             "task",
		Type:             config.TaskTypeFull,
		Enabled:          false,
		SourcePath:       e.root,
		TargetPath:       e.backupDir,
		Schedule:         "23:59",
		ScheduleDays:     "all",
		CompressionLevel: 6,
		Blocksize:        1 << 20,
		DblockSize:       8 << 20,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if mutate != nil {
		mutate(&task)
	}
	if err := e.store.CreateTask(context.Background(), &task); err != nil {
		e.t.Fatalf("创建测试任务失败: %v", err)
	}
	return task
}

func restoreWebWriteZip(t *testing.T, path string, files map[string][]byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建 zip 目录失败: %v", err)
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatalf("创建 zip 失败: %v", err)
	}
	zw := zip.NewWriter(out)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetModTime(time.Date(2026, 12, 8, 3, 0, 0, 0, time.Local))
		w, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatalf("写入 zip 条目 %s 失败: %v", name, err)
		}
		if _, err := w.Write(files[name]); err != nil {
			t.Fatalf("写入 zip 内容 %s 失败: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 zip 失败: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("关闭 zip 文件失败: %v", err)
	}
}

func restoreWebDecode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var body T
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v，响应 %s", err, rec.Body.String())
	}
	return body
}

// restoreWebSeedIncremental 构造一个带版本与文件记录的索引库。
func restoreWebSeedIncremental(t *testing.T, dataDir string, taskID string) (versionID int64) {
	t.Helper()
	dbPath := filepath.Join(dataDir, "index", taskID+".db")
	db, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	volume := index.RemoteVolume{
		Name:      taskID + "-dlist.zip",
		Type:      "files",
		Size:      10,
		Hash:      "",
		State:     "uploaded",
		CreatedAt: "2026-12-08T03:04:05Z",
	}
	if err := db.InsertVolume(ctx, &volume); err != nil {
		t.Fatalf("写入卷失败: %v", err)
	}
	fileSet := index.FileSet{
		VolumeID:  volume.ID,
		Timestamp: "2026-12-08T03:04:05Z",
		FileCount: 3,
		TotalSize: 12,
		IsFull:    true,
		SourceOS:  "windows",
	}
	if err := db.InsertFileSet(ctx, &fileSet); err != nil {
		t.Fatalf("写入版本失败: %v", err)
	}

	entries := []struct {
		path string
		typ  string
		size int64
		meta fsutil.Meta
		link string
	}{
		{"dir/a.txt", "file", 5, fsutil.Meta{Type: "file", Size: 5, Mode: 0o644, UID: 1000, GID: 1000}, ""},
		{"dir/b.txt", "file", 4, fsutil.Meta{Type: "file", Size: 4, Mode: 0o755, Attrs: 1}, ""},
		{"other.txt", "file", 3, fsutil.Meta{Type: "file", Size: 3, Mode: 0o600}, ""},
	}
	for _, item := range entries {
		metaJSON, err := json.Marshal(item.meta)
		if err != nil {
			t.Fatalf("编码元数据失败: %v", err)
		}
		lookup := index.FileLookup{
			Path:       item.path,
			Type:       item.typ,
			Size:       item.size,
			MtimeNS:    1765000000123000000,
			MetaHash:   "meta-" + item.path,
			MetaJSON:   string(metaJSON),
			LinkTarget: item.link,
		}
		if err := db.InsertFileLookup(ctx, &lookup); err != nil {
			t.Fatalf("写入文件记录 %s 失败: %v", item.path, err)
		}
		if err := db.InsertFileSetEntry(ctx, fileSet.ID, lookup.ID); err != nil {
			t.Fatalf("关联版本条目 %s 失败: %v", item.path, err)
		}
	}
	return fileSet.ID
}

func TestRestoreVersionsFull(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(nil)

	base := time.Date(2026, 12, 8, 3, 0, 0, 0, time.Local)
	oldPath := filepath.Join(env.backupDir, task.ID+"_20261208_030000.zip")
	newPath := filepath.Join(env.backupDir, task.ID+"_20261208_040000.zip")
	for _, path := range []string{oldPath, newPath} {
		if err := os.WriteFile(path, []byte("zip"), 0o644); err != nil {
			t.Fatalf("写入备份文件失败: %v", err)
		}
	}
	if err := os.Chtimes(oldPath, base, base); err != nil {
		t.Fatalf("设置 mtime 失败: %v", err)
	}
	if err := os.Chtimes(newPath, base.Add(time.Hour), base.Add(time.Hour)); err != nil {
		t.Fatalf("设置 mtime 失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(env.backupDir, "other_20261208_050000.zip"), []byte("x"), 0o644); err != nil {
		t.Fatalf("写入干扰文件失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(env.backupDir, task.ID+"_20261208_060000.zip.tmp"), []byte("x"), 0o644); err != nil {
		t.Fatalf("写入临时文件失败: %v", err)
	}

	rec := doRequest(env.server, http.MethodGet, "/api/tasks/"+task.ID+"/versions")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	body := restoreWebDecode[versionsBody](t, rec)
	if !body.OK || len(body.Versions) != 2 {
		t.Fatalf("版本响应 = %+v", body)
	}
	if body.Versions[0].Name != filepath.Base(newPath) || body.Versions[1].Name != filepath.Base(oldPath) {
		t.Fatalf("版本顺序 = %+v", body.Versions)
	}
	if body.Versions[0].Kind != "full" || body.Versions[0].Size == 0 || body.Versions[0].Mtime == "" {
		t.Fatalf("版本字段不完整 = %+v", body.Versions[0])
	}
}

func TestRestoreVersionsIncremental(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	versionID := restoreWebSeedIncremental(t, env.dataDir, task.ID)

	rec := doRequest(env.server, http.MethodGet, "/api/tasks/"+task.ID+"/versions")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	body := restoreWebDecode[versionsBody](t, rec)
	if !body.OK || len(body.Versions) != 1 {
		t.Fatalf("版本响应 = %+v", body)
	}
	version := body.Versions[0]
	if version.Kind != "incremental" || version.ID != versionID {
		t.Fatalf("版本 = %+v，期望 ID %d", version, versionID)
	}
	if version.Timestamp != "2026-12-08T03:04:05Z" || version.Display == "" {
		t.Fatalf("时间字段 = %+v", version)
	}
	if version.FileCount != 3 || version.TotalSize != 12 || !version.IsFull || version.SourceOS != "windows" {
		t.Fatalf("版本统计 = %+v", version)
	}
}

func TestRestoreFilesFull(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(nil)
	version := task.ID + "_20261208_030000.zip"
	restoreWebWriteZip(t, filepath.Join(env.backupDir, version), map[string][]byte{
		"dir/b.txt":  []byte("bravo"),
		"dir2/c.txt": []byte("charlie"),
		"root.txt":   []byte("root"),
	})

	rec := doRequest(env.server, http.MethodGet,
		"/api/tasks/"+task.ID+"/files?version="+version+"&path=dir&limit=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	body := restoreWebDecode[filesBody](t, rec)
	if !body.OK || body.Total != 2 || len(body.Files) != 1 {
		t.Fatalf("文件响应 = %+v", body)
	}
	if body.Files[0].Path != "dir/b.txt" || body.Files[0].Type != "file" || body.Files[0].Size != 5 {
		t.Fatalf("文件条目 = %+v", body.Files[0])
	}
	if body.Files[0].MtimeNS == 0 {
		t.Fatalf("mtime_ns 不应为 0: %+v", body.Files[0])
	}

	rec = doRequest(env.server, http.MethodGet,
		"/api/tasks/"+task.ID+"/files?version="+version+"&path=dir&offset=1&limit=10")
	body = restoreWebDecode[filesBody](t, rec)
	if len(body.Files) != 1 || body.Files[0].Path != "dir2/c.txt" {
		t.Fatalf("第二页 = %+v", body.Files)
	}
}

func TestRestoreFilesIncremental(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	versionID := restoreWebSeedIncremental(t, env.dataDir, task.ID)

	rec := doRequest(env.server, http.MethodGet,
		"/api/tasks/"+task.ID+"/files?version="+strconv.FormatInt(versionID, 10)+"&path=dir")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	body := restoreWebDecode[filesBody](t, rec)
	if body.Total != 2 || len(body.Files) != 2 {
		t.Fatalf("文件响应 = %+v", body)
	}
	if body.Files[0].Path != "dir/a.txt" || body.Files[0].Mode != 0o644 || body.Files[0].UID != 1000 {
		t.Fatalf("文件字段 = %+v", body.Files[0])
	}
	if body.Files[0].MtimeNS != 1765000000123000000 {
		t.Fatalf("mtime_ns = %d", body.Files[0].MtimeNS)
	}

	rec = doRequest(env.server, http.MethodGet,
		"/api/tasks/"+task.ID+"/files?version="+strconv.FormatInt(versionID, 10)+"&offset=1&limit=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	body = restoreWebDecode[filesBody](t, rec)
	if body.Total != 3 || len(body.Files) != 1 || body.Files[0].Path != "dir/b.txt" {
		t.Fatalf("分页结果 = %+v", body)
	}
}

func TestRestoreSubmitProgressAndCancel(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(nil)
	version := task.ID + "_20261208_030000.zip"
	restoreWebWriteZip(t, filepath.Join(env.backupDir, version), map[string][]byte{
		"a.txt": []byte("alpha"),
	})
	env.startManager()

	restoreDir := filepath.Join(env.root, "restore")
	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/"+task.ID+"/restore", map[string]any{
		"target_dir": restoreDir,
		"conflict":   "overwrite",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	submit := restoreWebDecode[restoreSubmitBody](t, rec)
	if !submit.OK || submit.JobID == "" {
		t.Fatalf("提交响应 = %+v", submit)
	}

	deadline := time.Now().Add(5 * time.Second)
	var job restorejob.Job
	for {
		rec = doRequest(env.server, http.MethodGet, "/api/restore/"+submit.JobID)
		if rec.Code != http.StatusOK {
			t.Fatalf("查询作业状态码 = %d，响应 %s", rec.Code, rec.Body.String())
		}
		body := restoreWebDecode[restoreJobBody](t, rec)
		job = body.Job
		if job.Status == restorejob.StatusDone || job.Status == restorejob.StatusError || job.Status == restorejob.StatusCancelled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待恢复作业结束超时: %+v", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job.Status != restorejob.StatusDone {
		t.Fatalf("作业状态 = %s，错误 %s", job.Status, job.Error)
	}
	if job.Restored != 1 {
		t.Fatalf("恢复文件数 = %d", job.Restored)
	}
	data, err := os.ReadFile(filepath.Join(restoreDir, "a.txt"))
	if err != nil || string(data) != "alpha" {
		t.Fatalf("恢复文件内容 = %q, err=%v", data, err)
	}
}

func TestRestoreCancelQueuedViaAPI(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(nil)
	version := task.ID + "_20261208_030000.zip"
	restoreWebWriteZip(t, filepath.Join(env.backupDir, version), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	// 不启动 worker，作业保持排队，可以稳定验证取消接口。
	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/"+task.ID+"/restore", map[string]any{
		"target_dir": filepath.Join(env.root, "restore"),
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	submit := restoreWebDecode[restoreSubmitBody](t, rec)

	rec = doRequest(env.server, http.MethodPost, "/api/restore/"+submit.JobID+"/cancel")
	if rec.Code != http.StatusOK {
		t.Fatalf("取消状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(env.server, http.MethodGet, "/api/restore/"+submit.JobID)
	body := restoreWebDecode[restoreJobBody](t, rec)
	if body.Job.Status != restorejob.StatusCancelled {
		t.Fatalf("取消后状态 = %s", body.Job.Status)
	}

	if rec := doRequest(env.server, http.MethodPost, "/api/restore/missing/cancel"); rec.Code != http.StatusNotFound {
		t.Fatalf("取消不存在作业状态码 = %d", rec.Code)
	}
	if rec := doRequest(env.server, http.MethodGet, "/api/restore/missing"); rec.Code != http.StatusNotFound {
		t.Fatalf("查询不存在作业状态码 = %d", rec.Code)
	}
}

func TestRestoreAPIParameterErrors(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(nil)
	version := task.ID + "_20261208_030000.zip"
	restoreWebWriteZip(t, filepath.Join(env.backupDir, version), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	tests := []struct {
		name   string
		method string
		target string
		body   any
		raw    string
	}{
		{name: "恢复缺少目标", method: http.MethodPost, target: "/api/tasks/" + task.ID + "/restore", body: map[string]any{}},
		{name: "恢复非法 JSON", method: http.MethodPost, target: "/api/tasks/" + task.ID + "/restore", raw: "{"},
		{name: "文件缺少版本", method: http.MethodGet, target: "/api/tasks/" + task.ID + "/files"},
		{name: "文件负 offset", method: http.MethodGet, target: "/api/tasks/" + task.ID + "/files?version=" + version + "&offset=-1"},
		{name: "文件零 limit", method: http.MethodGet, target: "/api/tasks/" + task.ID + "/files?version=" + version + "&limit=0"},
		{name: "文件路径穿越版本", method: http.MethodGet, target: "/api/tasks/" + task.ID + "/files?version=../" + version},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rec *httptest.ResponseRecorder
			if tc.raw != "" {
				rec = doRawRequest(t, env.server, tc.method, tc.target, tc.raw)
			} else {
				rec = doJSONRequest(t, env.server, tc.method, tc.target, tc.body)
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400，响应 %s", rec.Code, rec.Body.String())
			}
			var body errorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("解析错误响应失败: %v", err)
			}
			if body.OK || body.Error == "" {
				t.Fatalf("错误响应 = %+v", body)
			}
		})
	}
}

func TestRestoreAPIsWithoutManager(t *testing.T) {
	store, err := config.Open(filepath.Join(t.TempDir(), "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server := New(Options{Bus: state.New(10), Store: store, Version: "test-version"})

	tests := []struct {
		method string
		target string
		body   any
	}{
		{method: http.MethodGet, target: "/api/tasks/task/versions"},
		{method: http.MethodGet, target: "/api/tasks/task/files?version=1"},
		{method: http.MethodPost, target: "/api/tasks/task/restore", body: map[string]any{"target_dir": "/tmp/x"}},
		{method: http.MethodGet, target: "/api/restore/job"},
		{method: http.MethodPost, target: "/api/restore/job/cancel"},
	}
	for _, tc := range tests {
		var rec *httptest.ResponseRecorder
		if tc.body != nil {
			rec = doJSONRequest(t, server, tc.method, tc.target, tc.body)
		} else {
			rec = doRequest(server, tc.method, tc.target)
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: 状态码 = %d，期望 503", tc.method, tc.target, rec.Code)
		}
	}
}

// TestRestoreStaticPageStillServed 确认新增恢复路由没有破坏静态页回退。
func TestRestoreStaticPageStillServed(t *testing.T) {
	env := restoreWebNewEnv(t)
	rec := doRequest(env.server, http.MethodGet, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("首页状态码 = %d", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	rec = doRequest(env.server, http.MethodGet, "/restore")
	if rec.Code != http.StatusOK {
		t.Fatalf("SPA 回退状态码 = %d", rec.Code)
	}
}
