package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/autoupdate"
	"autobackup/internal/fsutil"
	"autobackup/internal/update"
)

// updateTestEnv 汇总被替换的包级变量，t.Cleanup 时恢复，避免测试互相污染。
type updateTestEnv struct {
	checksums  string
	gzBody     string
	downloaded []string
	started    []string
	startErr   error
}

// newUpdateTestEnv 启动一个本地 HTTP 服务提供 checksums.txt 与 gz，并替换
// 下载源、HTTP 客户端、可执行文件路径、下载与启动函数。
func newUpdateTestEnv(t *testing.T, latest string) *updateTestEnv {
	t.Helper()
	env := &updateTestEnv{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "checksums.txt":
			_, _ = w.Write([]byte(env.checksums))
		default:
			_, _ = w.Write([]byte(env.gzBody))
		}
	}))
	t.Cleanup(srv.Close)

	oldURLs := updateSourceURLs
	updateSourceURLs = map[string]string{"gitee": srv.URL, "github": srv.URL}
	oldClient := updateHTTPClient
	updateHTTPClient = srv.Client()

	exeDir := t.TempDir()
	oldExe := updateExecutable
	updateExecutable = func() (string, error) {
		return filepath.Join(exeDir, "autobackup"+assetExt(fsutil.AssetGZName("v1"))), nil
	}
	oldDownload := downloadUpdateGZ
	downloadUpdateGZ = func(_ context.Context, _ *http.Client, url, sha, dest string) (int64, error) {
		env.downloaded = append(env.downloaded, url+" "+sha)
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return 0, err
		}
		if err := os.WriteFile(dest, []byte("new-binary"), 0o644); err != nil {
			return 0, err
		}
		return int64(len("new-binary")), nil
	}
	oldStart := startUpdateProcess
	startUpdateProcess = func(path string, args []string, _ *os.ProcAttr) error {
		env.started = append(env.started, path+" "+strings.Join(args, " "))
		return env.startErr
	}
	oldGate := updateGateBusy
	updateGateBusy = func(*Server) bool { return false }

	stubUpdate(t, func(_ context.Context, current string, _ bool) (update.Result, error) {
		return update.Result{
			OK:             true,
			Status:         update.StatusUpdateAvailable,
			CurrentVersion: current,
			LatestVersion:  latest,
		}, nil
	})

	t.Cleanup(func() {
		updateSourceURLs = oldURLs
		updateHTTPClient = oldClient
		updateExecutable = oldExe
		downloadUpdateGZ = oldDownload
		startUpdateProcess = oldStart
		updateGateBusy = oldGate
	})

	gz := fsutil.AssetGZName(latest)
	env.checksums = strings.Repeat("a", 64) + "  " + gz + "\n"
	env.gzBody = "gz"
	return env
}

// postUpdate 发送带 source 的 JSON 请求。
func postUpdate(t *testing.T, s *Server, path, source string) *httptest.ResponseRecorder {
	t.Helper()
	body := []byte(`{"source":"` + source + `"}`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestUpdateApplySuccess(t *testing.T) {
	env := newUpdateTestEnv(t, "v1.2.8")
	s := newTestServer(t, nil)

	rec := postUpdate(t, s, "/api/update/apply", "gitee")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	var body updateApplyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !body.OK || body.Stage != "restarting" || body.LatestVersion != "v1.2.8" {
		t.Fatalf("响应 = %+v", body)
	}
	if !strings.Contains(body.Message, "关闭当前程序") {
		t.Errorf("message = %q", body.Message)
	}
	if len(env.downloaded) != 1 || !strings.Contains(env.downloaded[0], fsutil.AssetGZName("v1.2.8")) {
		t.Fatalf("下载调用 = %v", env.downloaded)
	}
	if !strings.Contains(env.downloaded[0], strings.Repeat("a", 64)) {
		t.Errorf("未使用 checksums 中的 SHA256: %v", env.downloaded[0])
	}
	if len(env.started) != 1 {
		t.Fatalf("启动更新器调用 = %v", env.started)
	}
	if !strings.Contains(env.started[0], "--apply-update=") || !strings.Contains(env.started[0], "autobackup-new") {
		t.Errorf("更新器参数 = %q", env.started[0])
	}
}

func TestUpdateApplyRejectsBadSource(t *testing.T) {
	newUpdateTestEnv(t, "v1.2.8")
	s := newTestServer(t, nil)
	rec := postUpdate(t, s, "/api/update/apply", "ftp")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400，响应 %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "source") {
		t.Errorf("响应缺少 source 提示: %s", rec.Body.String())
	}
}

func TestUpdateApplyBusyConflict(t *testing.T) {
	newUpdateTestEnv(t, "v1.2.8")
	oldGate := updateGateBusy
	updateGateBusy = func(*Server) bool { return true }
	t.Cleanup(func() { updateGateBusy = oldGate })

	s := newTestServer(t, nil)
	rec := postUpdate(t, s, "/api/update/apply", "gitee")
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d，期望 409，响应 %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "有任务正在运行") {
		t.Errorf("响应 = %s", rec.Body.String())
	}
}

