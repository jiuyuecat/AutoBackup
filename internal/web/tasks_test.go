package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/scheduler"
	"autobackup/internal/state"
)

// blockingRunner 在 RunTask 中阻塞，直到 context 取消或 release 关闭；
// 用于验证 running/queued 状态、取消与删除冲突。
type blockingRunner struct {
	started chan string
	release chan struct{}

	mu   sync.Mutex
	runs int
}

func (r *blockingRunner) RunTask(ctx context.Context, task config.Task) error {
	r.mu.Lock()
	r.runs++
	r.mu.Unlock()

	select {
	case r.started <- task.ID:
	default:
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.release:
		return nil
	}
}

// taskEnv 组合真实 SQLite、状态总线与调度器，测试结束后按 LIFO 关闭。
type taskEnv struct {
	t      *testing.T
	store  *config.Store
	bus    *state.Bus
	sched  *scheduler.Scheduler
	runner *blockingRunner
	server *Server

	started bool
}

func newTaskEnv(t *testing.T) *taskEnv {
	t.Helper()
	store, err := config.Open(filepath.Join(t.TempDir(), "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	runner := &blockingRunner{
		started: make(chan string, 32),
		release: make(chan struct{}),
	}
	sched := scheduler.New(scheduler.Options{
		Store:  store,
		Runner: runner,
		Tick:   10 * time.Millisecond,
		Reload: 10 * time.Millisecond,
	})
	bus := state.New(20)
	env := &taskEnv{
		t:      t,
		store:  store,
		bus:    bus,
		sched:  sched,
		runner: runner,
		server: New(Options{Bus: bus, Store: store, Sched: sched, Version: "test-version"}),
	}
	return env
}

// startScheduler 启动调度器；必须在创建测试任务之后调用，保证任务被加载。
func (e *taskEnv) startScheduler() {
	e.t.Helper()
	if e.started {
		e.t.Fatal("调度器已启动")
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := e.sched.Start(ctx); err != nil {
		cancel()
		e.t.Fatalf("启动调度器失败: %v", err)
	}
	e.started = true
	e.t.Cleanup(func() {
		cancel()
		e.sched.Wait()
	})
}

func sampleTask(id, source, target string) taskDTO {
	return taskDTO{
		ID:               id,
		Name:             "任务 " + id,
		Type:             config.TaskTypeFull,
		Enabled:          boolPtr(true),
		SourcePath:       source,
		TargetPath:       target,
		Depth:            1,
		Schedule:         "02:00",
		ScheduleDays:     "all",
		CompressionLevel: 6,
		AutoDelete:       true,
		KeepCount:        3,
		Blocksize:        1048576,
		DblockSize:       52428800,
	}
}

func (e *taskEnv) createTaskWith(id string, mutate func(*taskDTO)) taskDTO {
	e.t.Helper()
	dto := sampleTask(id, e.t.TempDir(), e.t.TempDir())
	if mutate != nil {
		mutate(&dto)
	}
	rec := doJSONRequest(e.t, e.server, http.MethodPost, "/api/tasks", dto)
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("创建任务 %s 状态码 = %d，期望 201，响应 %s", id, rec.Code, rec.Body.String())
	}
	return decodeTaskBody(e.t, rec)
}

func (e *taskEnv) createTask(id string) taskDTO {
	return e.createTaskWith(id, nil)
}

// futureSchedule 返回两小时后的固定时刻，避免测试撞上真实计划时间被自动触发。
func futureSchedule() string {
	at := time.Now().Add(2 * time.Hour)
	return fmt.Sprintf("%02d:%02d", at.Hour(), at.Minute())
}

func doJSONRequest(t *testing.T, s *Server, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("编码请求体失败: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func doRawRequest(t *testing.T, s *Server, method, target, raw string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(raw))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeTaskBody(t *testing.T, rec *httptest.ResponseRecorder) taskDTO {
	t.Helper()
	var body taskBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析任务响应失败: %v，响应 %s", err, rec.Body.String())
	}
	if !body.OK {
		t.Fatalf("任务响应 ok=false: %s", rec.Body.String())
	}
	return body.Task
}

func decodeValidationError(t *testing.T, rec *httptest.ResponseRecorder) validationErrorBody {
	t.Helper()
	var body validationErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析错误响应失败: %v，响应 %s", err, rec.Body.String())
	}
	if body.OK {
		t.Fatalf("错误响应 ok=true: %s", rec.Body.String())
	}
	return body
}

func waitRunnerStarted(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-timeout:
			t.Fatalf("3s 内未等到任务 %s 开始运行", want)
		}
	}
}

