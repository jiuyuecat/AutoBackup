package restore

import (
	"runtime"
	"testing"

	"autobackup/internal/backup/incr/index"
)

// TestNormalizeRelPath 覆盖清单路径校验的合法与非法形态。
func TestNormalizeRelPath(t *testing.T) {
	valid := []string{
		"a",
		"a/b.txt",
		"sub/中文 文件.txt",
		"a.b/c-d_e/f",
	}
	invalid := []string{
		"",
		"/abs.txt",
		"../evil.txt",
		"a/../b",
		"a/./b",
		"a//b",
		"a/",
		"a\x00b",
	}
	if runtime.GOOS == "windows" {
		// Windows 把反斜杠当分隔符并拒绝盘符，见 path_windows_test.go。
		invalid = append(invalid, `C:\evil.txt`, "C:evil.txt", `\\server\share`,
			"CON", "con.txt", "a<b.txt", "a?b.txt", "trail.", "trail ")
	} else {
		// Linux 反斜杠和冒号都是合法文件名字符，见 path_linux_test.go。
		valid = append(valid, "CON", "a<b.txt", "trail.", "trail ",
			`a\b`, `\\server\share`, "C:evil.txt", `C:\evil.txt`)
	}

	for _, path := range valid {
		got, err := normalizeRelPath(path)
		if err != nil {
			t.Errorf("normalizeRelPath(%q) 返回错误: %v", path, err)
			continue
		}
		if got != path {
			t.Errorf("normalizeRelPath(%q) = %q", path, got)
		}
	}
	for _, path := range invalid {
		if _, err := normalizeRelPath(path); err == nil {
			t.Errorf("normalizeRelPath(%q) 期望错误，实际为 nil", path)
		}
	}
}

// TestParentRel 校验父目录计算。
func TestParentRel(t *testing.T) {
	cases := map[string]string{
		"a":         "",
		"a/b.txt":   "a",
		"a/b/c.txt": "a/b",
	}
	for rel, want := range cases {
		if got := parentRel(rel); got != want {
			t.Errorf("parentRel(%q) = %q，期望 %q", rel, got, want)
		}
	}
}

// TestSelectFileLookups 校验范围筛选：精确匹配、目录前缀与无效范围告警。
func TestSelectFileLookups(t *testing.T) {
	all := restoreLookups("a.txt", "sub/b.txt", "sub/c/d.txt", "z.txt")

	selected, warnings := selectFileLookups(all, nil)
	if len(selected) != len(all) || len(warnings) != 0 {
		t.Fatalf("空范围应返回全部条目，实际 %d 条，告警 %v", len(selected), warnings)
	}

	selected, _ = selectFileLookups(all, []string{"a.txt", "sub"})
	if len(selected) != 3 {
		t.Fatalf("精确+前缀匹配条目 = %d，期望 3", len(selected))
	}
	if selected[0].Path != "a.txt" || selected[1].Path != "sub/b.txt" || selected[2].Path != "sub/c/d.txt" {
		t.Errorf("匹配结果 = %v", restorePaths(selected))
	}

	selected, warnings = selectFileLookups(all, []string{"../bad", "missing"})
	if len(selected) != 0 {
		t.Errorf("无效范围不应匹配条目，实际 %v", restorePaths(selected))
	}
	if !restoreWarningContains(warnings, "../bad") || !restoreWarningContains(warnings, "missing") {
		t.Errorf("告警 = %v，期望包含无效范围与不存在范围", warnings)
	}
}

// restoreLookups 构造只用于选择逻辑的条目。
func restoreLookups(paths ...string) []index.FileLookup {
	lookups := make([]index.FileLookup, 0, len(paths))
	for _, path := range paths {
		lookups = append(lookups, index.FileLookup{Path: path})
	}
	return lookups
}

// restorePaths 提取条目路径，便于断言。
func restorePaths(lookups []index.FileLookup) []string {
	paths := make([]string, len(lookups))
	for i, lookup := range lookups {
		paths[i] = lookup.Path
	}
	return paths
}
