package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/repair"
	"autobackup/internal/config"
	"autobackup/internal/repairjob"
	"autobackup/internal/state"
	"autobackup/internal/util"
)

func newRepairWebStore(t *testing.T) *config.Store {
	t.Helper()
	store, err := config.Open(filepath.Join(t.TempDir(), "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func createRepairWebTask(t *testing.T, store *config.Store, id, taskType string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	task := config.Task{
		ID:               id,
		Name:             id,
		Type:             taskType,
		Enabled:          false,
		SourcePath:       t.TempDir(),
		TargetPath:       t.TempDir(),
		Schedule:         "23:59",
		ScheduleDays:     "all",
		CompressionLevel: 6,
		Blocksize:        1 << 20,
		DblockSize:       8 << 20,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := store.CreateTask(context.Background(), &task); err != nil {
		t.Fatalf("创建测试任务失败: %v", err)
	}
}

func repairRequest(s *Server, method, target, body string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, reader)
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeRepairJob(t *testing.T, rec *httptest.ResponseRecorder) repairjob.Job {
	t.Helper()
	var body repairJobBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v，响应为 %s", err, rec.Body.String())
	}
	if !body.OK {
		t.Fatalf("响应 ok=false: %s", rec.Body.String())
	}
	return body.Job
}

// TestRepairSubmitInternalError 验证管理器内部配置错误返回 500 且不泄露细节。
func TestRepairSubmitInternalError(t *testing.T) {
	store := newRepairWebStore(t)
	createRepairWebTask(t, store, "inc", config.TaskTypeIncremental)
	mgr := repairjob.New(repairjob.Options{Store: store})
	s := New(Options{Bus: state.New(10), Store: store, Repair: mgr})

	rec := repairRequest(s, http.MethodPost, "/api/tasks/inc/repair", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500，响应 %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "缺少数据目录") {
		t.Fatalf("响应泄露了内部错误细节: %s", rec.Body.String())
	}
}

// TestIsInternalErrorUsesTypeNotText 验证 400/500 分类基于类型标记：文案里
// 不含任何旧兜底关键词时，util.MarkInternal / statusError(500) 仍判为内部错误；
// 4xx 状态化错误仍保留原文。
func TestIsInternalErrorUsesTypeNotText(t *testing.T) {
	if isInternalError(nil) {
		t.Fatal("nil 不应判为内部错误")
	}
	if !isInternalError(util.MarkInternal(errors.New("whatever wording"))) {
		t.Fatal("util.MarkInternal 标记的错误应判为内部错误")
	}
	if !isInternalError(newInternalError(errors.New("cause"), "固定文案")) {
		t.Fatal("500 的 statusError 应判为内部错误")
	}
	if isInternalError(newBadRequest("参数无效")) {
		t.Fatal("400 的 statusError 不应判为内部错误")
	}

	rec := httptest.NewRecorder()
	writeStatusError(rec, httptest.NewRequest(http.MethodGet, "/api/x", nil), newBadRequest("参数 %q 无效", "x"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `参数 \"x\" 无效`) {
		t.Fatalf("400 响应应保留原文: %s", rec.Body.String())
	}
}

// TestRepairAPIManagerUnavailable 验证管理器未配置时相关接口返回 503。
func TestRepairAPIManagerUnavailable(t *testing.T) {
	s := newTestServer(t, nil)
	tests := []struct {
		method string
		target string
	}{
		{http.MethodPost, "/api/tasks/demo/repair"},
		{http.MethodGet, "/api/repair/abc"},
		{http.MethodPost, "/api/repair/abc/cancel"},
	}
	for _, tt := range tests {
		rec := repairRequest(s, tt.method, tt.target, "")
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s 状态码 = %d，期望 503", tt.method, tt.target, rec.Code)
		}
	}
}

// TestRepairJobAPINotFoundAndMethods 验证作业查询/取消的 404 与 405。
func TestRepairJobAPINotFoundAndMethods(t *testing.T) {
	mgr := repairjob.New(repairjob.Options{DataDir: t.TempDir()})
	s := New(Options{Bus: state.New(10), Repair: mgr})

	if rec := repairRequest(s, http.MethodGet, "/api/repair/missing", ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET 不存在作业 = %d，期望 404", rec.Code)
	}
	if rec := repairRequest(s, http.MethodPost, "/api/repair/missing/cancel", ""); rec.Code != http.StatusNotFound {
		t.Errorf("取消不存在作业 = %d，期望 404", rec.Code)
	}
	if rec := repairRequest(s, http.MethodPost, "/api/repair/missing", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST 作业详情 = %d，期望 405", rec.Code)
	}
	if rec := repairRequest(s, http.MethodGet, "/api/repair/missing/cancel", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET 取消作业 = %d，期望 405", rec.Code)
	}
}

// TestTaskRepairAPI 覆盖启动、重复提交、查询、取消和模式校验。
func TestTaskRepairAPI(t *testing.T) {
	store := newRepairWebStore(t)
	createRepairWebTask(t, store, "inc", config.TaskTypeIncremental)
	createRepairWebTask(t, store, "inc2", config.TaskTypeIncremental)
	createRepairWebTask(t, store, "full", config.TaskTypeFull)

	mgr := repairjob.New(repairjob.Options{
		DataDir: t.TempDir(),
		Store:   store,
		Run: func(context.Context, repair.Options) (repair.Report, error) {
			return repair.Report{}, nil
		},
	})
	s := New(Options{Bus: state.New(10), Store: store, Repair: mgr})

	if rec := repairRequest(s, http.MethodPost, "/api/tasks/missing/repair", ""); rec.Code != http.StatusNotFound {
		t.Errorf("不存在任务 = %d，期望 404", rec.Code)
	}
	rec := repairRequest(s, http.MethodPost, "/api/tasks/full/repair", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "仅增量任务支持校验修复") {
		t.Errorf("全量任务 = %d %s，期望 400 与非增量提示", rec.Code, rec.Body.String())
	}
	if rec := repairRequest(s, http.MethodPost, "/api/tasks/inc/repair", `{"mode":"bogus"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("非法模式 = %d，期望 400", rec.Code)
	}
	if rec := repairRequest(s, http.MethodPost, "/api/tasks/inc/repair", `{"mode":`); rec.Code != http.StatusBadRequest {
		t.Errorf("非法 JSON = %d，期望 400", rec.Code)
	}
	if rec := repairRequest(s, http.MethodGet, "/api/tasks/inc/repair", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET 启动修复 = %d，期望 405", rec.Code)
	}

	// 省略请求体时默认 repair。
	rec = repairRequest(s, http.MethodPost, "/api/tasks/inc/repair", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("启动修复 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	job := decodeRepairJob(t, rec)
	if job.ID == "" || job.TaskID != "inc" || job.Mode != repairjob.ModeRepair || job.Status != repairjob.StatusQueued {
		t.Errorf("作业快照不匹配: %+v", job)
	}
	if job.Warnings == nil {
		t.Error("warnings 应为 [] 而不是 null")
	}

	if rec := repairRequest(s, http.MethodPost, "/api/tasks/inc/repair", `{"mode":"verify"}`); rec.Code != http.StatusConflict {
		t.Errorf("重复提交 = %d，期望 409", rec.Code)
	}

	rec = repairRequest(s, http.MethodGet, "/api/repair/"+job.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("查询作业 = %d，期望 200", rec.Code)
	}
	if got := decodeRepairJob(t, rec); got.ID != job.ID || got.Status != repairjob.StatusQueued {
		t.Errorf("查询结果不匹配: %+v", got)
	}

	rec = repairRequest(s, http.MethodPost, "/api/repair/"+job.ID+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("取消作业 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	cancelled := decodeRepairJob(t, rec)
	if cancelled.Status != repairjob.StatusCancelled {
		t.Errorf("取消后状态 = %s，期望 cancelled", cancelled.Status)
	}

	// 终态后允许重新提交；verify 模式的 VerifyOnly 由管理器测试覆盖。
	rec = repairRequest(s, http.MethodPost, "/api/tasks/inc2/repair", `{"mode":"verify"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("verify 提交 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	if got := decodeRepairJob(t, rec); got.Mode != repairjob.ModeVerify {
		t.Errorf("verify 作业模式 = %q，期望 verify", got.Mode)
	}

	if rec := repairRequest(s, http.MethodPost, "/api/tasks/inc2/repair", `{"mode":"verify"} {"x":1}`); rec.Code != http.StatusBadRequest {
		t.Errorf("多个 JSON 对象 = %d，期望 400", rec.Code)
	}
}

// TestRepairReuseLastVerifyField 验证 reuse_last_verify 字段被接受并向下传递，
// 不传字段的请求保持原有行为（向后兼容）。
func TestRepairReuseLastVerifyField(t *testing.T) {
	store := newRepairWebStore(t)
	createRepairWebTask(t, store, "inc", config.TaskTypeIncremental)
	got := make(chan bool, 2)
	mgr := repairjob.New(repairjob.Options{
		DataDir: t.TempDir(),
		Store:   store,
		Run: func(_ context.Context, opts repair.Options) (repair.Report, error) {
			got <- opts.ReuseVerifyPlan
			return repair.Report{}, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := mgr.Start(ctx); err != nil {
		cancel()
		t.Fatalf("启动管理器失败: %v", err)
	}
	t.Cleanup(func() { cancel(); mgr.Wait() })
	s := New(Options{Bus: state.New(10), Store: store, Repair: mgr})

	wait := func(id string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			job, ok := mgr.Get(id)
			if !ok {
				t.Fatalf("作业 %s 不存在", id)
			}
			if job.Status == repairjob.StatusDone || job.Status == repairjob.StatusError ||
				job.Status == repairjob.StatusCancelled {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("等待作业 %s 超时：%s", id, job.Status)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// 省略字段：默认 repair，不启用复用。
	rec := repairRequest(s, http.MethodPost, "/api/tasks/inc/repair", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("默认修复提交 = %d %s", rec.Code, rec.Body.String())
	}
	job := decodeRepairJob(t, rec)
	wait(job.ID)
	if used := <-got; used {
		t.Fatal("省略 reuse_last_verify 时不应启用复用")
	}

	rec = repairRequest(s, http.MethodPost, "/api/tasks/inc/repair",
		`{"mode":"repair","reuse_last_verify":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("复用提交 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	job = decodeRepairJob(t, rec)
	wait(job.ID)
	if used := <-got; !used {
		t.Fatal("reuse_last_verify=true 未传给 repair 引擎")
	}
}