func TestTaskCRUDRoundTrip(t *testing.T) {
	env := newTaskEnv(t)
	source := t.TempDir()
	target := t.TempDir()

	input := sampleTask("alpha", source, target)
	input.CreatedAt = "2020-01-02T03:04:05Z"
	input.Filters = []filterDTO{
		{Kind: config.FilterKindInclude, Pattern: `\.txt$`},
		{Kind: config.FilterKindExclude, Pattern: `(?i)\.tmp$`},
	}

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks", input)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/tasks 状态码 = %d，期望 201，响应 %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q，期望 no-store", got)
	}
	created := decodeTaskBody(t, rec)
	if created.ID != "alpha" || created.Name != "任务 alpha" || created.Type != config.TaskTypeFull {
		t.Errorf("新建任务字段不正确: %+v", created)
	}
	if created.Enabled == nil || !*created.Enabled || !created.AutoDelete || created.KeepCount != 3 {
		t.Errorf("新建任务布尔/数值字段不正确: %+v", created)
	}
	if created.SourcePath != source || created.TargetPath != target {
		t.Errorf("路径字段 = %q / %q，期望 %q / %q", created.SourcePath, created.TargetPath, source, target)
	}
	if created.CreatedAt != "2020-01-02T03:04:05Z" {
		t.Errorf("created_at = %q", created.CreatedAt)
	}
	if created.UpdatedAt == "" {
		t.Error("updated_at 不应为空")
	}
	if created.Status != "idle" {
		t.Errorf("status = %q，期望 idle", created.Status)
	}
	if len(created.Filters) != 2 || created.Filters[1].Pattern != `(?i)\.tmp$` {
		t.Errorf("filters = %+v", created.Filters)
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/tasks", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tasks 状态码 = %d", rec.Code)
	}
	var list tasksBody
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("解析任务列表失败: %v", err)
	}
	if !list.OK || len(list.Tasks) != 1 || list.Tasks[0].ID != "alpha" {
		t.Fatalf("任务列表 = %+v", list)
	}
	if len(list.Tasks[0].Filters) != 2 {
		t.Errorf("任务列表 filters = %+v", list.Tasks[0].Filters)
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/alpha", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tasks/alpha 状态码 = %d", rec.Code)
	}
	if got := decodeTaskBody(t, rec); got.CreatedAt != created.CreatedAt {
		t.Errorf("详情 created_at = %q，期望 %q", got.CreatedAt, created.CreatedAt)
	}

	update := created
	update.ID = "hijack"
	update.Name = "改名了"
	update.CreatedAt = "1999-01-01T00:00:00Z"
	update.UpdatedAt = "2021-02-03T04:05:06Z"
	update.Filters = []filterDTO{{Kind: config.FilterKindExclude, Pattern: "cache"}}
	rec = doJSONRequest(t, env.server, http.MethodPut, "/api/tasks/alpha", update)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/tasks/alpha 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	updated := decodeTaskBody(t, rec)
	if updated.ID != "alpha" {
		t.Errorf("URL 中的任务 ID 未覆盖 body: %q", updated.ID)
	}
	if updated.Name != "改名了" {
		t.Errorf("name = %q", updated.Name)
	}
	if updated.CreatedAt != "2020-01-02T03:04:05Z" {
		t.Errorf("created_at 未保留: %q", updated.CreatedAt)
	}
	if updated.UpdatedAt != "2021-02-03T04:05:06Z" {
		t.Errorf("updated_at = %q", updated.UpdatedAt)
	}
	if len(updated.Filters) != 1 || updated.Filters[0].Pattern != "cache" {
		t.Errorf("更新后 filters = %+v", updated.Filters)
	}

	if rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/hijack", nil); rec.Code != http.StatusNotFound {
		t.Errorf("body ID 不应被创建，GET 状态码 = %d", rec.Code)
	}

	rec = doJSONRequest(t, env.server, http.MethodPost, "/api/tasks", input)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("重复创建状态码 = %d，期望 400", rec.Code)
	}
	if body := decodeValidationError(t, rec); body.Field != "id" || body.Step != 1 {
		t.Errorf("重复创建错误 = %+v", body)
	}

	rec = doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/alpha", nil); rec.Code != http.StatusNotFound {
		t.Errorf("删除后 GET 状态码 = %d，期望 404", rec.Code)
	}
	if rec := doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha", nil); rec.Code != http.StatusNotFound {
		t.Errorf("再次 DELETE 状态码 = %d，期望 404", rec.Code)
	}
}