func TestUpdateApplyNoNewVersion(t *testing.T) {
	newUpdateTestEnv(t, "v1.2.8")
	stubUpdate(t, func(_ context.Context, _ string, _ bool) (update.Result, error) {
		return update.Result{OK: true, Status: update.StatusUpToDate}, nil
	})
	s := newTestServer(t, nil)
	rec := postUpdate(t, s, "/api/update/apply", "gitee")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400，响应 %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "没有可用的新版本") {
		t.Errorf("响应 = %s", rec.Body.String())
	}
}

// TestUpdateApplyNoWritePermission 用“可执行文件路径的父级是一个普通文件”
// 让 tmp 目录创建失败，模拟程序目录不可写。
func TestUpdateApplyNoWritePermission(t *testing.T) {
	newUpdateTestEnv(t, "v1.2.8")
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("准备阻塞文件失败: %v", err)
	}
	oldExe := updateExecutable
	updateExecutable = func() (string, error) { return filepath.Join(blocker, "autobackup"), nil }
	t.Cleanup(func() { updateExecutable = oldExe })

	s := newTestServer(t, nil)
	rec := postUpdate(t, s, "/api/update/apply", "gitee")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("状态码 = %d，期望 403，响应 %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "无写入权限") {
		t.Errorf("响应 = %s", rec.Body.String())
	}
}

func TestUpdateApplyMissingChecksum(t *testing.T) {
	env := newUpdateTestEnv(t, "v1.2.8")
	env.checksums = strings.Repeat("b", 64) + "  other.gz\n"

	s := newTestServer(t, nil)
	rec := postUpdate(t, s, "/api/update/apply", "gitee")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500，响应 %s", rec.Code, rec.Body.String())
	}
	if len(env.downloaded) != 0 {
		t.Errorf("校验失败后不应下载: %v", env.downloaded)
	}
}

func TestUpdateApplyStartFailure(t *testing.T) {
	env := newUpdateTestEnv(t, "v1.2.8")
	env.startErr = errors.New("boom")

	s := newTestServer(t, nil)
	rec := postUpdate(t, s, "/api/update/apply", "gitee")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500，响应 %s", rec.Code, rec.Body.String())
	}
}

func TestUpdateApplyRejectsGet(t *testing.T) {
	newUpdateTestEnv(t, "v1.2.8")
	s := newTestServer(t, nil)
	rec := doRequest(s, http.MethodGet, "/api/update/apply")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d，期望 405", rec.Code)
	}
}

func TestUpdateDownloadSuccess(t *testing.T) {
	env := newUpdateTestEnv(t, "v1.2.8")
	s := newTestServer(t, nil)

	rec := postUpdate(t, s, "/api/update/download", "github")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	var body updateDownloadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !body.OK || body.Version != "v1.2.8" {
		t.Fatalf("响应 = %+v", body)
	}
	base := filepath.Base(body.Path)
	if !strings.HasPrefix(base, "autobackup-v1.2.8_") {
		t.Errorf("文件名 = %q", base)
	}
	if !strings.Contains(base, assetPlatform(fsutil.AssetGZName("v1.2.8"))) {
		t.Errorf("文件名未含平台: %q", base)
	}
	if _, err := os.Stat(body.Path); err != nil {
		t.Errorf("下载产物不存在: %v", err)
	}
	if len(env.started) != 0 {
		t.Errorf("下载接口不应启动更新器: %v", env.started)
	}
}

func TestUpdateDownloadBadSource(t *testing.T) {
	newUpdateTestEnv(t, "v1.2.8")
	s := newTestServer(t, nil)
	rec := postUpdate(t, s, "/api/update/download", "ftp")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400", rec.Code)
	}
}

