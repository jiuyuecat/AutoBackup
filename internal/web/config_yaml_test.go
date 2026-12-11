package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/config"

	"gopkg.in/yaml.v3"
)

// seedTask 直接写库，绕过 HTTP 层，便于准备导出数据。
func seedTask(t *testing.T, store *config.Store, task config.Task) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	task.CreatedAt = now
	task.UpdatedAt = now
	if err := store.CreateTask(t.Context(), &task); err != nil {
		t.Fatalf("创建测试任务 %s 失败: %v", task.ID, err)
	}
}

func sampleConfigTask(t *testing.T, id, typ string) config.Task {
	t.Helper()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	task := config.Task{
		ID:               id,
		Name:             "任务 " + id,
		Type:             typ,
		Enabled:          true,
		SourcePath:       source,
		TargetPath:       target,
		Depth:            2,
		Schedule:         "02:00",
		ScheduleDays:     "1,3,5",
		CompressionLevel: 6,
		AutoDelete:       true,
		KeepCount:        3,
		Blocksize:        1048576,
		DblockSize:       52428800,
		Filters: []config.Filter{
			{Kind: config.FilterKindExclude, Pattern: `(?i)\.tmp$`, Ord: 10},
			{Kind: config.FilterKindInclude, Pattern: `(?i)\.dat$`, Ord: 20},
		},
	}
	if typ == config.TaskTypeIncremental {
		task.KeepVersions = 2
		task.KeepTime = "30d"
	}
	return task
}

func doYAMLRequest(t *testing.T, s *Server, method, target, body, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeImport(t *testing.T, rec *httptest.ResponseRecorder) configImportBody {
	t.Helper()
	var body configImportBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析导入响应失败: %v，响应 %s", err, rec.Body.String())
	}
	return body
}

func TestConfigExportStructure(t *testing.T) {
	srv, store := newStoreEnv(t)
	seedTask(t, store, sampleConfigTask(t, "alpha", config.TaskTypeFull))
	seedTask(t, store, sampleConfigTask(t, "beta", config.TaskTypeIncremental))

	rec := doRequest(srv, http.MethodGet, "/api/config/export")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/yaml; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	wantDisposition := `attachment; filename="autobackup-tasks.yaml"`
	if got := rec.Header().Get("Content-Disposition"); got != wantDisposition {
		t.Errorf("Content-Disposition = %q，期望 %q", got, wantDisposition)
	}

	var doc configFile
	if err := yaml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("导出的 YAML 无法解析: %v\n%s", err, rec.Body.String())
	}
	if doc.Version != 1 {
		t.Errorf("version = %d", doc.Version)
	}
	if len(doc.Tasks) != 2 {
		t.Fatalf("tasks 数量 = %d，期望 2", len(doc.Tasks))
	}
	if doc.Tasks[0].ID != "alpha" || doc.Tasks[1].ID != "beta" {
		t.Errorf("导出顺序 = %s, %s，期望按 id 升序", doc.Tasks[0].ID, doc.Tasks[1].ID)
	}
	full := doc.Tasks[0]
	if full.Type != "full" || full.SourcePath == "" || full.TargetPath == "" {
		t.Errorf("full 任务字段缺失: %+v", full)
	}
	if len(full.Filters) != 2 || full.Filters[0].Kind != "exclude" || full.Filters[1].Kind != "include" {
		t.Errorf("过滤器未按顺序导出: %+v", full.Filters)
	}
	if !strings.Contains(rec.Body.String(), "source_path:") || !strings.Contains(rec.Body.String(), "dblock_size:") {
		t.Errorf("导出 YAML 缺少 snake_case 字段:\n%s", rec.Body.String())
	}
}