func TestTaskCreateAllowsMissingTarget(t *testing.T) {
	// 参考实现只在运行备份时 mkdir 目标目录，因此创建任务不要求目标已存在。
	env := newTaskEnv(t)
	source := t.TempDir()
	target := filepath.Join(t.TempDir(), "not-created-yet")

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks",
		sampleTask("missing-target", source, target))
	if rec.Code != http.StatusCreated {
		t.Fatalf("目标不存在时创建状态码 = %d，期望 201，响应 %s", rec.Code, rec.Body.String())
	}
	if got := decodeTaskBody(t, rec).TargetPath; got != target {
		t.Errorf("target_path = %q，期望 %q", got, target)
	}
}

func TestTaskCreateValidation(t *testing.T) {
	env := newTaskEnv(t)

	tests := []struct {
		name   string
		mutate func(t *testing.T, dto *taskDTO)
		field  string
		step   int
	}{
		{
			name:   "相对源路径",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.SourcePath = "relative/source" },
			field:  "source_path",
			step:   2,
		},
		{
			name:   "相对目标路径",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.TargetPath = "relative/target" },
			field:  "target_path",
			step:   3,
		},
		{
			name:   "目标路径是文件",
			mutate: func(t *testing.T, dto *taskDTO) { dto.TargetPath = filepath.Join(dto.SourcePath, "file.txt") },
			field:  "target_path",
			step:   3,
		},
		{
			name:   "非法任务类型",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.Type = "hybrid" },
			field:  "type",
			step:   1,
		},
		{
			name:   "空任务 ID",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.ID = "" },
			field:  "id",
			step:   1,
		},
		{
			name:   "空名称",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.Name = "   " },
			field:  "name",
			step:   1,
		},
		{
			name:   "非法计划",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.Schedule = "25:00" },
			field:  "schedule",
			step:   4,
		},
		{
			name:   "非法星期",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.ScheduleDays = "1,8" },
			field:  "schedule_days",
			step:   4,
		},
		{
			name: "非法过滤器正则",
			mutate: func(_ *testing.T, dto *taskDTO) {
				dto.Filters = []filterDTO{{Kind: config.FilterKindExclude, Pattern: "("}}
			},
			field: "filters",
			step:  2,
		},
		{
			name: "非法过滤器类型",
			mutate: func(_ *testing.T, dto *taskDTO) {
				dto.Filters = []filterDTO{{Kind: "glob", Pattern: "*.txt"}}
			},
			field: "filters",
			step:  2,
		},
		{
			name:   "负数深度",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.Depth = -1 },
			field:  "depth",
			step:   2,
		},
		{
			name:   "压缩级别越界",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.CompressionLevel = 10 },
			field:  "compression_level",
			step:   3,
		},
		{
			name: "增量块大小为负数",
			mutate: func(_ *testing.T, dto *taskDTO) {
				dto.Type = config.TaskTypeIncremental
				dto.Blocksize = -1
			},
			field: "blocksize",
			step:  3,
		},
		{
			name: "非法保留时间",
			mutate: func(_ *testing.T, dto *taskDTO) {
				dto.Type = config.TaskTypeIncremental
				dto.KeepTime = "5x"
			},
			field: "keep_time",
			step:  5,
		},
		{
			name:   "负数保留份数",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.KeepCount = -1 },
			field:  "keep_count",
			step:   5,
		},
		{
			name:   "源与目标相同",
			mutate: func(_ *testing.T, dto *taskDTO) { dto.TargetPath = dto.SourcePath },
			field:  "target_path",
			step:   3,
		},
		{
			name: "目标位于源内",
			mutate: func(t *testing.T, dto *taskDTO) {
				dto.TargetPath = filepath.Join(dto.SourcePath, "backup")
				if err := os.MkdirAll(dto.TargetPath, 0o755); err != nil {
					t.Fatalf("创建测试目录失败: %v", err)
				}
			},
			field: "target_path",
			step:  3,
		},
		{
			name: "源位于目标内",
			mutate: func(t *testing.T, dto *taskDTO) {
				dto.TargetPath = t.TempDir()
				dto.SourcePath = filepath.Join(dto.TargetPath, "data")
				if err := os.MkdirAll(dto.SourcePath, 0o755); err != nil {
					t.Fatalf("创建测试目录失败: %v", err)
				}
			},
			field: "source_path",
			step:  2,
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dto := sampleTask(fmt.Sprintf("case-%d", i), t.TempDir(), t.TempDir())
			if tc.name == "目标路径是文件" {
				// 让目标路径指向源目录中的一个真实文件。
				if err := os.WriteFile(filepath.Join(dto.SourcePath, "file.txt"), []byte("x"), 0o644); err != nil {
					t.Fatalf("创建测试文件失败: %v", err)
				}
			}
			tc.mutate(t, &dto)

			rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks", dto)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400，响应 %s", rec.Code, rec.Body.String())
			}
			body := decodeValidationError(t, rec)
			if body.Field != tc.field || body.Step != tc.step {
				t.Errorf("错误定位 = %s/%d，期望 %s/%d（%s）", body.Field, body.Step, tc.field, tc.step, body.Error)
			}
			if body.Error == "" {
				t.Error("错误信息不能为空")
			}
			if rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/"+dto.ID, nil); rec.Code != http.StatusNotFound {
				t.Errorf("校验失败的任务不应写入，GET 状态码 = %d", rec.Code)
			}
		})
	}
}

