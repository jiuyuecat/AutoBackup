package app

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"autobackup/internal/logfile"
	"autobackup/internal/web"
)

// recordingCloseSSEHandler 记录关闭流程是否调用了 CloseSSE。
type recordingCloseSSEHandler struct {
	closed chan struct{}
	once   sync.Once
}

func (h *recordingCloseSSEHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (h *recordingCloseSSEHandler) CloseSSE() {
	h.once.Do(func() { close(h.closed) })
}

func TestServeHTTPClosesSSEBeforeShutdown(t *testing.T) {
	logger, err := logfile.Open(logfile.Options{Dir: t.TempDir(), Level: "debug"})
	if err != nil {
		t.Fatalf("打开日志失败: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })

	addr := reserveLoopbackAddr(t)
	h := &recordingCloseSSEHandler{closed: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, logger, h, addr) }()

	// 等待监听真正可用，避免取消发生在 ListenAndServe 之前而跳过关闭段。
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("HTTP 服务未在 3s 内启动: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveHTTP 返回错误: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveHTTP 在取消后未退出")
	}

	select {
	case <-h.closed:
	default:
		t.Fatal("关闭流程未在 Shutdown 前调用 CloseSSE")
	}
}

// TestServeHTTPShutdownWithOpenSSE 验证真实场景：浏览器保持 /api/events
// 长连接时取消上下文，关闭流程应主动断开 SSE，在 5s 超时前完成且不产生
// WARN 日志。
func TestServeHTTPShutdownWithOpenSSE(t *testing.T) {
	sink := &shutdownLogSink{}
	logger, err := logfile.Open(logfile.Options{Dir: t.TempDir(), Level: "info", Sink: sink})
	if err != nil {
		t.Fatalf("打开日志失败: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })

	addr := reserveLoopbackAddr(t)
	webServer := web.New(web.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, logger, webServer, addr) }()

	// 关闭 keep-alive：默认 Transport 可能为请求预先建立一条不发送请求的
	// 空闲 TCP 连接，而 net/http 会把 StateNew 连接视为活跃直到满 5 秒
	// （issue 22682），导致 Shutdown 假性超时，与本测试要验证的 SSE 无关。
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	waitServerReady(t, client, addr)

	resp, err := client.Get("http://" + addr + "/api/events")
	if err != nil {
		cancel()
		t.Fatalf("建立 SSE 连接失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, "data: ") {
		cancel()
		t.Fatalf("未收到 SSE 首帧: line=%q err=%v", line, err)
	}

	start := time.Now()
	cancel()
	closeCh := make(chan string, 1)
	go func() {
		rest, _ := io.ReadAll(reader)
		closeCh <- string(rest)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveHTTP 返回错误: %v", err)
		}
		t.Logf("关闭耗时 %v", time.Since(start))
	case <-time.After(6 * time.Second):
		t.Fatalf("有 SSE 连接时关闭超过 6s 仍未完成，CloseSSE 未生效（日志: %v）", sink.all())
	}
	if elapsed := time.Since(start); elapsed >= 4*time.Second {
		t.Errorf("关闭耗时 %v，接近 5s 超时", elapsed)
	}
	select {
	case rest := <-closeCh:
		if !strings.Contains(rest, "event: close") {
			t.Errorf("客户端未收到 close 事件，剩余内容=%q", rest)
		}
	case <-time.After(2 * time.Second):
		t.Error("关闭后 SSE 连接未结束")
	}

	if sink.hasWarn("WebUI 关闭超时") {
		t.Error("关闭 SSE 后仍产生 WebUI 关闭超时 WARN 日志")
	}
}

type shutdownLogSink struct {
	mu   sync.Mutex
	logs []string
}

func (s *shutdownLogSink) AddLog(timeStr, level, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, level+" "+msg)
}

func (s *shutdownLogSink) hasWarn(marker string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, line := range s.logs {
		if strings.HasPrefix(line, "warn ") && strings.Contains(line, marker) {
			return true
		}
	}
	return false
}

func (s *shutdownLogSink) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.logs...)
}

func waitServerReady(t *testing.T, client *http.Client, addr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err := client.Get("http://" + addr + "/")
		if err == nil {
			_ = resp.Body.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("HTTP 服务未在 3s 内启动: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// reserveLoopbackAddr 预留一个空闲的回环端口：先监听再释放，交给 serveHTTP
// 使用。测试内不存在外部竞争时足够可靠。
func reserveLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听空闲端口失败: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("释放端口失败: %v", err)
	}
	return addr
}
