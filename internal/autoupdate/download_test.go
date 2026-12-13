package autoupdate

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func gzBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatalf("gzip 写入失败: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip 关闭失败: %v", err)
	}
	return buf.Bytes()
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// serveOnce 起一个只返回固定 body 的服务；handler 可选地覆盖响应。
func serveOnce(t *testing.T, status int, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("期望文件不存在: %s (err=%v)", path, err)
	}
}

func TestDownloadGZSuccess(t *testing.T) {
	content := bytes.Repeat([]byte("AutoBackup payload\n"), 1024)
	archive := gzBytes(t, content)
	sum := shaHex(archive)

	var gotUA string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotUA = r.Header.Get("User-Agent")
		mu.Unlock()
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)

	dest := filepath.Join(t.TempDir(), "autobackup.bin")
	n, err := DownloadGZ(context.Background(), srv.Client(), srv.URL, sum, dest)
	if err != nil {
		t.Fatalf("DownloadGZ 失败: %v", err)
	}
	if n != int64(len(content)) {
		t.Fatalf("返回解压字节数 = %d, want %d", n, len(content))
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("读取目标失败: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("解压内容不一致: got %d bytes", len(got))
	}
	mu.Lock()
	ua := gotUA
	mu.Unlock()
	if ua != "autobackup" {
		t.Fatalf("User-Agent = %q, want autobackup", ua)
	}
	assertAbsent(t, dest+".tmp")
	assertAbsent(t, dest+".tmp2")
}

func TestDownloadGZUppercaseSHA(t *testing.T) {
	content := []byte("uppercase sha accepted")
	archive := gzBytes(t, content)
	sum := strings.ToUpper(shaHex(archive))
	srv := serveOnce(t, http.StatusOK, archive)

	dest := filepath.Join(t.TempDir(), "out.bin")
	if _, err := DownloadGZ(context.Background(), srv.Client(), srv.URL, sum, dest); err != nil {
		t.Fatalf("大写摘要应通过: %v", err)
	}
}

func TestDownloadGZWrongSHA(t *testing.T) {
	archive := gzBytes(t, []byte("some content"))
	wrong := shaHex([]byte("different content"))
	srv := serveOnce(t, http.StatusOK, archive)

	dest := filepath.Join(t.TempDir(), "out.bin")
	_, err := DownloadGZ(context.Background(), srv.Client(), srv.URL, wrong, dest)
	if err == nil {
		t.Fatal("摘要不匹配应报错")
	}
	if !strings.Contains(err.Error(), "SHA256") {
		t.Fatalf("错误未提及 SHA256: %v", err)
	}
	assertAbsent(t, dest)
	assertAbsent(t, dest+".tmp")
	assertAbsent(t, dest+".tmp2")
}

func TestDownloadGZNotGzip(t *testing.T) {
	body := []byte("this is not gzip data")
	srv := serveOnce(t, http.StatusOK, body)

	dest := filepath.Join(t.TempDir(), "out.bin")
	_, err := DownloadGZ(context.Background(), srv.Client(), srv.URL, shaHex(body), dest)
	if err == nil {
		t.Fatal("非 gzip 数据应报错")
	}
	assertAbsent(t, dest)
	assertAbsent(t, dest+".tmp2")
}

func TestDownloadGZStatus404(t *testing.T) {
	srv := serveOnce(t, http.StatusNotFound, []byte("not found"))
	dest := filepath.Join(t.TempDir(), "out.bin")
	_, err := DownloadGZ(context.Background(), srv.Client(), srv.URL, strings.Repeat("0", 64), dest)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("期望 404 错误，实际: %v", err)
	}
	assertAbsent(t, dest)
}

func TestDownloadGZRejectsOversizedContentLength(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "104857601") // maxDownloadBytes+1
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	dest := filepath.Join(t.TempDir(), "out.bin")
	_, err := DownloadGZ(context.Background(), srv.Client(), srv.URL, strings.Repeat("0", 64), dest)
	if err == nil || !strings.Contains(err.Error(), "过大") {
		t.Fatalf("期望超限错误，实际: %v", err)
	}
	assertAbsent(t, dest)
}