func TestTaskValidationFieldMessages(t *testing.T) {
	env := newTaskEnv(t)
	cases := []struct {
		name      string
		mutate    func(*taskDTO)
		wantField string
		wantStep  int
		wantMsg   string
	}{
		{
			name:      "空源目录",
			mutate:    func(dto *taskDTO) { dto.SourcePath = "" },
			wantField: "source_path",
			wantStep:  2,
			wantMsg:   "源目录不能为空",
		},
		{
			name:      "空目标目录",
			mutate:    func(dto *taskDTO) { dto.TargetPath = "" },
			wantField: "target_path",
			wantStep:  3,
			wantMsg:   "目标目录不能为空",
		},
		{
			name:      "空调度计划",
			mutate:    func(dto *taskDTO) { dto.Schedule = "" },
			wantField: "schedule",
			wantStep:  4,
			wantMsg:   "调度计划不能为空",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dto := sampleTask(fmt.Sprintf("msg-%d", i), t.TempDir(), t.TempDir())
			tc.mutate(&dto)
			rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks", dto)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400，响应 %s", rec.Code, rec.Body.String())
			}
			body := decodeValidationError(t, rec)
			if body.Field != tc.wantField || body.Step != tc.wantStep || body.Error != tc.wantMsg {
				t.Fatalf("校验错误 = %+v，期望 %s/%d %q", body, tc.wantField, tc.wantStep, tc.wantMsg)
			}
		})
	}
}

func TestTaskFullNormalizesIncrementalFields(t *testing.T) {
	env := newTaskEnv(t)
	input := sampleTask("full-ignore", t.TempDir(), t.TempDir())
	input.Type = config.TaskTypeFull
	input.Blocksize = 0
	input.DblockSize = 0
	input.KeepVersions = -1
	input.KeepTime = "bogus"

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks", input)
	if rec.Code != http.StatusCreated {
		t.Fatalf("full 任务状态码 = %d，期望 201，响应 %s", rec.Code, rec.Body.String())
	}
	got := decodeTaskBody(t, rec)
	if got.Blocksize != defaultTaskBlocksize || got.DblockSize != defaultTaskDblockSize ||
		got.KeepVersions != 0 || got.KeepTime != "" {
		t.Errorf("full 任务的增量字段应归一为默认值: %+v", got)
	}
}

func TestTaskCreateAppliesDefaults(t *testing.T) {
	env := newTaskEnv(t)
	source := t.TempDir()
	target := t.TempDir()
	body := map[string]any{
		"id":                "defaults",
		"name":              "默认值",
		"type":              config.TaskTypeIncremental,
		"source_path":       source,
		"target_path":       target,
		"schedule":          "02:00",
		"compression_level": 0,
	}
	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("状态码 = %d，期望 201，响应 %s", rec.Code, rec.Body.String())
	}
	got := decodeTaskBody(t, rec)
	if got.Enabled == nil || !*got.Enabled {
		t.Errorf("enabled 默认值应为 true: %+v", got.Enabled)
	}
	if got.CompressionLevel != defaultTaskCompressionLevel || got.Blocksize != defaultTaskBlocksize ||
		got.DblockSize != defaultTaskDblockSize || got.ScheduleDays != defaultTaskScheduleDays {
		t.Errorf("任务默认值未生效: %+v", got)
	}
}