func TestConfigImportRoundTrip(t *testing.T) {
	srcServer, srcStore := newStoreEnv(t)
	seedTask(t, srcStore, sampleConfigTask(t, "alpha", config.TaskTypeFull))
	seedTask(t, srcStore, sampleConfigTask(t, "beta", config.TaskTypeIncremental))

	exported := doRequest(srcServer, http.MethodGet, "/api/config/export")
	if exported.Code != http.StatusOK {
		t.Fatalf("导出状态码 = %d", exported.Code)
	}

	dstServer, dstStore := newStoreEnv(t)
	rec := doYAMLRequest(t, dstServer, http.MethodPost, "/api/config/import", exported.Body.String(), "application/yaml")
	if rec.Code != http.StatusOK {
		t.Fatalf("导入状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	body := decodeImport(t, rec)
	if !body.OK || len(body.Errors) != 0 {
		t.Fatalf("导入结果异常: %+v", body)
	}
	if len(body.Imported) != 2 {
		t.Fatalf("imported 数量 = %d，期望 2", len(body.Imported))
	}
	for _, item := range body.Imported {
		if item.Action != "created" {
			t.Errorf("首次导入 action = %q，期望 created", item.Action)
		}
	}

	full, err := dstStore.GetTask(t.Context(), "alpha")
	if err != nil {
		t.Fatalf("导入后的 full 任务不存在: %v", err)
	}
	if full.Type != config.TaskTypeFull || full.Name != "任务 alpha" || full.ScheduleDays != "1,3,5" {
		t.Errorf("full 任务字段不一致: %+v", full)
	}
	if full.KeepTime != "" || full.KeepVersions != 0 {
		t.Errorf("全量任务不应保留增量字段: keep_time=%q keep_versions=%d", full.KeepTime, full.KeepVersions)
	}
	if len(full.Filters) != 2 || full.Filters[0].Kind != "exclude" || full.Filters[0].Ord != 10 ||
		full.Filters[1].Kind != "include" || full.Filters[1].Ord != 20 {
		t.Errorf("过滤器 round-trip 不一致: %+v", full.Filters)
	}
	incr, err := dstStore.GetTask(t.Context(), "beta")
	if err != nil {
		t.Fatalf("导入后的增量任务不存在: %v", err)
	}
	if incr.KeepVersions != 2 || incr.KeepTime != "30d" || incr.Blocksize != 1048576 {
		t.Errorf("增量任务字段不一致: %+v", incr)
	}

	createdAt := full.CreatedAt
	time.Sleep(1100 * time.Millisecond) // 确保第二次导入的 now 与首次不同。

	again := doYAMLRequest(t, dstServer, http.MethodPost, "/api/config/import", exported.Body.String(), "application/yaml")
	if again.Code != http.StatusOK {
		t.Fatalf("重复导入状态码 = %d，响应 %s", again.Code, again.Body.String())
	}
	body = decodeImport(t, again)
	if len(body.Imported) != 2 || len(body.Errors) != 0 {
		t.Fatalf("重复导入结果异常: %+v", body)
	}
	for _, item := range body.Imported {
		if item.Action != "updated" {
			t.Errorf("重复导入 action = %q，期望 updated", item.Action)
		}
	}
	updated, err := dstStore.GetTask(t.Context(), "alpha")
	if err != nil {
		t.Fatalf("重复导入后任务不存在: %v", err)
	}
	if updated.CreatedAt != createdAt {
		t.Errorf("更新任务改变了 created_at: %q -> %q", createdAt, updated.CreatedAt)
	}
}

func TestConfigImportPartialFailure(t *testing.T) {
	srv, store := newStoreEnv(t)
	valid := sampleConfigTask(t, "ok-task", config.TaskTypeFull)
	invalid := sampleConfigTask(t, "bad/task", config.TaskTypeFull)

	doc := configFile{Version: 1, Tasks: []configTaskYAML{
		taskToYAML(valid),
		taskToYAML(invalid),
	}}
	data, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatalf("生成 YAML 失败: %v", err)
	}

	rec := doYAMLRequest(t, srv, http.MethodPost, "/api/config/import", string(data), "application/yaml")
	if rec.Code != http.StatusOK {
		t.Fatalf("部分失败状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	body := decodeImport(t, rec)
	if len(body.Imported) != 1 || body.Imported[0].ID != "ok-task" || body.Imported[0].Action != "created" {
		t.Errorf("imported = %+v", body.Imported)
	}
	if len(body.Errors) != 1 || body.Errors[0].ID != "bad/task" || body.Errors[0].Error == "" {
		t.Errorf("errors = %+v", body.Errors)
	}
	if _, err := store.GetTask(t.Context(), "ok-task"); err != nil {
		t.Errorf("有效任务未写入: %v", err)
	}
	if _, err := store.GetTask(t.Context(), "bad/task"); err == nil {
		t.Error("非法任务不应写入")
	}
}

func TestConfigImportRejectsBadPayload(t *testing.T) {
	srv, _ := newStoreEnv(t)

	cases := []struct {
		name string
		body string
		code int
	}{
		{"parse error", "tasks: [", http.StatusBadRequest},
		{"missing version", "tasks:\n  - id: a\n", http.StatusBadRequest},
		{"wrong version", "version: 2\ntasks:\n  - id: a\n", http.StatusBadRequest},
		{"empty tasks", "version: 1\ntasks: []\n", http.StatusBadRequest},
		{"null tasks", "version: 1\ntasks: null\n", http.StatusBadRequest},
		{"too large", "version: 1\ntasks: []\n#" + strings.Repeat("x", maxBodyBytes), http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doYAMLRequest(t, srv, http.MethodPost, "/api/config/import", tc.body, "text/yaml")
			if rec.Code != tc.code {
				t.Fatalf("状态码 = %d，期望 %d，响应 %s", rec.Code, tc.code, rec.Body.String())
			}
		})
	}

	rec := doRequest(srv, http.MethodGet, "/api/config/import")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET 导入状态码 = %d，期望 405", rec.Code)
	}
}

func TestConfigImportAcceptsPlainContentType(t *testing.T) {
	srv, _ := newStoreEnv(t)
	valid := taskToYAML(sampleConfigTask(t, "plain-task", config.TaskTypeIncremental))
	doc := configFile{Version: 1, Tasks: []configTaskYAML{valid}}
	data, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatalf("生成 YAML 失败: %v", err)
	}
	rec := doYAMLRequest(t, srv, http.MethodPost, "/api/config/import", string(data), "text/plain")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	body := decodeImport(t, rec)
	if len(body.Imported) != 1 || body.Imported[0].Action != "created" {
		t.Errorf("imported = %+v", body.Imported)
	}
}

