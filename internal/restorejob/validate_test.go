package restorejob

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// TestFullVersionNamesAreStrict 验证版本名严格匹配任务前缀+时间戳，不会把
// 前缀重叠的其他任务或无关 zip 当成当前任务版本。
func TestFullVersionNamesAreStrict(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		want bool
	}{
		{"a_20260101_010101.zip", true},
		{"a_20260101_010101_2.zip", true},
		{"a_b_20260101_010101.zip", false},
		{"a_notes.zip", false},
		{"a_20260101_0101.zip", false},
		{"a_20260101_010101_.zip", false},
		{"a_20260101_010101.zip.tmp", false},
	}
	for _, tc := range cases {
		if got := ValidFullVersionName(tc.name, "a"); got != tc.want {
			t.Errorf("ValidFullVersionName(%q, a) = %v, want %v", tc.name, got, tc.want)
		}
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte("x"), 0o644); err != nil {
			t.Fatalf("写入测试文件失败: %v", err)
		}
	}
	if !ValidFullVersionName("a_b_20260101_010101.zip", "a_b") {
		t.Error("任务 a_b 自己的版本应通过校验")
	}

	versions, err := ListFullVersions(dir, "a")
	if err != nil {
		t.Fatalf("ListFullVersions 失败: %v", err)
	}
	got := make([]string, 0, len(versions))
	for _, version := range versions {
		got = append(got, version.Name)
	}
	sort.Strings(got)
	want := []string{"a_20260101_010101.zip", "a_20260101_010101_2.zip"}
	if len(got) != len(want) {
		t.Fatalf("版本列表 = %v, 期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("版本列表 = %v, 期望 %v", got, want)
		}
	}
}