func TestTaskScheduleNormalizedOnWrite(t *testing.T) {
	env := newTaskEnv(t)
	input := sampleTask("schedule-normalize", t.TempDir(), t.TempDir())
	input.Schedule = " 20:00 , 08:00 , 08:00 "

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks", input)
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	created := decodeTaskBody(t, rec)
	if created.Schedule != "08:00,20:00" {
		t.Fatalf("创建后 schedule = %q，期望 %q", created.Schedule, "08:00,20:00")
	}
	stored, err := env.store.GetTask(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("读取创建后任务失败: %v", err)
	}
	if stored.Schedule != "08:00,20:00" {
		t.Fatalf("落库 schedule = %q，期望升序去重", stored.Schedule)
	}

	update := created
	update.Schedule = "05:00,01:30"
	if rec := doJSONRequest(t, env.server, http.MethodPut, "/api/tasks/"+created.ID, update); rec.Code != http.StatusOK {
		t.Fatalf("更新状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	stored, err = env.store.GetTask(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("读取更新后任务失败: %v", err)
	}
	if stored.Schedule != "01:30,05:00" {
		t.Fatalf("更新后落库 schedule = %q，期望 %q", stored.Schedule, "01:30,05:00")
	}
}

func TestTaskIncrementalValidationAccepted(t *testing.T) {
	env := newTaskEnv(t)
	input := sampleTask("inc-ok", t.TempDir(), t.TempDir())
	input.Type = config.TaskTypeIncremental
	input.Blocksize = 4096
	input.DblockSize = 8192
	input.KeepVersions = 3
	input.KeepTime = "30d"

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks", input)
	if rec.Code != http.StatusCreated {
		t.Fatalf("增量任务状态码 = %d，期望 201，响应 %s", rec.Code, rec.Body.String())
	}
	got := decodeTaskBody(t, rec)
	if got.Blocksize != 4096 || got.KeepTime != "30d" || got.KeepVersions != 3 {
		t.Errorf("增量任务字段 = %+v", got)
	}
}

func TestTaskRoutesMethodsAndErrors(t *testing.T) {
	env := newTaskEnv(t)
	env.createTask("alpha")
	env.createTask("run")

	cases := []struct {
		name   string
		method string
		target string
		code   int
	}{
		{"PUT 集合", http.MethodPut, "/api/tasks", http.StatusMethodNotAllowed},
		{"POST 详情", http.MethodPost, "/api/tasks/alpha", http.StatusMethodNotAllowed},
		{"GET run 动作", http.MethodGet, "/api/tasks/alpha/run", http.StatusMethodNotAllowed},
		{"未知动作", http.MethodGet, "/api/tasks/alpha/nope", http.StatusNotFound},
		{"空 ID", http.MethodGet, "/api/tasks/", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, env.server, tc.method, tc.target, nil)
			if rec.Code != tc.code {
				t.Fatalf("状态码 = %d，期望 %d，响应 %s", rec.Code, tc.code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
				t.Errorf("Content-Type = %q", got)
			}
		})
	}

	// /api/tasks/run 仅在 POST 时表示批量运行；GET 仍是 ID 为 run 的任务。
	rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/run", nil)
	if rec.Code != http.StatusOK || decodeTaskBody(t, rec).ID != "run" {
		t.Errorf("GET /api/tasks/run 应返回同名任务，code=%d body=%s", rec.Code, rec.Body.String())
	}

	if rec := doRawRequest(t, env.server, http.MethodPost, "/api/tasks", "{"); rec.Code != http.StatusBadRequest {
		t.Errorf("非法 JSON 状态码 = %d，期望 400", rec.Code)
	}
	if rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/missing", nil); rec.Code != http.StatusNotFound {
		t.Errorf("不存在任务 GET 状态码 = %d，期望 404", rec.Code)
	}
}

func TestTaskRunCancelAndDeleteConflict(t *testing.T) {
	env := newTaskEnv(t)
	schedule := futureSchedule()
	env.createTaskWith("alpha", func(d *taskDTO) { d.Schedule = schedule })
	env.createTaskWith("beta", func(d *taskDTO) { d.Schedule = schedule })
	env.startScheduler()

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/alpha/run", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("运行 alpha 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	waitRunnerStarted(t, env.runner.started, "alpha")

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/alpha", nil)
	if got := decodeTaskBody(t, rec).Status; got != "running" {
		t.Errorf("alpha 状态 = %q，期望 running", got)
	}

	if rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/alpha/run", nil); rec.Code != http.StatusConflict {
		t.Errorf("重复运行状态码 = %d，期望 409", rec.Code)
	}
	if rec := doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha", nil); rec.Code != http.StatusConflict {
		t.Errorf("删除运行中任务状态码 = %d，期望 409", rec.Code)
	}

	if rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/beta/run", nil); rec.Code != http.StatusOK {
		t.Fatalf("运行 beta 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	if !waitFor(3*time.Second, func() bool { return env.sched.Status("beta") == "running" }) {
		t.Fatal("beta 未进入运行状态")
	}
	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/beta", nil)
	if got := decodeTaskBody(t, rec).Status; got != "running" {
		t.Errorf("beta 状态 = %q，期望 running", got)
	}
	if rec := doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/beta", nil); rec.Code != http.StatusConflict {
		t.Errorf("删除运行中任务状态码 = %d，期望 409", rec.Code)
	}

	if rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/beta/cancel", nil); rec.Code != http.StatusOK {
		t.Fatalf("取消运行中任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	if got := env.sched.Status("beta"); got != "idle" {
		t.Errorf("取消后 beta 状态 = %q，期望 idle", got)
	}

	if rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/alpha/cancel", nil); rec.Code != http.StatusOK {
		t.Fatalf("取消运行中任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/alpha", nil)
	detail := decodeTaskBody(t, rec)
	if detail.Status != "idle" {
		t.Errorf("取消后 alpha 状态 = %q，期望 idle", detail.Status)
	}
	if detail.LastRun == "" {
		t.Error("取消后 last_run 应由调度器写入")
	}

	if rec := doJSONRequest(t, env.server, http.MethodDelete, "/api/tasks/alpha", nil); rec.Code != http.StatusOK {
		t.Errorf("空闲任务删除状态码 = %d，期望 200", rec.Code)
	}
}

