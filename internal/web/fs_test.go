package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func decodeFSList(t *testing.T, rec *httptest.ResponseRecorder) fsListBody {
	t.Helper()
	var body fsListBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析目录浏览响应失败: %v，响应 %s", err, rec.Body.String())
	}
	return body
}

func TestFSListRoots(t *testing.T) {
	srv := New(Options{})
	rec := doRequest(srv, http.MethodGet, "/api/fs/list")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	body := decodeFSList(t, rec)
	if !body.OK {
		t.Error("ok 应为 true")
	}
	if body.Path != "" {
		t.Errorf("path = %q，期望空", body.Path)
	}
	if len(body.Entries) != 0 {
		t.Errorf("根列表 entries = %+v，期望空", body.Entries)
	}
	if len(body.Roots) == 0 {
		t.Fatal("roots 不能为空")
	}
	switch runtime.GOOS {
	case "windows":
		for _, root := range body.Roots {
			if len(root) != 3 || root[1] != ':' || (root[2] != '\\' && root[2] != '/') {
				t.Errorf("Windows 根 %q 格式不是盘符", root)
			}
		}
	case "linux":
		if len(body.Roots) != 1 || body.Roots[0] != "/" {
			t.Errorf("Linux roots = %v，期望 [/]", body.Roots)
		}
	}
	// entries 必须是 [] 而不是 null，前端才能直接遍历。
	if !strings.Contains(rec.Body.String(), `"entries":[]`) {
		t.Errorf("空 entries 未序列化为 []: %s", rec.Body.String())
	}
}

func TestFSListSubdirectory(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"b-dir", "A-dir"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatalf("创建目录失败: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("创建文件失败: %v", err)
	}

	srv := New(Options{})
	rec := doRequest(srv, http.MethodGet, "/api/fs/list?path="+urlQueryEscape(root))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
	}
	body := decodeFSList(t, rec)
	if !body.OK {
		t.Error("ok 应为 true")
	}
	if body.Path != filepath.Clean(root) {
		t.Errorf("path = %q，期望 %q", body.Path, filepath.Clean(root))
	}
	wantParent := filepath.Dir(filepath.Clean(root))
	if wantParent != filepath.Clean(root) && body.Parent != wantParent {
		t.Errorf("parent = %q，期望 %q", body.Parent, wantParent)
	}
	if len(body.Entries) != 2 {
		t.Fatalf("entries = %+v，期望只有两个目录", body.Entries)
	}
	// 按名称不区分大小写排序：A-dir 在 b-dir 之前。
	if body.Entries[0].Name != "A-dir" || body.Entries[1].Name != "b-dir" {
		t.Errorf("排序结果 = %q, %q", body.Entries[0].Name, body.Entries[1].Name)
	}
	for _, entry := range body.Entries {
		if !entry.IsDir {
			t.Errorf("条目 %q 的 is_dir 应为 true", entry.Name)
		}
		if entry.Path != filepath.Join(body.Path, entry.Name) {
			t.Errorf("条目路径 = %q", entry.Path)
		}
	}
}

func TestFSListRejectsInvalidPaths(t *testing.T) {
	srv := New(Options{})
	root := t.TempDir()
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("创建文件失败: %v", err)
	}

	cases := []struct {
		name string
		path string
	}{
		{"relative", "relative/dir"},
		{"missing", filepath.Join(root, "missing")},
		{"file", file},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(srv, http.MethodGet, "/api/fs/list?path="+urlQueryEscape(tc.path))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400，响应 %s", rec.Code, rec.Body.String())
			}
			var body errorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("解析错误响应失败: %v", err)
			}
			if body.Error == "" {
				t.Error("error 不应为空")
			}
		})
	}
}

func TestFSListLimit(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < maxFSListEntries+5; i++ {
		name := fmt.Sprintf("dir-%04d", i)
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatalf("创建目录失败: %v", err)
		}
	}

	srv := New(Options{})
	rec := doRequest(srv, http.MethodGet, "/api/fs/list?path="+urlQueryEscape(root))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	body := decodeFSList(t, rec)
	if len(body.Entries) != maxFSListEntries {
		t.Errorf("entries 数量 = %d，期望 %d", len(body.Entries), maxFSListEntries)
	}
}

func TestFSListAcceptsPost(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "child"), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	srv := New(Options{})
	rec := doRequest(srv, http.MethodPost, "/api/fs/list?path="+urlQueryEscape(root))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST 状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	if len(decodeFSList(t, rec).Entries) != 1 {
		t.Error("POST 应返回目录列表")
	}
}

// urlQueryEscape 对路径做查询参数编码；QueryEscape 的空格 + 也能被服务端解析。
func urlQueryEscape(value string) string {
	return url.QueryEscape(value)
}