// TestUpdateApplyRealDownload 用真实的 autoupdate.DownloadGZ 对本地 httptest
// 服务做一次端到端下载+校验+解压，确认临时程序内容正确。
func TestUpdateApplyRealDownload(t *testing.T) {
	env := newUpdateTestEnv(t, "v1.2.8")
	gzName := fsutil.AssetGZName("v1.2.8")

	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte("real-binary-content")); err != nil {
		t.Fatalf("写 gzip 失败: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 gzip 失败: %v", err)
	}
	env.gzBody = compressed.String()
	sum := sha256.Sum256(compressed.Bytes())
	env.checksums = hex.EncodeToString(sum[:]) + "  " + gzName + "\n"
	downloadUpdateGZ = autoupdate.DownloadGZ

	s := newTestServer(t, nil)
	rec := postUpdate(t, s, "/api/update/apply", "gitee")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	if len(env.started) != 1 {
		t.Fatalf("应启动更新器: %v", env.started)
	}

	exe, err := updateExecutable()
	if err != nil {
		t.Fatalf("取可执行路径失败: %v", err)
	}
	newExe := filepath.Join(filepath.Dir(exe), "tmp", "autobackup-new"+assetExt(gzName))
	data, err := os.ReadFile(newExe)
	if err != nil {
		t.Fatalf("读取临时程序失败: %v", err)
	}
	if string(data) != "real-binary-content" {
		t.Errorf("临时程序内容 = %q", data)
	}
}

// TestUpdateApplyChecksumMismatch 验证真实下载路径在 SHA256 不符时返回 500
// 且不启动更新器。
func TestUpdateApplyChecksumMismatch(t *testing.T) {
	env := newUpdateTestEnv(t, "v1.2.8")
	gzName := fsutil.AssetGZName("v1.2.8")
	env.checksums = strings.Repeat("d", 64) + "  " + gzName + "\n"
	env.gzBody = "not-matching"
	downloadUpdateGZ = autoupdate.DownloadGZ

	s := newTestServer(t, nil)
	rec := postUpdate(t, s, "/api/update/apply", "gitee")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500，响应 %s", rec.Code, rec.Body.String())
	}
	if len(env.started) != 0 {
		t.Errorf("校验失败不应启动更新器: %v", env.started)
	}
}

func TestAssetHelpers(t *testing.T) {
	cases := []struct {
		gzName   string
		ext      string
		platform string
	}{
		{"autobackup_win_x64.exe.gz", ".exe", "win_x64"},
		{"autobackup_linux_x64.gz", "", "linux_x64"},
		{"other.gz", "", "other"},
	}
	for _, tc := range cases {
		if got := assetExt(tc.gzName); got != tc.ext {
			t.Errorf("assetExt(%q) = %q，期望 %q", tc.gzName, got, tc.ext)
		}
		if got := assetPlatform(tc.gzName); got != tc.platform {
			t.Errorf("assetPlatform(%q) = %q，期望 %q", tc.gzName, got, tc.platform)
		}
	}
	if got := trimVersionPrefix("v1.2.8"); got != "1.2.8" {
		t.Errorf("trimVersionPrefix = %q", got)
	}
	if got := joinUpdateURL("https://x/bin/", "a.gz"); got != "https://x/bin/a.gz" {
		t.Errorf("joinUpdateURL = %q", got)
	}
}

// TestFetchUpdateChecksumHTTPError 覆盖 checksums.txt 返回非 200 的路径。
func TestFetchUpdateChecksumHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	oldClient := updateHTTPClient
	updateHTTPClient = srv.Client()
	t.Cleanup(func() { updateHTTPClient = oldClient })

	if _, err := fetchUpdateChecksum(context.Background(), srv.URL, "a.gz"); err == nil {
		t.Fatal("期望错误")
	}
}

// TestParseChecksumsCompat 确认依赖包的解析结果与预期一致，作为 API 层
// 取 SHA256 的契约保障。
func TestParseChecksumsCompat(t *testing.T) {
	sum := strings.Repeat("c", 64)
	got := autoupdate.ParseChecksums([]byte(sum + " *autobackup_linux_x64.gz\n"))
	if got["autobackup_linux_x64.gz"] != sum {
		t.Fatalf("解析结果 = %v", got)
	}
}
