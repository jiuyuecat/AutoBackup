package web

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// sseClientCount 返回当前登记的 SSE 客户端数量，供测试观察内部状态。
func (s *Server) sseClientCount() int {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	return len(s.sseClients)
}

// startFakeSSE 在后台启动一个 handleEvents 处理协程，返回处理器退出信号。
// 调用方通过流式 recorder 判断连接已建立。
func startFakeSSE(t *testing.T, s *Server, ctx context.Context) (*streamingRecorder, <-chan struct{}) {
	t.Helper()
	rec := newStreamingRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleEvents(rec, req)
	}()
	return rec, done
}

func TestCloseSSEDisconnectsAllClients(t *testing.T) {
	s := newTestServer(t, nil)

	const n = 3
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	recorders := make([]*streamingRecorder, n)
	dones := make([]<-chan struct{}, n)
	for i := 0; i < n; i++ {
		recorders[i], dones[i] = startFakeSSE(t, s, ctx)
	}

	if !waitFor(2*time.Second, func() bool {
		for _, rec := range recorders {
			if len(rec.snapshots()) == 0 {
				return false
			}
		}
		return s.sseClientCount() == n
	}) {
		t.Fatalf("2s 内未建立 %d 个 SSE 订阅，当前 %d", n, s.sseClientCount())
	}

	s.CloseSSE()

	for i, done := range dones {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("CloseSSE 后客户端 %d 未退出", i)
		}
	}

	if got := s.sseClientCount(); got != 0 {
		t.Errorf("CloseSSE 后客户端集合未清空，剩余 %d", got)
	}
	for i, rec := range recorders {
		if !strings.Contains(rec.body(), "event: close\ndata: {}\n\n") {
			t.Errorf("客户端 %d 未收到 close 事件，body=%q", i, rec.body())
		}
	}

	// 重复调用应保持幂等，不得 panic。
	s.CloseSSE()
	if got := s.sseClientCount(); got != 0 {
		t.Errorf("第二次 CloseSSE 后客户端集合 = %d", got)
	}
}

func TestEventsAfterCloseReturnsImmediately(t *testing.T) {
	s := newTestServer(t, nil)
	s.CloseSSE()

	rec := newStreamingRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/events", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleEvents(rec, req)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("关闭后新建 SSE 连接未立即返回")
	}

	if got := s.sseClientCount(); got != 0 {
		t.Errorf("关闭后新连接不应登记，当前 %d", got)
	}
	if rec.statusCode() != http.StatusOK {
		t.Errorf("状态码 = %d，期望 200", rec.statusCode())
	}
	if !strings.Contains(rec.body(), "event: close") {
		t.Errorf("关闭后新连接未收到 close 事件，body=%q", rec.body())
	}
}

// TestCloseSSEEndsRealConnections 用真实 HTTP 连接验证：CloseSSE 后客户端
// 能收到 close 事件，且连接随之结束（对应 Shutdown 不再被长连接拖住）。
func TestCloseSSEEndsRealConnections(t *testing.T) {
	s := newTestServer(t, nil)
	ts := httptest.NewServer(s)
	defer ts.Close()

	const n = 2
	client := &http.Client{Timeout: 10 * time.Second}
	readers := make([]*bufio.Reader, n)
	bodies := make([]io.ReadCloser, n)
	for i := 0; i < n; i++ {
		resp, err := client.Get(ts.URL + "/api/events")
		if err != nil {
			t.Fatalf("建立 SSE 连接 %d 失败: %v", i, err)
		}
		bodies[i] = resp.Body
		readers[i] = bufio.NewReader(resp.Body)
		line, err := readers[i].ReadString('\n')
		if err != nil {
			t.Fatalf("读取客户端 %d 首帧失败: %v", i, err)
		}
		if !strings.HasPrefix(line, "data: ") {
			t.Fatalf("客户端 %d 首帧 = %q，期望 data 事件", i, line)
		}
	}
	if !waitFor(2*time.Second, func() bool { return s.sseClientCount() == n }) {
		t.Fatalf("2s 内未登记 %d 个连接，当前 %d", n, s.sseClientCount())
	}

	s.CloseSSE()

	for i := 0; i < n; i++ {
		rest, err := io.ReadAll(readers[i])
		if err != nil {
			t.Errorf("读取客户端 %d 剩余内容失败: %v", i, err)
		}
		if !strings.Contains(string(rest), "event: close") {
			t.Errorf("客户端 %d 未收到 close 事件，剩余内容=%q", i, rest)
		}
		_ = bodies[i].Close()
	}
	if got := s.sseClientCount(); got != 0 {
		t.Errorf("CloseSSE 后客户端集合 = %d", got)
	}
}

func TestCloseSSEConcurrent(t *testing.T) {
	s := newTestServer(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec, done := startFakeSSE(t, s, ctx)
	if !waitFor(2*time.Second, func() bool {
		return len(rec.snapshots()) > 0 && s.sseClientCount() == 1
	}) {
		t.Fatal("SSE 订阅未建立")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.CloseSSE()
		}()
	}
	wg.Wait()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("并发 CloseSSE 后客户端未退出")
	}
	if got := s.sseClientCount(); got != 0 {
		t.Errorf("并发 CloseSSE 后客户端集合 = %d", got)
	}
}