func TestTaskBatchOperations(t *testing.T) {
	env := newTaskEnv(t)
	schedule := futureSchedule()
	env.createTaskWith("a", func(d *taskDTO) { d.Schedule = schedule })
	env.createTaskWith("b", func(d *taskDTO) { d.Schedule = schedule })
	env.startScheduler()

	rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/run", batchRequest{IDs: []string{"a", "missing", "b"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("批量运行状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var runBody batchBody
	if err := json.Unmarshal(rec.Body.Bytes(), &runBody); err != nil {
		t.Fatalf("解析批量运行响应失败: %v", err)
	}
	if !runBody.OK || len(runBody.Results) != 3 {
		t.Fatalf("批量运行响应 = %+v", runBody)
	}
	if !runBody.Results[0].OK || runBody.Results[1].OK || !runBody.Results[2].OK {
		t.Errorf("批量运行部分成功结果 = %+v", runBody.Results)
	}
	if runBody.Results[1].Error == "" {
		t.Error("失败项应带错误信息")
	}

	if rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/run", batchRequest{IDs: []string{}}); rec.Code != http.StatusBadRequest {
		t.Errorf("空 ids 状态码 = %d，期望 400", rec.Code)
	}
	if rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/run",
		batchRequest{IDs: make([]string, maxBatchIDs+1)}); rec.Code != http.StatusBadRequest {
		t.Errorf("超量 ids 状态码 = %d，期望 400", rec.Code)
	}

	rec = doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/cancel", batchRequest{IDs: []string{"missing", "missing"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("重复 ids 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var dedupBody batchBody
	if err := json.Unmarshal(rec.Body.Bytes(), &dedupBody); err != nil {
		t.Fatalf("解析去重响应失败: %v", err)
	}
	if len(dedupBody.Results) != 1 {
		t.Errorf("重复 ids 应去重为 1 项，实际 %d", len(dedupBody.Results))
	}

	rec = doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/cancel", batchRequest{IDs: []string{"a", "b", "missing"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("批量取消状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var cancelBody batchBody
	if err := json.Unmarshal(rec.Body.Bytes(), &cancelBody); err != nil {
		t.Fatalf("解析批量取消响应失败: %v", err)
	}
	if len(cancelBody.Results) != 3 || !cancelBody.Results[0].OK || !cancelBody.Results[1].OK || cancelBody.Results[2].OK {
		t.Errorf("批量取消结果 = %+v", cancelBody.Results)
	}
}

