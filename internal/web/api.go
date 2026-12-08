package web

import "net/http"

// handleState 输出完整状态快照。快照本身就是 JSON 对象，不再包一层 ok，
// 字段与 docs/DEVELOPMENT.md 第 14.3 节的示例保持一致。
func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	writeJSON(w, r, http.StatusOK, s.bus.Snapshot())
}

type versionBody struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
}

// handleVersion 供前端“关于”页与部署检查使用。
func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}
	writeJSON(w, r, http.StatusOK, versionBody{OK: true, Version: s.version})
}
