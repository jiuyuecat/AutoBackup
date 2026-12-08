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
)

// handleEvents 通过 Server-Sent Events 推送状态快照。
//
// 连接建立后立即发送一帧，之后在 Bus 变更通知或 500ms ticker 触发时发送；
// 请求 context 取消或写入失败时立即退出，不遗留 goroutine。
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

	w.WriteHeader(http.StatusOK)
	if err := s.writeSnapshotEvent(w, flusher); err != nil {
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
		case _, open := <-changes:
			if !open {
				return
			}
			if err := s.writeSnapshotEvent(w, flusher); err != nil {
				return
			}
		case <-refresh.C:
			if err := s.writeSnapshotEvent(w, flusher); err != nil {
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

// writeSnapshotEvent 写出一帧 `data: <json>\n\n` 并立即 flush。
func (s *Server) writeSnapshotEvent(w io.Writer, flusher http.Flusher) error {
	data, err := json.Marshal(s.bus.Snapshot())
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
