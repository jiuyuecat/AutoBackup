package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	srv, store := newStoreEnv(t)
	// 模拟旧库遗留键：现在按普通设置返回，不做特殊过滤。
	if err := store.SetSetting(t.Context(), "web.open_browser", "true"); err != nil {
		t.Fatalf("写入遗留设置失败: %v", err)
	}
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
		"web.host":          "::",
		"web.port":          "8234",
		"log.level":         "info",
		"update.prerelease": "false",
	}
	for key, value := range want {
		if body.Settings[key] != value {
			t.Errorf("设置 %s = %q，期望 %q", key, body.Settings[key], value)
		}
	}
	if body.Settings["web.open_browser"] != "true" {
		t.Fatalf("web.open_browser 应按普通设置返回: %+v", body.Settings)
	}
}

func TestSettingsUpdateEnvelope(t *testing.T) {
	srv, _ := newStoreEnv(t)
	rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{
		"settings": map[string]any{
			"web.host": "0.0.0.0",
			"web.port": 9000,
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
		"web.port":  "8080",
		"log.level": "WARN",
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
	if body.Settings["log.level"] != "warn" {
		t.Errorf("未规范化为小写: %+v", body.Settings)
	}
}

func TestSettingsRestartRequiredOnlyOnChange(t *testing.T) {
	srv, _ := newStoreEnv(t)

	cases := []struct {
		name    string
		payload map[string]any
		want    bool
	}{
		{name: "未变化的端口", payload: map[string]any{"web.port": "8234"}, want: false},
		{name: "未变化的日志级别", payload: map[string]any{"log.level": "info"}, want: false},
		{name: "端口变化", payload: map[string]any{"web.port": "8235"}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", tc.payload)
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
			}
			var body settingsUpdateBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("解析响应失败: %v", err)
			}
			if body.RestartRequired != tc.want {
				t.Fatalf("restart_required = %v，期望 %v", body.RestartRequired, tc.want)
			}
		})
	}
}

func TestSettingsAcceptsIPv6Host(t *testing.T) {
	srv, _ := newStoreEnv(t)
	rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{"web.host": "::1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("IPv6 监听地址状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var body settingsUpdateBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if body.Settings["web.host"] != "::1" {
		t.Fatalf("web.host = %q，期望 ::1", body.Settings["web.host"])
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
		{"host with port", "web.host", "127.0.0.1:9000"},
		{"bracketed IPv6 host", "web.host", "[::1]"},
		{"host with invalid chars", "web.host", "127.0.0.1?x"},
		{"host not string", "web.host", true},
		{"host null", "web.host", nil},
		{"port zero", "web.port", 0},
		{"port too large", "web.port", 65536},
		{"port not integer", "web.port", "80.5"},
		{"port null", "web.port", nil},
		{"retired open browser", "web.open_browser", true},
		{"level invalid", "log.level", "verbose"},
		{"prerelease invalid", config.SettingUpdatePrerelease, "maybe"},
		{"prerelease null", config.SettingUpdatePrerelease, nil},
		{"prerelease number", config.SettingUpdatePrerelease, 1},
		{"retired mode", "mode", "parallel"},
		{"retired parallel", "parallel.max", 8},
		{"retired msg", "msg", "x"},
		{"retired labels", "ui.labels", "{}"},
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
		"web.port":  9001,
		"log.level": "verbose",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("混合非法请求状态码 = %d", rec.Code)
	}
	rec = doRequest(srv, http.MethodGet, "/api/settings")
	if got := decodeSettings(t, rec).Settings["web.port"]; got != "8234" {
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

func TestSettingsSealAsyncNormalization(t *testing.T) {
	srv, store := newStoreEnv(t)
	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"bool true", true, "true"},
		{"bool false", false, "false"},
		{"string true", "true", "true"},
		{"string false", "false", "false"},
		{"string one", "1", "true"},
		{"string zero", "0", "false"},
		{"string uppercase", "TRUE", "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{
				config.SettingSealAsync: tc.value,
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
			}
			settings, err := store.GetSettings(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := settings[config.SettingSealAsync]; got != tc.want {
				t.Fatalf("incr.seal_async = %q，期望 %q", got, tc.want)
			}
		})
	}

	// 非法值返回 400 且不落库。
	rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{
		config.SettingSealAsync: "maybe",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法值状态码 = %d，期望 400", rec.Code)
	}
}

func TestSettingsUpdatePrereleaseNormalization(t *testing.T) {
	srv, store := newStoreEnv(t)
	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"bool true", true, "true"},
		{"bool false", false, "false"},
		{"string true", "true", "true"},
		{"string false", "false", "false"},
		{"string one", "1", "true"},
		{"string zero", "0", "false"},
		{"string uppercase", "TRUE", "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{
				config.SettingUpdatePrerelease: tc.value,
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
			}
			settings, err := store.GetSettings(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := settings[config.SettingUpdatePrerelease]; got != tc.want {
				t.Fatalf("update.prerelease = %q，期望 %q", got, tc.want)
			}
		})
	}

	// 非法值返回 400 且不落库；错误文案由契约固定。
	rec := doJSONRequest(t, srv, http.MethodPut, "/api/settings", map[string]any{
		config.SettingUpdatePrerelease: "maybe",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法值状态码 = %d，期望 400", rec.Code)
	}
	var body settingFieldErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if body.Field != config.SettingUpdatePrerelease {
		t.Errorf("field = %q，期望 %q", body.Field, config.SettingUpdatePrerelease)
	}
	if body.Error != "接收测试版更新必须是布尔值" {
		t.Errorf("error = %q", body.Error)
	}
}
