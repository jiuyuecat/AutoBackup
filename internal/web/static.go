package web

import (
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

var staticContentTypes = map[string]string{
	".html":  "text/html; charset=utf-8",
	".htm":   "text/html; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".json":  "application/json; charset=utf-8",
	".map":   "application/json; charset=utf-8",
	".svg":   "image/svg+xml",
	".ico":   "image/x-icon",
	".png":   "image/png",
	".woff":  "font/woff",
	".woff2": "font/woff2",
}

// handleStatic 提供前端资源：/ 与未知无扩展名路径回退 index.html，
// 其余路径按 Assets 根查找；路径必须通过 fs.ValidPath 校验。
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}

	name, ok := assetPath(r.URL.Path)
	if !ok {
		staticNotFound(w, r)
		return
	}
	if s.serveAsset(w, r, name) {
		return
	}
	// SPA 回退：/tasks/new、/settings 等前端路由没有扩展名。
	if path.Ext(name) == "" && s.serveAsset(w, r, "index.html") {
		return
	}
	staticNotFound(w, r)
}

// assetPath 把 URL 路径转换为 Assets 内的相对路径。
// 不以 / 开头的相对路径交由 fs.ValidPath 校验；包含 .. 或反斜杠的路径直接拒绝。
func assetPath(urlPath string) (string, bool) {
	if urlPath == "" || urlPath == "/" {
		return "index.html", true
	}
	name := strings.TrimPrefix(urlPath, "/")
	name = strings.TrimSuffix(name, "/")
	if name == "" {
		return "index.html", true
	}
	if strings.Contains(name, `\`) || !fs.ValidPath(name) {
		return "", false
	}
	return name, true
}

// serveAsset 尝试提供 name；成功返回 true，未找到或非法返回 false。
func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request, name string) bool {
	if !fs.ValidPath(name) {
		return false
	}
	info, err := fs.Stat(s.assets, name)
	if err != nil {
		return false
	}
	if info.IsDir() {
		name = path.Join(name, "index.html")
		info, err = fs.Stat(s.assets, name)
		if err != nil || info.IsDir() {
			return false
		}
	}

	data, err := fs.ReadFile(s.assets, name)
	if err != nil {
		return false
	}

	h := w.Header()
	h.Set("Content-Type", contentTypeFor(name))
	h.Set("Cache-Control", "no-cache")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return true
}

func contentTypeFor(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ct, ok := staticContentTypes[ext]; ok {
		return ct
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func staticNotFound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	http.Error(w, "not found", http.StatusNotFound)
}