func TestTaskReorderAPI(t *testing.T) {
	env := newTaskEnv(t)
	for _, id := range []string{"a", "b", "c"} {
		env.createTask(id)
	}

	listIDs := func() ([]string, []int) {
		t.Helper()
		rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/tasks 状态码 = %d", rec.Code)
		}
		var body tasksBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("解析任务列表失败: %v", err)
		}
		ids := make([]string, 0, len(body.Tasks))
		orders := make([]int, 0, len(body.Tasks))
		for _, task := range body.Tasks {
			ids = append(ids, task.ID)
			orders = append(orders, task.SortOrder)
		}
		return ids, orders
	}

	// 创建顺序即初始顺序。
	ids, orders := listIDs()
	if strings.Join(ids, ",") != "a,b,c" || orders[0] != 10 || orders[1] != 20 || orders[2] != 30 {
		t.Fatalf("初始顺序 = %v/%v，期望 a,b,c 与 10,20,30", ids, orders)
	}

	rec := doJSONRequest(t, env.server, http.MethodPut, "/api/tasks/order",
		batchRequest{IDs: []string{"c", "a", "b"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("排序状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	ids, orders = listIDs()
	if strings.Join(ids, ",") != "c,a,b" || orders[0] != 0 || orders[1] != 10 || orders[2] != 20 {
		t.Fatalf("排序后 = %v/%v，期望 c,a,b 与 0,10,20", ids, orders)
	}

	// 编辑请求不带 sort_order（或带零值）时不能清零。
	detail := decodeTaskBody(t, doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/c", nil))
	update := detail
	update.Name = "改名后"
	update.SortOrder = 0
	if rec := doJSONRequest(t, env.server, http.MethodPut, "/api/tasks/c", update); rec.Code != http.StatusOK {
		t.Fatalf("编辑状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	ids, orders = listIDs()
	if strings.Join(ids, ",") != "c,a,b" || orders[0] != 0 {
		t.Fatalf("编辑后顺序被改变: %v/%v", ids, orders)
	}

	// YAML 导入更新也不能清零。
	exported := doRequest(env.server, http.MethodGet, "/api/config/export")
	if exported.Code != http.StatusOK {
		t.Fatalf("导出状态码 = %d", exported.Code)
	}
	rec = doYAMLRequest(t, env.server, http.MethodPost, "/api/config/import",
		exported.Body.String(), "application/yaml")
	if rec.Code != http.StatusOK {
		t.Fatalf("导入状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	ids, orders = listIDs()
	if strings.Join(ids, ",") != "c,a,b" || orders[0] != 0 || orders[1] != 10 || orders[2] != 20 {
		t.Fatalf("YAML 导入后顺序被改变: %v/%v", ids, orders)
	}

	// 校验失败与事务回滚。
	cases := []struct {
		name string
		body any
		code int
	}{
		{"空 ids", batchRequest{IDs: []string{}}, http.StatusBadRequest},
		{"重复 id", batchRequest{IDs: []string{"a", "a"}}, http.StatusBadRequest},
		{"空白 id", batchRequest{IDs: []string{"a", "  "}}, http.StatusBadRequest},
		{"不存在 id", batchRequest{IDs: []string{"a", "missing"}}, http.StatusNotFound},
		{"超量 ids", batchRequest{IDs: make([]string, maxBatchIDs+1)}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, env.server, http.MethodPut, "/api/tasks/order", tc.body)
			if rec.Code != tc.code {
				t.Fatalf("状态码 = %d，期望 %d，响应 %s", rec.Code, tc.code, rec.Body.String())
			}
		})
	}
	if rec := doRawRequest(t, env.server, http.MethodPut, "/api/tasks/order", "{"); rec.Code != http.StatusBadRequest {
		t.Errorf("非法 JSON 状态码 = %d，期望 400", rec.Code)
	}
	if rec := doJSONRequest(t, env.server, http.MethodPost, "/api/tasks/order", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST 排序状态码 = %d，期望 405", rec.Code)
	}
	ids, orders = listIDs()
	if strings.Join(ids, ",") != "c,a,b" || orders[0] != 0 || orders[1] != 10 || orders[2] != 20 {
		t.Fatalf("失败请求污染了顺序: %v/%v", ids, orders)
	}
}

func TestTaskStateFieldsInDTO(t *testing.T) {
	env := newTaskEnv(t)
	env.createTask("stateful")

	if err := env.store.SetTaskState(context.Background(), config.TaskState{
		TaskID:        "stateful",
		NextRun:       "2026-12-09T02:00:00Z",
		LastRun:       "2026-12-08T02:00:00Z",
		LastStatus:    "done",
		LastElapsedMS: 738000, // 12.3m
	}); err != nil {
		t.Fatalf("写入任务状态失败: %v", err)
	}

	rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/stateful", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	got := decodeTaskBody(t, rec)
	if got.Status != "idle" {
		t.Errorf("status = %q，期望 idle", got.Status)
	}
	if want := formatLocalTime("2026-12-09T02:00:00Z"); got.NextRun != want {
		t.Errorf("next_run = %q，期望 %q", got.NextRun, want)
	}
	if want := formatLocalTime("2026-12-08T02:00:00Z"); got.LastRun != want {
		t.Errorf("last_run = %q，期望 %q", got.LastRun, want)
	}
	if got.LastElapsed != "12.3m" {
		t.Errorf("last_elapsed = %q，期望 12.3m", got.LastElapsed)
	}
}

func TestTaskNextRunFromScheduler(t *testing.T) {
	env := newTaskEnv(t)
	schedule := futureSchedule()
	env.createTaskWith("scheduled", func(d *taskDTO) { d.Schedule = schedule })
	env.startScheduler()

	next, ok := env.sched.NextRun("scheduled")
	if !ok {
		t.Fatal("调度器未计算下次运行时间")
	}
	rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/scheduled", nil)
	got := decodeTaskBody(t, rec)
	if got.NextRun != formatDisplayTime(next) {
		t.Errorf("next_run = %q，期望 %q", got.NextRun, formatDisplayTime(next))
	}
	if got.Status != "idle" {
		t.Errorf("status = %q，期望 idle", got.Status)
	}
}

// TestIsUniqueConstraintUsesDriverCode 验证唯一约束识别基于驱动错误码而非文案：
// config 层用 %w 包装后仍能 errors.As 到 Code()，文案不含 "unique constraint"
// 也照样识别。
func TestIsUniqueConstraintUsesDriverCode(t *testing.T) {
	store, err := config.Open(filepath.Join(t.TempDir(), "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now().UTC().Format(time.RFC3339)
	task := config.Task{
		ID:           "dup",
		Name:         "dup",
		Type:         config.TaskTypeFull,
		SourcePath:   t.TempDir(),
		TargetPath:   t.TempDir(),
		Schedule:     "02:00",
		ScheduleDays: "all",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	ctx := context.Background()
	if err := store.CreateTask(ctx, &task); err != nil {
		t.Fatalf("首次创建任务失败: %v", err)
	}
	err = store.CreateTask(ctx, &task)
	if err == nil {
		t.Fatal("重复创建任务应失败")
	}
	if !isUniqueConstraint(err) {
		t.Fatalf("驱动唯一约束错误未被识别: %v", err)
	}
	if isUniqueConstraint(errors.New("some other failure")) {
		t.Fatal("非唯一约束错误被误判")
	}
	if isUniqueConstraint(nil) {
		t.Fatal("nil 错误被误判为唯一约束")
	}
}

func TestTaskAPIsWithoutDependencies(t *testing.T) {
	assets := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<!doctype html><title>No deps</title>")},
	}
	s := New(Options{Bus: state.New(10), Assets: assets})

	cases := []struct{ method, target string }{
		{http.MethodGet, "/api/tasks"},
		{http.MethodPost, "/api/tasks"},
		{http.MethodGet, "/api/tasks/alpha"},
		{http.MethodPut, "/api/tasks/alpha"},
		{http.MethodDelete, "/api/tasks/alpha"},
		{http.MethodPost, "/api/tasks/alpha/run"},
		{http.MethodPost, "/api/tasks/alpha/cancel"},
		{http.MethodPost, "/api/tasks/run"},
		{http.MethodPost, "/api/tasks/cancel"},
		{http.MethodPut, "/api/tasks/order"},
	}
	for _, tc := range cases {
		rec := doJSONRequest(t, s, tc.method, tc.target, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s 状态码 = %d，期望 503", tc.method, tc.target, rec.Code)
			continue
		}
		var body struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Errorf("%s %s 响应不是 JSON: %v", tc.method, tc.target, err)
			continue
		}
		if body.OK || body.Error == "" {
			t.Errorf("%s %s 响应 = %+v", tc.method, tc.target, body)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s %s Cache-Control = %q", tc.method, tc.target, got)
		}
	}

	if rec := doRequest(s, http.MethodGet, "/"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "No deps") {
		t.Errorf("Store/Sched 为 nil 时静态页不可用: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec := doRequest(s, http.MethodGet, "/api/state"); rec.Code != http.StatusOK {
		t.Errorf("/api/state 状态码 = %d，期望 200", rec.Code)
	}
	// 历史日志只依赖 DataDir；未配置时返回空结果而不是 503。
	rec := doJSONRequest(t, s, http.MethodGet, "/api/logs", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"logs":[]`) {
		t.Errorf("无 DataDir 时 /api/logs = %d %s，期望 200 空日志", rec.Code, rec.Body.String())
	}

	// 只有 Store、没有 Sched：任务读写可用，运行/取消返回 503。
	store, err := config.Open(filepath.Join(t.TempDir(), "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	storeOnly := New(Options{Bus: state.New(10), Store: store})
	rec = doJSONRequest(t, storeOnly, http.MethodPost, "/api/tasks",
		sampleTask("no-sched", t.TempDir(), t.TempDir()))
	if rec.Code != http.StatusCreated {
		t.Fatalf("无调度器时创建任务状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	rec = doJSONRequest(t, storeOnly, http.MethodGet, "/api/tasks/no-sched", nil)
	if rec.Code != http.StatusOK || decodeTaskBody(t, rec).Status != "idle" {
		t.Errorf("无调度器时详情响应异常: code=%d", rec.Code)
	}
	if rec := doJSONRequest(t, storeOnly, http.MethodPost, "/api/tasks/no-sched/run", nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("无调度器时运行状态码 = %d，期望 503", rec.Code)
	}
	if rec := doJSONRequest(t, storeOnly, http.MethodPost, "/api/tasks/run", batchRequest{IDs: []string{"no-sched"}}); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("无调度器时批量运行状态码 = %d，期望 503", rec.Code)
	}
	if rec := doJSONRequest(t, storeOnly, http.MethodGet, "/api/logs", nil); rec.Code != http.StatusOK {
		t.Errorf("无调度器时 /api/logs 状态码 = %d，期望 200", rec.Code)
	}
}
