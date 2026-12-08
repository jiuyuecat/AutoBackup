package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/config"
)

// newStoreEnv 打开真实 SQLite 并构造只带 Store 的 Server，供设置与 YAML
// 导入导出测试复用；测试结束后关闭数据库。
func newStoreEnv(t *testing.T) (*Server, *config.Store) {
	t.Helper()
	store, err := config.Open(filepath.Join(t.TempDir(), "backupd.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return New(Options{Store: store, Version: "test-version"}), store
}

func decodeSettings(t *testing.T, rec *httptest.ResponseRecorder) settingsBody {
	t.Helper()
	var body settingsBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析设置响应失败: %v，响应 %s", err, rec.Body.String())
	}
	return body
}

func TestSettingsGetDefaults(t *testing.T) {
	srv, _ := newStoreEnv(t)
	rec := doRequest(srv, http.MethodGet, "/api/settings")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}

	body := decodeSettings(t, rec)
	if !body.OK {
		t.Fatal("ok 应为 true")
	}
	want := map[string]string{
		"web.host":         "127.0.0.1",
		"web.port":         "8765",
		"web.open_browser": "true",
		"log.level":        "info",
		"mode":             "serial",
		"parallel.max":     "4",
		"msg":              "",
		"ui.labels":        "{}",
	}
	for key, value := range want {
		if body.Settings[key] != value {
			t.Errorf("设置 %s = %q，期望 %q", key, body.Settings[key], value)
		}
	}
}

func TestSettingsUpdateEnvelope(t *testing.T) {
	srv, _ := newStoreEnv(t)
	rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{
		"settings": map[string]any{
			"web.host": "0.0.0.0",
			"web.port": 9000,
			"msg":      "备份完成",
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}

	var body settingsUpdateBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !body.OK || !body.RestartRequired {
		t.Errorf("ok/restart_required = %v/%v，期望 true/true", body.OK, body.RestartRequired)
	}
	if body.Settings["web.host"] != "0.0.0.0" || body.Settings["web.port"] != "9000" {
		t.Errorf("返回设置未更新: %+v", body.Settings)
	}
	if body.Settings["msg"] != "备份完成" {
		t.Errorf("msg = %q", body.Settings["msg"])
	}

	// 持久化后再读一次。
	rec = doRequest(srv, http.MethodGet, "/api/settings")
	got := decodeSettings(t, rec)
	if got.Settings["web.port"] != "9000" {
		t.Errorf("持久化后 web.port = %q", got.Settings["web.port"])
	}
}

func TestSettingsUpdateBareMapAndNormalization(t *testing.T) {
	srv, _ := newStoreEnv(t)
	rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{
		"web.port":         "8080",
		"web.open_browser": false,
		"log.level":        "WARN",
		"mode":             "Parallel",
		"parallel.max":     8,
		"ui.labels":        map[string]string{"brand_title": "我的备份", "nav_tasks": "任务"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}

	var body settingsUpdateBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !body.RestartRequired {
		t.Error("修改重启相关键后 restart_required 应为 true")
	}
	if body.Settings["web.open_browser"] != "false" {
		t.Errorf("web.open_browser = %q", body.Settings["web.open_browser"])
	}
	if body.Settings["log.level"] != "warn" || body.Settings["mode"] != "parallel" {
		t.Errorf("未规范化为小写: %+v", body.Settings)
	}
	if body.Settings["parallel.max"] != "8" {
		t.Errorf("parallel.max = %q", body.Settings["parallel.max"])
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(body.Settings["ui.labels"]), &labels); err != nil {
		t.Fatalf("ui.labels 不是 JSON: %v", err)
	}
	if labels["brand_title"] != "我的备份" {
		t.Errorf("ui.labels = %s", body.Settings["ui.labels"])
	}
}

func TestSettingsUpdateOnlyMsgNoRestart(t *testing.T) {
	srv, _ := newStoreEnv(t)
	rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{
		"msg": "仅消息模板",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var body settingsUpdateBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if body.RestartRequired {
		t.Error("只修改 msg 不需要重启")
	}
}

func TestSettingsUpdateRejectsInvalid(t *testing.T) {
	srv, _ := newStoreEnv(t)

	cases := []struct {
		name  string
		key   string
		value any
	}{
		{"unknown key", "unknown.key", "x"},
		{"empty host", "web.host", "  "},
		{"host with slash", "web.host", "127.0.0.1/24"},
		{"host with space", "web.host", "127.0.0.1 24"},
		{"host not string", "web.host", true},
		{"host null", "web.host", nil},
		{"port zero", "web.port", 0},
		{"port too large", "web.port", 65536},
		{"port not integer", "web.port", "80.5"},
		{"port null", "web.port", nil},
		{"open browser invalid", "web.open_browser", "yes"},
		{"open browser null", "web.open_browser", nil},
		{"level invalid", "log.level", "verbose"},
		{"mode invalid", "mode", "sequential"},
		{"parallel zero", "parallel.max", 0},
		{"parallel too large", "parallel.max", 17},
		{"msg too long", "msg", strings.Repeat("中", 1001)},
		{"msg null", "msg", nil},
		{"labels not json", "ui.labels", "not-json"},
		{"labels array", "ui.labels", `["a"]`},
		{"labels too long", "ui.labels", `{"brand_title":"` + strings.Repeat("x", 4000) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{tc.key: tc.value})
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400，响应 %s", rec.Code, rec.Body.String())
			}
			var body settingFieldErrorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("解析响应失败: %v", err)
			}
			if body.Field != tc.key {
				t.Errorf("field = %q，期望 %q", body.Field, tc.key)
			}
			if body.Error == "" {
				t.Error("error 不应为空")
			}
		})
	}

	// 非法请求不能留下半更新。
	rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{
		"web.port": 9001,
		"msg":      strings.Repeat("x", 1001),
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("混合非法请求状态码 = %d", rec.Code)
	}
	rec = doRequest(srv, http.MethodGet, "/api/settings")
	if got := decodeSettings(t, rec).Settings["web.port"]; got != "8765" {
		t.Errorf("非法请求写入了 web.port = %q", got)
	}
}

func TestSettingsMethodAndStoreUnavailable(t *testing.T) {
	srv, _ := newStoreEnv(t)
	rec := doRequest(srv, http.MethodPost, "/api/settings")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST 状态码 = %d，期望 405", rec.Code)
	}

	empty := New(Options{})
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		rec := doRequest(empty, method, "/api/settings")
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s 无 Store 状态码 = %d，期望 503", method, rec.Code)
		}
	}
}