func TestConfigImportAppliesDefaults(t *testing.T) {
	srv, store := newStoreEnv(t)
	source := t.TempDir()
	target := t.TempDir()
	body := "version: 1\ntasks:\n" +
		"  - id: yaml-defaults\n" +
		"    name: YAML 默认值\n" +
		"    type: incremental\n" +
		"    source_path: " + source + "\n" +
		"    target_path: " + target + "\n" +
		"    schedule: \"02:00\"\n"
	rec := doYAMLRequest(t, srv, http.MethodPost, "/api/config/import", body, "application/yaml")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	imported := decodeImport(t, rec)
	if len(imported.Imported) != 1 || len(imported.Errors) != 0 {
		t.Fatalf("导入结果 = %+v", imported)
	}
	task, err := store.GetTask(t.Context(), "yaml-defaults")
	if err != nil {
		t.Fatalf("读取导入任务失败: %v", err)
	}
	if !task.Enabled || task.CompressionLevel != defaultTaskCompressionLevel ||
		task.Blocksize != defaultTaskBlocksize || task.DblockSize != defaultTaskDblockSize ||
		task.ScheduleDays != defaultTaskScheduleDays {
		t.Errorf("YAML 导入默认值未生效: %+v", task)
	}
}

func TestConfigImportNormalizesSchedule(t *testing.T) {
	srv, store := newStoreEnv(t)
	source := t.TempDir()
	target := t.TempDir()
	body := "version: 1\ntasks:\n" +
		"  - id: yaml-schedule\n" +
		"    name: YAML 调度规范化\n" +
		"    type: incremental\n" +
		"    source_path: " + source + "\n" +
		"    target_path: " + target + "\n" +
		"    schedule: \" 20:00 , 08:00 , 08:00 \"\n"
	rec := doYAMLRequest(t, srv, http.MethodPost, "/api/config/import", body, "application/yaml")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	imported := decodeImport(t, rec)
	if len(imported.Imported) != 1 || len(imported.Errors) != 0 {
		t.Fatalf("导入结果 = %+v", imported)
	}
	task, err := store.GetTask(t.Context(), "yaml-schedule")
	if err != nil {
		t.Fatalf("读取导入任务失败: %v", err)
	}
	// 与 POST/PUT /api/tasks 对等：乱序、带空格、重复的时间点落库为升序去重。
	if task.Schedule != "08:00,20:00" {
		t.Fatalf("导入后落库 schedule = %q，期望 %q", task.Schedule, "08:00,20:00")
	}
}

func TestConfigExportImportStoreUnavailable(t *testing.T) {
	srv := New(Options{})
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/config/export"},
		{http.MethodPost, "/api/config/import"},
	} {
		rec := doYAMLRequest(t, srv, tc.method, tc.path, "version: 1\ntasks: []", "text/yaml")
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s 状态码 = %d，期望 503", tc.method, tc.path, rec.Code)
		}
	}
}
