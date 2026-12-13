package web

import (
	"encoding/json"
	"io"
	"net/http"
	"time"
)

const (
	// 500ms 兜底刷新：即使订阅通知丢失，前端也能在一个周期内看到最新状态。
	eventRefreshInterval = 500 * time.Millisecond
	// 15s 心跳，避免代理/浏览器因空闲断开长连接。
	eventHeartbeatInterval = 15 * time.Second

	// sseCloseEvent 是服务关闭前发给订阅者的结束帧。前端收到后按 EventSource
	// 默认策略重连即可；服务此时正在退出，重连失败属正常。
	sseCloseEvent = "event: close\ndata: {}\n\n"
)

// sseClient 表示一个存活的 SSE 连接。done 由 CloseSSE 关闭，处理协程观察到
// 后自行写出结束帧并返回。
//
// 结束帧只由处理协程写入：http.ResponseWriter 不允许在 handler 返回后被其他
// goroutine 使用，也不能与 handler 的写入并发；因此 CloseSSE 只做非阻塞的信号
// 关闭，不直接操作 writer。
type sseClient struct {
	w       io.Writer
	flusher http.Flusher
	done    chan struct{}
}

// registerSSEClient 登记连接。返回 false 表示服务已进入关闭流程，调用方应
// 立即发送结束帧并返回，避免新连接拖住 Shutdown。
func (s *Server) registerSSEClient(c *sseClient) bool {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	if s.sseShutdown {
		return false
	}
	s.sseClients[c] = struct{}{}
	return true
}

// unregisterSSEClient 注销连接；对已清空的集合重复调用是幂等的。
func (s *Server) unregisterSSEClient(c *sseClient) {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	delete(s.sseClients, c)
}

// CloseSSE 通知所有 SSE 订阅者结束并清空登记表。
//
// 它只关闭每个客户端的 done 通道；各自的处理协程被唤醒后写出结束帧并返回，
// 从而让 http.Server.Shutdown 不必等待这些永不空闲的长连接。可重复调用。
func (s *Server) CloseSSE() {
	s.sseMu.Lock()
	s.sseShutdown = true
	clients := s.sseClients
	s.sseClients = make(map[*sseClient]struct{})
	s.sseMu.Unlock()

	for c := range clients {
		close(c.done)
	}
}

// writeCloseEvent 写出结束帧并 flush；错误只表示客户端已断开，忽略即可。
func writeCloseEvent(w io.Writer, flusher http.Flusher) {
	if _, err := io.WriteString(w, sseCloseEvent); err != nil {
		return
	}
	flusher.Flush()
}

// handleEvents 通过 Server-Sent Events 推送状态快照。
//
// 连接建立后立即发送一帧，之后在 Bus 变更通知或 500ms ticker 触发时发送；
// 请求 context 取消、写入失败或服务关闭（CloseSSE）时立即退出，不遗留
// goroutine。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r, "GET")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, "streaming not supported")
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	// 先订阅再取首帧，避免在“首帧快照”与“订阅生效”之间漏掉一次变更。
	changes, cancel := s.bus.Subscribe()
	defer cancel()

	// 先登记再写响应头：即使关闭流程恰好在此刻开始，也能保证连接要么被
	// CloseSSE 通知、要么在登记时直接看到 sseShutdown。
	client := &sseClient{w: w, flusher: flusher, done: make(chan struct{})}
	registered := s.registerSSEClient(client)
	defer s.unregisterSSEClient(client)

	w.WriteHeader(http.StatusOK)
	if !registered {
		writeCloseEvent(w, flusher)
		return
	}
	// 首帧必须无条件序列化：缓存可能来自其他订阅者，但仍要保证新连接立刻
	// 拿到当前完整快照（空切片为 [] 等格式约定由 Snapshot 保证）。
	if err := s.writeSnapshotEvent(w, flusher, true); err != nil {
		return
	}

	refresh := time.NewTicker(eventRefreshInterval)
	defer refresh.Stop()
	heartbeat := time.NewTicker(eventHeartbeatInterval)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-client.done:
			writeCloseEvent(w, flusher)
			return
		case _, open := <-changes:
			if !open {
				return
			}
			if err := s.writeSnapshotEvent(w, flusher, false); err != nil {
				return
			}
		case <-refresh.C:
			if err := s.writeSnapshotEvent(w, flusher, false); err != nil {
				return
			}
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// snapshotBytes 返回当前快照的 JSON 字节，按 Bus 版本号缓存。
//
// force 为 true 时无条件重新序列化（用于新订阅者首帧）；否则版本未变则直接
// 复用缓存，跳过 Snapshot 的深拷贝与 json.Marshal。版本号在序列化前读取，
// 因此缓存只会“偏旧”不会“偏新”：若读取版本后状态又发生变更，下一帧会因
// 版本不一致而重新序列化，不会永久发送过期数据。
//
// 返回的字节切片在缓存替换后不会再被修改，可安全地被多个 SSE 连接共享。
func (s *Server) snapshotBytes(force bool) ([]byte, error) {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()

	version := s.bus.Version()
	if !force && s.snapValid && s.snapVersion == version {
		return s.snapData, nil
	}
	data, err := json.Marshal(s.bus.Snapshot())
	if err != nil {
		return nil, err
	}
	s.snapVersion = version
	s.snapData = data
	s.snapValid = true
	return data, nil
}

// writeSnapshotEvent 写出一帧 `data: <json>\n\n` 并立即 flush。
func (s *Server) writeSnapshotEvent(w io.Writer, flusher http.Flusher, force bool) error {
	data, err := s.snapshotBytes(force)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(w, "data: "); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "\n\n"); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}
