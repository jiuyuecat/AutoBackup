package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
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
	if !body.OK || body.Total != 1 || body.RecordsTotal != 1 || len(body.Files) != 1 {
		t.Fatalf("文件响应 = %+v", body)
	}
	if body.Files[0].Path != "dir/b.txt" || body.Files[0].Type != "file" || body.Files[0].Size != 5 {
		t.Fatalf("文件条目 = %+v", body.Files[0])
	}
	if body.Files[0].MtimeNS == 0 {
		t.Fatalf("mtime_ns 不应为 0: %+v", body.Files[0])
	}

	// 根目录按直接子项分页：dir、dir2、root.txt，不再把 dir2 当成 dir 的子项。
	rec = doRequest(env.server, http.MethodGet,
		"/api/tasks/"+task.ID+"/files?version="+version+"&offset=1&limit=1")
	body = restoreWebDecode[filesBody](t, rec)
	if body.Total != 3 || body.RecordsTotal != 3 || len(body.Files) != 1 ||
		body.Files[0].Path != "dir2" || body.Files[0].Type != "dir" {
		t.Fatalf("根目录第二页 = %+v", body)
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
	if body.Total != 2 || body.RecordsTotal != 2 || len(body.Files) != 2 {
		t.Fatalf("文件响应 = %+v", body)
	}
	if body.Files[0].Path != "dir/a.txt" || body.Files[0].Mode != 0o644 || body.Files[0].UID != 1000 {
		t.Fatalf("文件字段 = %+v", body.Files[0])
	}
	if body.Files[0].MtimeNS != 1765000000123000000 {
		t.Fatalf("mtime_ns = %d", body.Files[0].MtimeNS)
	}

	// 根目录只有 dir 与 other.txt 两个直接子项；第二页返回 other.txt。
	rec = doRequest(env.server, http.MethodGet,
		"/api/tasks/"+task.ID+"/files?version="+strconv.FormatInt(versionID, 10)+"&offset=1&limit=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	body = restoreWebDecode[filesBody](t, rec)
	if body.Total != 2 || body.RecordsTotal != 3 || len(body.Files) != 1 ||
		body.Files[0].Path != "other.txt" {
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

func TestRestoreSubmitNotFoundAndInternalError(t *testing.T) {
	t.Run("任务不存在", func(t *testing.T) {
		env := restoreWebNewEnv(t)
		rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/missing/restore",
			map[string]any{"target_dir": filepath.Join(env.root, "restore")})
		if rec.Code != http.StatusNotFound {
			t.Fatalf("状态码 = %d，期望 404，响应 %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("管理器缺少数据目录", func(t *testing.T) {
		env := restoreWebNewEnv(t)
		task := env.createTask(nil)
		// 换成没有 DataDir 的管理器，Submit 会返回内部配置错误。
		env.server.restore = restorejob.New(restorejob.Options{Store: env.store})

		rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/"+task.ID+"/restore",
			map[string]any{"target_dir": filepath.Join(env.root, "restore")})
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("状态码 = %d，期望 500，响应 %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "缺少数据目录") {
			t.Fatalf("响应泄露了内部错误细节: %s", rec.Body.String())
		}
	})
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

// restoreWebSeedIncrementalContent 构造一个带真实 dblock 的增量版本：
// 一个普通文件 data.txt，内容为 payload，权限 0640。
func restoreWebSeedIncrementalContent(t *testing.T, env *restoreWebEnv, taskID string, payload []byte) (versionID int64) {
	t.Helper()
	ctx := context.Background()
	hash := core.HashBase64(payload)

	blockName := taskID + "_b00000000000000000000000000000000.dblock.zip"
	restoreWebWriteZip(t, filepath.Join(env.backupDir, "dblock", blockName), map[string][]byte{hash: payload})

	db, err := index.Open(filepath.Join(env.dataDir, "index", taskID+".db"))
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	const createdAt = "2026-12-08T03:04:05Z"
	filesVolume := index.RemoteVolume{
		Name: taskID + "-dlist.zip", Type: "files", Size: 10,
		State: "uploaded", CreatedAt: createdAt,
	}
	if err := db.InsertVolume(ctx, &filesVolume); err != nil {
		t.Fatalf("写入清单卷失败: %v", err)
	}
	blockVolume := index.RemoteVolume{
		Name: blockName, Type: "blocks", Size: int64(len(payload)),
		State: "uploaded", CreatedAt: createdAt,
	}
	if err := db.InsertVolume(ctx, &blockVolume); err != nil {
		t.Fatalf("写入数据卷失败: %v", err)
	}
	block := index.Block{Hash: hash, Size: int64(len(payload)), VolumeID: blockVolume.ID}
	if err := db.InsertBlock(ctx, &block); err != nil {
		t.Fatalf("写入块记录失败: %v", err)
	}
	blockSet := index.BlockSet{Length: int64(len(payload)), FullHash: hash}
	if err := db.InsertBlockSet(ctx, &blockSet); err != nil {
		t.Fatalf("写入块序列失败: %v", err)
	}
	if err := db.InsertBlockSetEntry(ctx, blockSet.ID, 0, block.ID); err != nil {
		t.Fatalf("写入块序列条目失败: %v", err)
	}

	fileSet := index.FileSet{
		VolumeID:  filesVolume.ID,
		Timestamp: createdAt,
		FileCount: 1,
		TotalSize: int64(len(payload)),
		IsFull:    true,
		SourceOS:  "linux",
	}
	if err := db.InsertFileSet(ctx, &fileSet); err != nil {
		t.Fatalf("写入版本失败: %v", err)
	}

	const mtimeNS = int64(1765000000123000000)
	metaJSON, err := json.Marshal(fsutil.Meta{
		Type: "file", Size: int64(len(payload)), MtimeNS: mtimeNS, Mode: 0o640,
	})
	if err != nil {
		t.Fatalf("编码元数据失败: %v", err)
	}
	lookup := index.FileLookup{
		Path:       "data.txt",
		Type:       "file",
		Size:       int64(len(payload)),
		MtimeNS:    mtimeNS,
		MetaHash:   "meta-data",
		MetaJSON:   string(metaJSON),
		BlocksetID: blockSet.ID,
	}
	if err := db.InsertFileLookup(ctx, &lookup); err != nil {
		t.Fatalf("写入文件记录失败: %v", err)
	}
	if err := db.InsertFileSetEntry(ctx, fileSet.ID, lookup.ID); err != nil {
		t.Fatalf("关联版本条目失败: %v", err)
	}
	return fileSet.ID
}

func TestTaskExportFull(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(nil)
	version := task.ID + "_20261208_030000.zip"
	path := filepath.Join(env.backupDir, version)
	restoreWebWriteZip(t, path, map[string][]byte{
		"a.txt": []byte("alpha"),
		"b.txt": []byte("bravo"),
	})
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取源 zip 失败: %v", err)
	}

	rec := doRequest(env.server, http.MethodGet, "/api/tasks/"+task.ID+"/export?version="+version)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/zip" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="`+version+`"` {
		t.Errorf("Content-Disposition = %q", got)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(original)) {
		t.Errorf("Content-Length = %q，期望 %d", got, len(original))
	}
	if !bytes.Equal(rec.Body.Bytes(), original) {
		t.Fatalf("导出字节与源 zip 不一致：got %d，want %d", rec.Body.Len(), len(original))
	}

	head := doRequest(env.server, http.MethodHead, "/api/tasks/"+task.ID+"/export?version="+version)
	if head.Code != http.StatusOK {
		t.Fatalf("HEAD 状态码 = %d", head.Code)
	}
	if head.Body.Len() != 0 {
		t.Fatalf("HEAD 不应返回响应体，实际 %d 字节", head.Body.Len())
	}
	if got := head.Header().Get("Content-Length"); got != strconv.Itoa(len(original)) {
		t.Errorf("HEAD Content-Length = %q，期望 %d", got, len(original))
	}
}

func TestTaskExportRejectsBusyTask(t *testing.T) {
	t.Run("任务锁被占用", func(t *testing.T) {
		env := restoreWebNewEnv(t)
		task := env.createTask(nil)
		version := task.ID + "_20261208_030000.zip"
		restoreWebWriteZip(t, filepath.Join(env.backupDir, version), map[string][]byte{"a.txt": []byte("alpha")})

		lock, err := fsutil.NewLock(filepath.Join(env.dataDir, "locks", task.ID+".lock"))
		if err != nil {
			t.Fatalf("创建任务锁失败: %v", err)
		}
		if err := lock.Lock(); err != nil {
			t.Fatalf("获取任务锁失败: %v", err)
		}
		defer func() {
			_ = lock.Unlock()
			_ = lock.Close()
		}()

		rec := doRequest(env.server, http.MethodGet,
			"/api/tasks/"+task.ID+"/export?version="+version)
		if rec.Code != http.StatusConflict {
			t.Fatalf("任务锁被占用时导出状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("已有恢复作业", func(t *testing.T) {
		env := restoreWebNewEnv(t)
		task := env.createTask(nil)
		version := task.ID + "_20261208_030000.zip"
		restoreWebWriteZip(t, filepath.Join(env.backupDir, version), map[string][]byte{"a.txt": []byte("alpha")})

		if _, _, err := env.manager.Submit(restorejob.SubmitRequest{
			TaskID:    task.ID,
			TargetDir: filepath.Join(env.root, "restore"),
		}); err != nil {
			t.Fatalf("提交恢复作业失败: %v", err)
		}

		rec := doRequest(env.server, http.MethodGet,
			"/api/tasks/"+task.ID+"/export?version="+version)
		if rec.Code != http.StatusConflict {
			t.Fatalf("存在恢复作业时导出状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
		}
	})
}

func TestTaskExportIncremental(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	payload := []byte("incremental export content")
	versionID := restoreWebSeedIncrementalContent(t, env, task.ID, payload)

	rec := doRequest(env.server, http.MethodGet,
		"/api/tasks/"+task.ID+"/export?version_id="+strconv.FormatInt(versionID, 10))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/zip" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}

	filesetTime, err := time.Parse(time.RFC3339, "2026-12-08T03:04:05Z")
	if err != nil {
		t.Fatalf("解析测试时间失败: %v", err)
	}
	wantName := task.ID + "_" + filesetTime.Local().Format("20060102_150405") + ".zip"
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="`+wantName+`"` {
		t.Errorf("Content-Disposition = %q，期望 %q", got, `attachment; filename="`+wantName+`"`)
	}

	reader, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("响应不是合法 zip: %v", err)
	}
	entries := make(map[string]*zip.File, len(reader.File))
	for _, file := range reader.File {
		entries[file.Name] = file
	}
	file, ok := entries["data.txt"]
	if !ok {
		t.Fatalf("导出 zip 缺少 data.txt，实际条目 %v", entryNames(entries))
	}
	rc, err := file.Open()
	if err != nil {
		t.Fatalf("打开 data.txt 失败: %v", err)
	}
	content, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("读取 data.txt 失败: %v", err)
	}
	if !bytes.Equal(content, payload) {
		t.Errorf("data.txt 内容 = %q，期望 %q", content, payload)
	}
	if file.Mode().Perm() != 0o640 {
		t.Errorf("data.txt 权限 = %04o，期望 0640", file.Mode().Perm())
	}

	// version_id=0 表示最新版本。
	latest := doRequest(env.server, http.MethodGet, "/api/tasks/"+task.ID+"/export?version_id=0")
	if latest.Code != http.StatusOK {
		t.Fatalf("最新版本状态码 = %d，响应 %s", latest.Code, latest.Body.String())
	}
	if _, err := zip.NewReader(bytes.NewReader(latest.Body.Bytes()), int64(latest.Body.Len())); err != nil {
		t.Fatalf("最新版本响应不是合法 zip: %v", err)
	}
}

func entryNames(entries map[string]*zip.File) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func TestTaskExportErrors(t *testing.T) {
	env := restoreWebNewEnv(t)
	fullTask := env.createTask(nil)
	version := fullTask.ID + "_20261208_030000.zip"
	restoreWebWriteZip(t, filepath.Join(env.backupDir, version), map[string][]byte{"a.txt": []byte("a")})

	incTask := env.createTask(func(task *config.Task) {
		task.ID = "inc"
		task.Type = config.TaskTypeIncremental
	})
	incVersion := restoreWebSeedIncrementalContent(t, env, incTask.ID, []byte("data"))

	tests := []struct {
		name   string
		method string
		target string
		status int
	}{
		{"全量缺少版本", http.MethodGet, "/api/tasks/" + fullTask.ID + "/export", http.StatusBadRequest},
		{"全量版本路径穿越", http.MethodGet, "/api/tasks/" + fullTask.ID + "/export?version=../" + version, http.StatusBadRequest},
		{"全量版本不存在", http.MethodGet, "/api/tasks/" + fullTask.ID + "/export?version=" + fullTask.ID + "_20990101_000000.zip", http.StatusNotFound},
		{"增量缺少版本", http.MethodGet, "/api/tasks/" + incTask.ID + "/export", http.StatusBadRequest},
		{"增量版本非数字", http.MethodGet, "/api/tasks/" + incTask.ID + "/export?version_id=abc", http.StatusBadRequest},
		{"增量版本负数", http.MethodGet, "/api/tasks/" + incTask.ID + "/export?version_id=-1", http.StatusBadRequest},
		{"增量版本不存在", http.MethodGet, "/api/tasks/" + incTask.ID + "/export?version_id=9999", http.StatusNotFound},
		{"任务不存在", http.MethodGet, "/api/tasks/missing/export?version_id=0", http.StatusNotFound},
		{"方法不允许", http.MethodPost, "/api/tasks/" + fullTask.ID + "/export?version=" + version, http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(env.server, tc.method, tc.target)
			if rec.Code != tc.status {
				t.Fatalf("状态码 = %d，期望 %d，响应 %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == http.StatusMethodNotAllowed {
				return
			}
			var body errorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("解析错误响应失败: %v，响应 %s", err, rec.Body.String())
			}
			if body.OK || body.Error == "" {
				t.Fatalf("错误响应 = %+v", body)
			}
		})
	}

	// 未配置恢复管理器时，增量导出返回 503。
	store, err := config.Open(filepath.Join(t.TempDir(), "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UTC().Format(time.RFC3339)
	noManagerTask := config.Task{
		ID: incTask.ID, Name: "inc", Type: config.TaskTypeIncremental,
		SourcePath: env.root, TargetPath: env.backupDir,
		Schedule: "23:59", ScheduleDays: "all",
		CompressionLevel: 6, Blocksize: 1 << 20, DblockSize: 8 << 20,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateTask(context.Background(), &noManagerTask); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	server := New(Options{Bus: state.New(10), Store: store, Version: "test-version"})
	rec := doRequest(server, http.MethodGet, "/api/tasks/"+incTask.ID+"/export?version_id="+strconv.FormatInt(incVersion, 10))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("无管理器状态码 = %d，期望 503", rec.Code)
	}
}

// TestTaskRestoreIgnoresForeignSourceID 确认普通任务恢复不会采用请求体里伪造的
// 自定义恢复源，仍然以 URL 中的任务为唯一来源。
func TestTaskRestoreIgnoresForeignSourceID(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "alpha"
	})

	foreignDir := filepath.Join(env.root, "foreign")
	restoreWebWriteZip(t, filepath.Join(foreignDir, "foreign_20260101_010203.zip"),
		map[string][]byte{"a.txt": []byte("x")})
	info, err := env.manager.ScanCustomSource(context.Background(), foreignDir)
	if err != nil {
		t.Fatalf("扫描自定义恢复源失败: %v", err)
	}

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/"+task.ID+"/restore", map[string]any{
		"target_dir": filepath.Join(env.root, "restore"),
		"source_id":  info.ID,
	})
	// 普通任务的备份目录为空，正确行为是 400；若伪造 source_id 生效则会
	// 使用外部恢复源并返回 202。
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400，响应 %s", rec.Code, rec.Body.String())
	}
	body := restoreWebDecode[errorBody](t, rec)
	if body.OK || !strings.Contains(body.Error, "没有可恢复的全量备份文件") {
		t.Fatalf("错误响应 = %+v", body)
	}
}

// TestTaskFilesIncrementalCacheHit 验证同一目录翻页命中缓存后不再依赖索引库。
func TestTaskFilesIncrementalCacheHit(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc-cache"
		task.Type = config.TaskTypeIncremental
	})
	versionID := restoreWebSeedIncremental(t, env.dataDir, task.ID)
	target := "/api/tasks/" + task.ID + "/files?version=" + strconv.FormatInt(versionID, 10) + "&path=dir"

	rec := doRequest(env.server, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次请求状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	first := restoreWebDecode[filesBody](t, rec)
	if len(first.Files) != 2 || first.Total != 2 || first.RecordsTotal != 2 {
		t.Fatalf("首次响应 = %+v", first)
	}

	// 缓存命中时不应再打开/检查索引库：删掉 DB 与边文件后仍应成功。
	dbPath := filepath.Join(env.dataDir, "index", task.ID+".db")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(dbPath + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatalf("删除索引库%s失败: %v", suffix, err)
		}
	}

	rec = doRequest(env.server, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("缓存命中请求状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	second := restoreWebDecode[filesBody](t, rec)
	if len(second.Files) != len(first.Files) || second.Total != first.Total || second.RecordsTotal != first.RecordsTotal {
		t.Fatalf("缓存命中响应 = %+v，首次 = %+v", second, first)
	}
}

// TestTaskFilesCacheInvalidatedByVersionDelete 验证删除版本会主动清掉该任务缓存。
func TestTaskFilesCacheInvalidatedByVersionDelete(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc-invalidate"
		task.Type = config.TaskTypeIncremental
	})
	versions := seedIncrementalVersions(t, env, task.ID, 2)
	latest := versions[1].id
	target := "/api/tasks/" + task.ID + "/files?version=" + strconv.FormatInt(latest, 10)

	rec := doRequest(env.server, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次请求状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}

	rec = doRequest(env.server, http.MethodPost,
		"/api/tasks/"+task.ID+"/versions/"+strconv.FormatInt(versions[0].id, 10)+"/delete")
	if rec.Code != http.StatusOK {
		t.Fatalf("删除版本状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}

	dbPath := filepath.Join(env.dataDir, "index", task.ID+".db")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(dbPath + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatalf("删除索引库%s失败: %v", suffix, err)
		}
	}
	rec = doRequest(env.server, http.MethodGet, target)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("删除版本后缓存未失效，状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
}

// TestTaskFilesFullCacheInvalidatesOnZipChange 验证全量 zip 签名变化后重新解析。
func TestTaskFilesFullCacheInvalidatesOnZipChange(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(nil)
	version := task.ID + "_20261208_030000.zip"
	zipPath := filepath.Join(env.backupDir, version)
	restoreWebWriteZip(t, zipPath, map[string][]byte{"a.txt": []byte("a")})
	target := "/api/tasks/" + task.ID + "/files?version=" + version

	rec := doRequest(env.server, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次请求状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	first := restoreWebDecode[filesBody](t, rec)
	if len(first.Files) != 1 || first.Files[0].Path != "a.txt" {
		t.Fatalf("首次响应 = %+v", first)
	}

	restoreWebWriteZip(t, zipPath, map[string][]byte{"b.txt": []byte("bravo-bravo")})
	rec = doRequest(env.server, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("zip 变化后请求状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	second := restoreWebDecode[filesBody](t, rec)
	if len(second.Files) != 1 || second.Files[0].Path != "b.txt" {
		t.Fatalf("zip 变化后仍返回旧缓存: %+v", second)
	}
}

// restoreWebAddIncrementalVersion 在同一索引库中追加一个新版本，用于验证
// version=0 的缓存 key 会随最新 fileset 变化。
func restoreWebAddIncrementalVersion(t *testing.T, dataDir, taskID string, seq int, paths []string) {
	t.Helper()
	dbPath := filepath.Join(dataDir, "index", taskID+".db")
	db, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	name := taskID + "-v" + strconv.Itoa(seq) + ".dlist.zip"
	volume := &index.RemoteVolume{
		Name:      name,
		Type:      "files",
		Size:      10,
		State:     "uploaded",
		CreatedAt: "2026-12-09T03:04:05Z",
	}
	if err := db.InsertVolume(ctx, volume); err != nil {
		t.Fatalf("写入卷失败: %v", err)
	}
	fileSet := &index.FileSet{
		VolumeID:  volume.ID,
		Timestamp: "2026-12-09T03:04:05Z",
		FileCount: int64(len(paths)),
		TotalSize: int64(len(paths) * 10),
		IsFull:    false,
		SourceOS:  "windows",
	}
	if err := db.InsertFileSet(ctx, fileSet); err != nil {
		t.Fatalf("写入版本失败: %v", err)
	}
	for _, path := range paths {
		lookup := &index.FileLookup{
			Path:     path,
			Type:     "file",
			Size:     10,
			MtimeNS:  1765000000123000000,
			MetaHash: "meta-" + path,
		}
		if err := db.InsertFileLookup(ctx, lookup); err != nil {
			t.Fatalf("写入文件记录 %s 失败: %v", path, err)
		}
		if err := db.InsertFileSetEntry(ctx, fileSet.ID, lookup.ID); err != nil {
			t.Fatalf("关联文件 %s 失败: %v", path, err)
		}
	}
}

func TestTaskFilesLatestVersionUsesResolvedCacheKey(t *testing.T) {
	env := restoreWebNewEnv(t)
	task := env.createTask(func(task *config.Task) {
		task.ID = "inc-latest"
		task.Type = config.TaskTypeIncremental
	})
	restoreWebSeedIncremental(t, env.dataDir, task.ID)
	target := "/api/tasks/" + task.ID + "/files?version=0&path=dir"

	rec := doRequest(env.server, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次请求状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	first := restoreWebDecode[filesBody](t, rec)
	if len(first.Files) != 2 {
		t.Fatalf("首次响应 = %+v", first)
	}

	restoreWebAddIncrementalVersion(t, env.dataDir, task.ID, 2, []string{"dir/new.txt"})

	rec = doRequest(env.server, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("新版本请求状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	second := restoreWebDecode[filesBody](t, rec)
	if len(second.Files) != 1 || second.Files[0].Path != "dir/new.txt" {
		t.Fatalf("version=0 仍返回旧缓存: %+v", second)
	}
}
