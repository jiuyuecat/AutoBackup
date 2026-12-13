package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"autobackup/internal/config"
	"autobackup/internal/update"
	"autobackup/internal/version"
)

// stubUpdate 替换包级检查函数，避免单测访问外网。
func stubUpdate(t *testing.T, fn func(context.Context, string, bool) (update.Result, error)) {
	t.Helper()
	old := checkUpdate
	checkUpdate = fn
	t.Cleanup(func() { checkUpdate = old })
}

func TestUpdateCheckAPI(t *testing.T) {
	stubUpdate(t, func(_ context.Context, current string, _ bool) (update.Result, error) {
		return update.Result{
			OK:             true,
			Status:         update.StatusUpdateAvailable,
			CurrentVersion: current,
			LatestVersion:  "v1.2.8",
			PublishedAt:    "2026-01-02T00:00:00Z",
			ReleaseNotes:   "notes",
			ReleaseURL:     "https://github.com/jiuyuecat/AutoBackup/releases/tag/v1.2.8",
			Assets:         []update.Asset{{Name: "a.zip", URL: "https://example/a.zip", Size: 7}},
			SourcesChecked: []string{"github", "gitee"},
			SourcesOK:      []string{"github"},
		}, nil
	})

	rec := doRequest(newTestServer(t, nil), http.MethodGet, "/api/update/check")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}

	var body update.Result
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !body.OK || body.Status != update.StatusUpdateAvailable {
		t.Errorf("ok/status = %v/%q", body.OK, body.Status)
	}
	// 本地版本取 internal/version.Version。
	if body.CurrentVersion != version.Version {
		t.Errorf("current_version = %q，期望 %q", body.CurrentVersion, version.Version)
	}
	if body.LatestVersion != "v1.2.8" || len(body.Assets) != 1 || body.Assets[0].Size != 7 {
		t.Errorf("latest/assets = %q/%+v", body.LatestVersion, body.Assets)
	}
	if strings.Join(body.SourcesOK, ",") != "github" {
		t.Errorf("sources_ok = %v", body.SourcesOK)
	}
}

// TestUpdateCheckAPIIncludePrerelease 验证 includePrerelease 来自
// update.prerelease 设置：默认 false，置为 true 后传给 checkUpdate。
func TestUpdateCheckAPIIncludePrerelease(t *testing.T) {
	cases := []struct {
		name      string
		setValue  string
		wantValue bool
	}{
		{name: "默认 false", setValue: "", wantValue: false},
		{name: "显式 false", setValue: "false", wantValue: false},
		{name: "true", setValue: "true", wantValue: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, store := newStoreEnv(t)
			if tc.setValue != "" {
				if err := store.SetSetting(t.Context(), config.SettingUpdatePrerelease, tc.setValue); err != nil {
					t.Fatalf("写入设置失败: %v", err)
				}
			}

			var got bool
			var called bool
			stubUpdate(t, func(_ context.Context, _ string, includePrerelease bool) (update.Result, error) {
				called = true
				got = includePrerelease
				return update.Result{OK: true, Status: update.StatusUpToDate, Assets: []update.Asset{}}, nil
			})

			rec := doRequest(srv, http.MethodGet, "/api/update/check")
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
			}
			if !called {
				t.Fatal("checkUpdate 未被调用")
			}
			if got != tc.wantValue {
				t.Fatalf("includePrerelease = %v，期望 %v", got, tc.wantValue)
			}
		})
	}
}

// TestUpdateCheckAPIStoreNilUsesFalse 验证没有设置存储时按 false 处理。
func TestUpdateCheckAPIStoreNilUsesFalse(t *testing.T) {
	var got bool
	var called bool
	stubUpdate(t, func(_ context.Context, _ string, includePrerelease bool) (update.Result, error) {
		called = true
		got = includePrerelease
		return update.Result{OK: true, Status: update.StatusUpToDate, Assets: []update.Asset{}}, nil
	})

	rec := doRequest(newTestServer(t, nil), http.MethodGet, "/api/update/check")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	if !called {
		t.Fatal("checkUpdate 未被调用")
	}
	if got {
		t.Fatal("store 为 nil 时 includePrerelease 应为 false")
	}
}

// TestUpdateCheckAPISettingsErrorDoesNotBlock 验证读设置失败不阻断检查更新，
// 且按默认 false 处理。关闭数据库连接即可稳定构造读取失败。
func TestUpdateCheckAPISettingsErrorDoesNotBlock(t *testing.T) {
	srv, store := newStoreEnv(t)
	if err := store.Close(); err != nil {
		t.Fatalf("关闭测试数据库失败: %v", err)
	}

	var got bool
	var called bool
	stubUpdate(t, func(_ context.Context, _ string, includePrerelease bool) (update.Result, error) {
		called = true
		got = includePrerelease
		return update.Result{OK: true, Status: update.StatusUpToDate, Assets: []update.Asset{}}, nil
	})

	rec := doRequest(srv, http.MethodGet, "/api/update/check")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	if !called {
		t.Fatal("读设置失败时 checkUpdate 仍应被调用")
	}
	if got {
		t.Fatal("读设置失败时 includePrerelease 应为 false")
	}
}

func TestUpdateCheckAPIErrorReturns503(t *testing.T) {
	stubUpdate(t, func(context.Context, string, bool) (update.Result, error) {
		return update.Result{}, errors.New("network down")
	})

	rec := doRequest(newTestServer(t, nil), http.MethodGet, "/api/update/check")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("状态码 = %d，期望 503", rec.Code)
	}

	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if body.OK {
		t.Error("ok 应为 false")
	}
	if body.Error == "" {
		t.Error("error 不应为空")
	}
}

func TestUpdateCheckAPIMethodNotAllowed(t *testing.T) {
	rec := doRequest(newTestServer(t, nil), http.MethodPost, "/api/update/check")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d，期望 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Errorf("Allow = %q", got)
	}
}

func TestUpdateCheckAPIDevBuild(t *testing.T) {
	stubUpdate(t, func(_ context.Context, current string, _ bool) (update.Result, error) {
		return update.Result{
			OK:             true,
			Status:         update.StatusDevBuild,
			CurrentVersion: current,
			Assets:         []update.Asset{},
			SourcesChecked: []string{},
			SourcesOK:      []string{},
		}, nil
	})

	rec := doRequest(newTestServer(t, nil), http.MethodGet, "/api/update/check")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"status":"dev_build"`) {
		t.Errorf("响应应包含 dev_build: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"assets":[]`) {
		t.Errorf("assets 应为空数组: %s", rec.Body.String())
	}
}
