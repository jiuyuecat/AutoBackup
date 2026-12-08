//go:build windows

package fsutil

import (
	"strings"
	"testing"
)

func TestIsValidNameWindows(t *testing.T) {
	valid := []string{
		"file.txt", "a b", "中文.txt", "CONSOLE", "auxiliary",
		"COM0", "COM10", "LPT0", "nul_file", "com1x",
	}
	for _, name := range valid {
		if err := IsValidName(name); err != nil {
			t.Errorf("IsValidName(%q) = %v, want nil", name, err)
		}
	}

	invalid := []string{
		"a<b", "a>b", "a:b", `a"b`, "a|b", "a?b", "a*b", `a\b`, "a/b",
		"a\x01b", "a\tb",
		"CON", "con", "Con.txt", "NUL.log", "PRN", "AUX.tar.gz",
		"COM1", "com9.txt", "LPT1", "lpt9.tar",
		"bad.", "bad ", "...", "CON .txt",
	}
	for _, name := range invalid {
		if err := IsValidName(name); err == nil {
			t.Errorf("IsValidName(%q) = nil, want error", name)
		}
	}

	if err := IsValidName("CON.txt"); err == nil || !strings.Contains(err.Error(), "保留设备名") {
		t.Errorf("保留名错误信息应说明原因, got %v", err)
	}
}

func TestLongPathWindows(t *testing.T) {
	// 恰好 240 字符：不加前缀。
	atThreshold := `C:\` + strings.Repeat("a", 237)
	if len(atThreshold) != 240 {
		t.Fatalf("测试路径长度 = %d, want 240", len(atThreshold))
	}
	if got := LongPath(atThreshold); got != atThreshold {
		t.Fatalf("240 字符路径不应加前缀: %q", got)
	}

	// 超过 240 字符：加 \\?\ 前缀。
	long := `C:\` + strings.Repeat("b", 238)
	want := `\\?\` + long
	if got := LongPath(long); got != want {
		t.Fatalf("LongPath = %q, want %q", got, want)
	}
	if got := LongPath(want); got != want {
		t.Fatalf("已是 \\\\?\\ 前缀时应幂等, got %q", got)
	}

	// 正斜杠统一转换。
	longSlash := `C:/` + strings.Repeat("c", 250)
	wantSlash := `\\?\C:\` + strings.Repeat("c", 250)
	if got := LongPath(longSlash); got != wantSlash {
		t.Fatalf("LongPath 斜杠转换 = %q, want %q", got, wantSlash)
	}

	// UNC 路径转换为 \\?\UNC\server\share。
	unc := `\\server\share\` + strings.Repeat("d", 250)
	wantUNC := `\\?\UNC\server\share\` + strings.Repeat("d", 250)
	if got := LongPath(unc); got != wantUNC {
		t.Fatalf("UNC LongPath = %q, want %q", got, wantUNC)
	}

	// 相对路径与设备路径原样返回。
	rel := strings.Repeat("e", 300)
	if got := LongPath(rel); got != rel {
		t.Fatalf("相对路径不应加前缀: %q", got)
	}
	device := `\\.\` + strings.Repeat("f", 250)
	if got := LongPath(device); got != device {
		t.Fatalf("设备路径不应加前缀: %q", got)
	}
}

func TestListRootsWindows(t *testing.T) {
	roots, err := ListRoots()
	if err != nil {
		t.Fatalf("ListRoots 失败: %v", err)
	}
	if len(roots) == 0 {
		t.Fatal("ListRoots 返回空列表")
	}
	for _, root := range roots {
		if len(root) != 3 || root[1] != ':' || root[2] != '\\' {
			t.Fatalf("盘符格式错误: %q", root)
		}
	}
}
