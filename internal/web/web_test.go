package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"autobackup/internal/state"
	webassets "autobackup/web"
)

func newTestServer(t *testing.T, bus *state.Bus) *Server {
	t.Helper()
	if bus == nil {
		bus = state.New(20)
	}
	return New(Options{Bus: bus, Version: "test-version"})
}

func doRequest(s *Server, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, nil)
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestStateEmptySnapshot(t *testing.T) {
	s := newTestServer(t, nil)
	rec := doRequest(s, http.MethodGet, "/api/state")

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}

	body := rec.Body.String()
	for _, want := range []string{
		`"tasks":[]`,
		`"active":[]`,
		`"logs":[]`,
		`"warnings":[]`,
		`"notices":[]`,
		`"message":""`,
		`"error_count":0`,
		`"warning_count":0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("响应缺少 %s，实际为 %s", want, body)
		}
	}

	var snap state.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("解析快照失败: %v", err)
	}
	if snap.Tasks == nil || snap.Active == nil || snap.Logs == nil || snap.Warnings == nil || snap.Notices == nil {
		t.Error("空快照的切片应为 [] 而不是 null")
	}
}

func TestStateReflectsBusUpdates(t *testing.T) {
	bus := state.New(20)
	s := newTestServer(t, bus)

	bus.SetTasks([]state.TaskView{{
		ID:          "alpha",
		Name:        "Alpha",
		Type:        "full",
		Schedule:    "02:00",
		Source:      `C:\src`,
		NextRun:     "2026.12.9 2:00",
		Status:      "idle",
		LastRun:     "2026.12.8 2:00",
		LastElapsed: "1.2m",
	}})
	bus.UpdateActive(state.Active{
		TaskID:      "alpha",
		Phase:       "processing",
		FilesTotal:  10,
		FilesDone:   3,
		BytesTotal:  1000,
		BytesDone:   250,
		CurrentFile: "world/level.dat",
		OutputPath:  `D:\backup`,
	})
	bus.AddLog("12:00:00", "info", "开始")
	bus.PublishResult("任务结束", []string{"源目录不可读"}, 1)

	rec := doRequest(s, http.MethodGet, "/api/state")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}

	var snap state.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("解析快照失败: %v", err)
	}
	if len(snap.Tasks) != 1 || snap.Tasks[0].ID != "alpha" || snap.Tasks[0].Name != "Alpha" {
		t.Errorf("任务未反映: %+v", snap.Tasks)
	}
	if len(snap.Active) != 1 || snap.Active[0].FilesDone != 3 || snap.Active[0].BytesDone != 250 {
		t.Errorf("活动进度未反映: %+v", snap.Active)
	}
	if len(snap.Logs) != 1 || snap.Logs[0].Msg != "开始" || snap.Logs[0].Level != "info" {
		t.Errorf("日志未反映: %+v", snap.Logs)
	}
	// 结束摘要进入 notices（error 级，因 error_count=1），不再进入 warnings。
	if len(snap.Warnings) != 1 || snap.Warnings[0] != "源目录不可读" {
		t.Errorf("警告未反映: %+v", snap.Warnings)
	}
	if len(snap.Notices) != 2 || snap.Notices[1].Text != "任务结束" || snap.Notices[1].Level != "error" {
		t.Errorf("通知未反映: %+v", snap.Notices)
	}
	if snap.ErrorCount != 1 || snap.WarningCount != 2 || snap.Message != "任务结束" {
		t.Errorf("计数/消息未反映: errors=%d warnings=%d message=%q", snap.ErrorCount, snap.WarningCount, snap.Message)
	}
}

func TestClearNotifications(t *testing.T) {
	bus := state.New(10)
	bus.AddWarning("[t] 跳过 session.lock：文件被其他程序占用")
	s := newTestServer(t, bus)

	// GET 不允许。
	if rec := doRequest(s, http.MethodGet, "/api/notifications/clear"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 状态码 = %d，期望 405", rec.Code)
	}

	rec := doRequest(s, http.MethodPost, "/api/notifications/clear")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST 状态码 = %d，期望 200", rec.Code)
	}
	if snap := bus.Snapshot(); len(snap.Warnings) != 0 || snap.WarningCount != 0 || snap.Message != "" {
		t.Fatalf("清除后仍有通知: %+v", snap)
	}

	// 非同源写入应被拒绝，通知保持不变。
	bus.AddWarning("[t] 保留")
	req := httptest.NewRequest(http.MethodPost, "/api/notifications/clear", nil)
	req.Header.Set("Origin", "http://evil.example")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("跨站清除状态码 = %d，期望 403", rec.Code)
	}
	if snap := bus.Snapshot(); len(snap.Warnings) != 1 || snap.Warnings[0] != "[t] 保留" {
		t.Fatalf("跨站请求不应清除通知: %+v", snap)
	}
}

func TestStateMethodNotAllowed(t *testing.T) {
	s := newTestServer(t, nil)
	rec := doRequest(s, http.MethodPost, "/api/state")

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d，期望 405", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Errorf("Allow = %q", got)
	}
	if got, want := rec.Body.String(), `{"ok":false,"error":"method not allowed"}`; got != want {
		t.Errorf("响应体 = %q，期望 %q", got, want)
	}
}

func TestMutatingAPIRejectsCrossSiteRequests(t *testing.T) {
	s := newTestServer(t, nil)

	do := func(method, target string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, nil)
		req.Host = "example.com"
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}

	cases := []struct {
		name       string
		method     string
		target     string
		headers    map[string]string
		wantStatus int
	}{
		{name: "无 Origin 的脚本", method: http.MethodPost, target: "/api/tasks/run", wantStatus: http.StatusServiceUnavailable},
		{name: "同源 Origin", method: http.MethodPost, target: "/api/tasks/run", headers: map[string]string{"Origin": "http://example.com"}, wantStatus: http.StatusServiceUnavailable},
		{name: "跨源 Origin", method: http.MethodPost, target: "/api/tasks/run", headers: map[string]string{"Origin": "http://evil.example"}, wantStatus: http.StatusForbidden},
		{name: "跨源 Referer", method: http.MethodPost, target: "/api/tasks/run", headers: map[string]string{"Referer": "http://evil.example/page"}, wantStatus: http.StatusForbidden},
		{name: "Sec-Fetch-Site 跨站", method: http.MethodPost, target: "/api/tasks/run", headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, wantStatus: http.StatusForbidden},
		{name: "Origin null", method: http.MethodPost, target: "/api/tasks/run", headers: map[string]string{"Origin": "null"}, wantStatus: http.StatusForbidden},
		{name: "GET 不受影响", method: http.MethodGet, target: "/api/state", headers: map[string]string{"Origin": "http://evil.example"}, wantStatus: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(tc.method, tc.target, tc.headers)
			if rec.Code != tc.wantStatus {
				t.Fatalf("状态码 = %d，期望 %d，响应 %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if rec.Code == http.StatusForbidden && !strings.Contains(rec.Body.String(), "跨站") {
				t.Errorf("403 响应缺少跨站提示: %s", rec.Body.String())
			}
		})
	}
}

func TestUnknownAPIReturnsJSON404(t *testing.T) {
	s := newTestServer(t, nil)
	for _, target := range []string{"/api", "/api/unknown", "/api/state/"} {
		rec := doRequest(s, http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: 状态码 = %d，期望 404", target, rec.Code)
			continue
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
			t.Errorf("%s: Content-Type = %q", target, got)
		}
	}
}

func TestVersion(t *testing.T) {
	s := newTestServer(t, nil)
	rec := doRequest(s, http.MethodGet, "/api/version")

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	var body versionBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析版本响应失败: %v", err)
	}
	if !body.OK || body.Version != "test-version" {
		t.Errorf("版本响应 = %+v", body)
	}
}

func TestStaticAssets(t *testing.T) {
	s := newTestServer(t, nil)
	jsPath, cssPath := builtAssetPaths(t)

	tests := []struct {
		name        string
		method      string
		target      string
		wantCode    int
		wantType    string
		wantContain string
	}{
		{"root", http.MethodGet, "/", http.StatusOK, "text/html; charset=utf-8", "AutoBackup"},
		{"css", http.MethodGet, cssPath, http.StatusOK, "text/css; charset=utf-8", ""},
		{"js", http.MethodGet, jsPath, http.StatusOK, "text/javascript; charset=utf-8", ""},
		{"spa fallback", http.MethodGet, "/tasks/new", http.StatusOK, "text/html; charset=utf-8", "AutoBackup"},
		{"missing asset", http.MethodGet, "/missing.css", http.StatusNotFound, "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(s, tc.method, tc.target)
			if rec.Code != tc.wantCode {
				t.Fatalf("状态码 = %d，期望 %d", rec.Code, tc.wantCode)
			}
			if tc.wantType != "" {
				if got := rec.Header().Get("Content-Type"); got != tc.wantType {
					t.Errorf("Content-Type = %q，期望 %q", got, tc.wantType)
				}
			}
			if tc.wantContain != "" && !strings.Contains(rec.Body.String(), tc.wantContain) {
				t.Errorf("响应体不含 %q", tc.wantContain)
			}
		})
	}

	t.Run("cache control", func(t *testing.T) {
		rec := doRequest(s, http.MethodGet, jsPath)
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("Cache-Control = %q", got)
		}
	})

	t.Run("head", func(t *testing.T) {
		rec := doRequest(s, http.MethodHead, "/")
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d，期望 200", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD 响应不应有 body，实际 %d 字节", rec.Body.Len())
		}
	})

	t.Run("post", func(t *testing.T) {
		rec := doRequest(s, http.MethodPost, jsPath)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("状态码 = %d，期望 405", rec.Code)
		}
	})
}

// builtAssetPaths 从内嵌的构建产物里找出实际的 JS/CSS 路径，避免测试绑定
// Vite 的 content hash 文件名。
func builtAssetPaths(t *testing.T) (jsPath, cssPath string) {
	t.Helper()
	for _, spec := range []struct {
		pattern string
		target  *string
	}{
		{"assets/*.js", &jsPath},
		{"assets/*.css", &cssPath},
	} {
		matches, err := fs.Glob(webassets.Dist(), spec.pattern)
		if err != nil {
			t.Fatalf("枚举内嵌前端产物失败: %v", err)
		}
		if len(matches) == 0 {
			t.Fatalf("内嵌前端产物缺少 %s", spec.pattern)
		}
		*spec.target = "/" + matches[0]
	}
	return jsPath, cssPath
}

func TestStaticRejectsPathTraversal(t *testing.T) {
	// 用内存文件系统模拟仓库根（含 go.mod），不依赖测试启动目录，
	// 这样普通测试、交叉编译后的 Linux 测试二进制都能稳定运行。
	assets := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<!doctype html><title>AutoBackup</title>")},
		"go.mod":     &fstest.MapFile{Data: []byte("module autobackup\n")},
	}
	s := New(Options{Bus: state.New(10), Assets: assets})
	for _, target := range []string{"/../go.mod", "/%2e%2e/go.mod", "/..%2Fgo.mod"} {
		rec := doRequest(s, http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: 状态码 = %d，期望 404", target, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "module autobackup") {
			t.Errorf("%s: 读出了仓库 go.mod", target)
		}
	}
}

func TestCustomAssets(t *testing.T) {
	assets := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<!doctype html><title>Custom Assets</title>")},
		"custom.js":  &fstest.MapFile{Data: []byte("var custom = true;")},
	}
	s := New(Options{Bus: state.New(10), Assets: assets})

	rec := doRequest(s, http.MethodGet, "/")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Custom Assets") {
		t.Fatalf("自定义 index 未生效: code=%d body=%q", rec.Code, rec.Body.String())
	}

	rec = doRequest(s, http.MethodGet, "/custom.js")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "custom = true") {
		t.Fatalf("自定义资源未生效: code=%d body=%q", rec.Code, rec.Body.String())
	}

	rec = doRequest(s, http.MethodGet, "/dashboard")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Custom Assets") {
		t.Fatalf("SPA 回退未使用自定义 index: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestEventsStream(t *testing.T) {
	bus := state.New(20)
	s := newTestServer(t, bus)

	rec := newStreamingRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Handler().ServeHTTP(rec, req)
	}()

	if !waitFor(2*time.Second, func() bool {
		return len(rec.snapshots()) > 0
	}) {
		t.Fatal("2s 内未收到首帧 data 事件")
	}

	if got := rec.statusCode(); got != http.StatusOK {
		t.Errorf("状态码 = %d，期望 200", got)
	}
	wantHeaders := map[string]string{
		"Content-Type":      "text/event-stream; charset=utf-8",
		"Cache-Control":     "no-store",
		"Connection":        "keep-alive",
		"X-Accel-Buffering": "no",
	}
	for key, want := range wantHeaders {
		if got := rec.headerValue(key); got != want {
			t.Errorf("%s = %q，期望 %q", key, got, want)
		}
	}

	first := rec.snapshots()[0]
	if first.Tasks == nil || first.Active == nil || first.Logs == nil || first.Warnings == nil || first.Notices == nil {
		t.Error("首帧快照的空切片应为 [] 而不是 null")
	}

	bus.SetTasks([]state.TaskView{{ID: "stream-task", Name: "Stream", Type: "full"}})
	if !waitFor(2*time.Second, func() bool {
		for _, snap := range rec.snapshots() {
			for _, task := range snap.Tasks {
				if task.ID == "stream-task" {
					return true
				}
			}
		}
		return false
	}) {
		t.Fatal("Bus 变更后 2s 内未收到包含新任务的快照")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("取消请求 context 后 SSE 处理函数未退出")
	}
}

func TestEventsMethodAndFlusher(t *testing.T) {
	s := newTestServer(t, nil)

	rec := doRequest(s, http.MethodPost, "/api/events")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/events 状态码 = %d，期望 405", rec.Code)
	}

	plain := &plainRecorder{header: make(http.Header)}
	req := httptest.NewRequest(http.MethodGet, "/api/events", nil)
	s.Handler().ServeHTTP(plain, req)
	if plain.status != http.StatusInternalServerError {
		t.Errorf("不支持 Flusher 时状态码 = %d，期望 500", plain.status)
	}
	if !strings.Contains(plain.buf.String(), "streaming not supported") {
		t.Errorf("500 响应体 = %q", plain.buf.String())
	}
}

func waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// streamingRecorder 是并发安全的 SSE 写入端：handler 在 goroutine 中写，
// 测试在主 goroutine 中轮询已写内容。
type streamingRecorder struct {
	mu      sync.Mutex
	header  http.Header
	status  int
	buf     bytes.Buffer
	flushes int
}

func newStreamingRecorder() *streamingRecorder {
	return &streamingRecorder{header: make(http.Header)}
}

func (r *streamingRecorder) Header() http.Header { return r.header }

func (r *streamingRecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status == 0 {
		r.status = code
	}
}

func (r *streamingRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.buf.Write(p)
}

func (r *streamingRecorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushes++
}

func (r *streamingRecorder) statusCode() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

func (r *streamingRecorder) headerValue(key string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.header.Get(key)
}

// body 返回已写入的原始内容，供测试检查非 data 帧（如 close 事件、注释心跳）。
func (r *streamingRecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// snapshots 解析已完整写入的 `data: <json>` 事件；未完整的帧会在下一次轮询重试。
func (r *streamingRecorder) snapshots() []state.Snapshot {
	r.mu.Lock()
	body := r.buf.String()
	r.mu.Unlock()

	var out []state.Snapshot
	for _, block := range strings.Split(body, "\n\n") {
		for _, line := range strings.Split(block, "\n") {
			const prefix = "data: "
			if !strings.HasPrefix(line, prefix) {
				continue
			}
			var snap state.Snapshot
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, prefix)), &snap); err == nil {
				out = append(out, snap)
			}
		}
	}
	return out
}

// plainRecorder 不实现 http.Flusher，用于覆盖 SSE 的能力检查分支。
type plainRecorder struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (r *plainRecorder) Header() http.Header { return r.header }

func (r *plainRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

func (r *plainRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.buf.Write(p)
}
