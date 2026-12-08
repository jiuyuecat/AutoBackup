package web

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"autobackup/internal/fsutil"
)

const (
	// maxFSListEntries 限制单次浏览返回的目录数量，避免超大目录拖慢页面。
	maxFSListEntries = 1000
)

type fsEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
}

type fsListBody struct {
	OK      bool      `json:"ok"`
	Roots   []string  `json:"roots"`
	Path    string    `json:"path"`
	Parent  string    `json:"parent,omitempty"`
	Entries []fsEntry `json:"entries"`
}

// handleFSList 处理目录浏览。path 为空时返回文件系统根列表；非空时只列出
// 该目录下的子目录（不列文件、不跟随符号链接），用于前端目录选择器。
func (s *Server) handleFSList(w http.ResponseWriter, r *http.Request) {
	// 文档第 14.3 节写的是 POST /api/fs/list，前端使用 GET；两种都接受。
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		methodNotAllowed(w, r, "GET, HEAD, POST")
		return
	}

	roots, err := fsutil.ListRoots()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "枚举文件系统根目录失败")
		return
	}
	if roots == nil {
		roots = []string{}
	}

	rawPath := r.URL.Query().Get("path")
	if rawPath == "" {
		writeJSON(w, r, http.StatusOK, fsListBody{
			OK:      true,
			Roots:   roots,
			Path:    "",
			Entries: []fsEntry{},
		})
		return
	}

	if !filepath.IsAbs(rawPath) {
		writeError(w, r, http.StatusBadRequest, "路径必须是绝对路径")
		return
	}
	dir := filepath.Clean(rawPath)
	info, err := os.Stat(dir)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			writeError(w, r, http.StatusBadRequest, "目录不存在")
		case errors.Is(err, os.ErrPermission):
			writeError(w, r, http.StatusBadRequest, "没有权限访问该目录")
		default:
			writeError(w, r, http.StatusInternalServerError, "读取目录信息失败")
		}
		return
	}
	if !info.IsDir() {
		writeError(w, r, http.StatusBadRequest, "路径不是目录")
		return
	}

	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			writeError(w, r, http.StatusBadRequest, "没有权限读取该目录")
			return
		}
		writeError(w, r, http.StatusInternalServerError, "读取目录失败")
		return
	}

	entries := make([]fsEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		// DirEntry.IsDir 不跟随符号链接；指向目录的链接不会被列出。
		if !entry.IsDir() {
			continue
		}
		entries = append(entries, fsEntry{
			Name:  entry.Name(),
			Path:  filepath.Join(dir, entry.Name()),
			IsDir: true,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		left, right := strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name)
		if left == right {
			return entries[i].Name < entries[j].Name
		}
		return left < right
	})
	if len(entries) > maxFSListEntries {
		entries = entries[:maxFSListEntries]
	}

	parent := filepath.Dir(dir)
	if parent == dir {
		// 根目录没有上级；留空让前端禁用“上级目录”。
		parent = ""
	}

	writeJSON(w, r, http.StatusOK, fsListBody{
		OK:      true,
		Roots:   roots,
		Path:    dir,
		Parent:  parent,
		Entries: entries,
	})
}