func TestDownloadGZCancelled(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()

	dest := filepath.Join(t.TempDir(), "out.bin")
	_, err := DownloadGZ(ctx, srv.Client(), srv.URL, strings.Repeat("0", 64), dest)
	if err == nil {
		t.Fatal("取消后应返回错误")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("期望 context.Canceled，实际: %v", err)
	}
	assertAbsent(t, dest)
	assertAbsent(t, dest+".tmp")
}

func TestDownloadToDirCreatesDirectory(t *testing.T) {
	content := []byte("payload for dir download")
	archive := gzBytes(t, content)
	srv := serveOnce(t, http.StatusOK, archive)

	dir := filepath.Join(t.TempDir(), "nested", "updates")
	finalName := "autobackup-v1.2.8-002_linux_x64"
	got, err := DownloadToDir(context.Background(), srv.Client(), srv.URL, shaHex(archive), dir, finalName)
	if err != nil {
		t.Fatalf("DownloadToDir 失败: %v", err)
	}
	want := filepath.Join(dir, finalName)
	if got != want {
		t.Fatalf("返回路径 = %q, want %q", got, want)
	}
	data, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("读取文件失败: %v", err)
	}
	if !bytes.Equal(data, content) {
		t.Fatalf("内容不一致: got %d bytes", len(data))
	}
}

func TestDownloadGZOverwritesExisting(t *testing.T) {
	archive := gzBytes(t, []byte("new content"))
	dest := filepath.Join(t.TempDir(), "out.bin")
	if err := os.WriteFile(dest, []byte("old content"), 0o644); err != nil {
		t.Fatalf("预置目标失败: %v", err)
	}
	srv := serveOnce(t, http.StatusOK, archive)
	if _, err := DownloadGZ(context.Background(), srv.Client(), srv.URL, shaHex(archive), dest); err != nil {
		t.Fatalf("覆盖下载失败: %v", err)
	}
	got, _ := os.ReadFile(dest)
	if string(got) != "new content" {
		t.Fatalf("目标未覆盖: %q", got)
	}
}

func TestParseChecksums(t *testing.T) {
	sha1 := strings.Repeat("a", 64)
	sha2 := strings.Repeat("B", 64)
	data := []byte(
		"# generated by build.sh\r\n" +
			sha1 + " *autobackup_win_x64.exe.gz\r\n" +
			sha2 + "  autobackup_linux_x64.gz\r\n" +
			"\r\n" +
			"malformed-line\r\n" +
			"short *ignored.gz\r\n",
	)
	got := ParseChecksums(data)
	if len(got) != 2 {
		t.Fatalf("解析条目数 = %d, want 2: %#v", len(got), got)
	}
	if got["autobackup_win_x64.exe.gz"] != sha1 {
		t.Fatalf("win 摘要 = %q, want %q", got["autobackup_win_x64.exe.gz"], sha1)
	}
	if got["autobackup_linux_x64.gz"] != strings.ToLower(sha2) {
		t.Fatalf("linux 摘要未小写: %q", got["autobackup_linux_x64.gz"])
	}
}

func TestParseChecksumsRealFormat(t *testing.T) {
	// 与 bin/checksums.txt 的实际格式一致（二进制模式 * 前缀）。
	sha := "88b7a63dae91c81594ced140fb5a8dda3c91539362b83921926e52a4862d1570"
	got := ParseChecksums([]byte(sha + " *autobackup_win_x64.exe.gz\n"))
	if got["autobackup_win_x64.exe.gz"] != sha {
		t.Fatalf("实际格式解析失败: %#v", got)
	}
}

func TestDownloadGZContextTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	dest := filepath.Join(t.TempDir(), "out.bin")
	_, err := DownloadGZ(ctx, srv.Client(), srv.URL, strings.Repeat("0", 64), dest)
	if err == nil {
		t.Fatal("超时应返回错误")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("期望 DeadlineExceeded，实际: %v", err)
	}
	assertAbsent(t, dest+".tmp")
}
