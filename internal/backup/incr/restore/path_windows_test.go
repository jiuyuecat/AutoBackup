//go:build windows

package restore

import (
	"os"
	"path/filepath"
	"testing"
)

// TestNormalizeArchivePathsWindows 归档名中的反斜杠在 Windows 上按分隔符
// 规范化，穿越路径仍被拒绝。
func TestNormalizeArchivePathsWindows(t *testing.T) {
	cases := map[string]string{
		`a\b.txt`: "a/b.txt",
		`sub\a\b`: "sub/a/b",
	}
	for in, want := range cases {
		got, err := normalizeRelPath(in)
		if err != nil || got != want {
			t.Errorf("normalizeRelPath(%q) = %q, %v，期望 %q", in, got, err, want)
		}
		got, err = normalizeExportPath(in)
		if err != nil || got != want {
			t.Errorf("normalizeExportPath(%q) = %q, %v，期望 %q", in, got, err, want)
		}
	}

	for _, in := range []string{`..\evil.txt`, `a\..\b`, `\\server\share`, `C:\evil.txt`, "C:evil.txt"} {
		if _, err := normalizeRelPath(in); err == nil {
			t.Errorf("normalizeRelPath(%q) 期望拒绝穿越/UNC/盘符", in)
		}
		if _, err := normalizeExportPath(in); err == nil {
			t.Errorf("normalizeExportPath(%q) 期望拒绝穿越/UNC/盘符", in)
		}
	}
}

// TestSelectRestorePathsWindows 用户传入的范围也走同一套规范化：a\b 能
// 匹配版本里的 a/b。
func TestSelectRestorePathsWindows(t *testing.T) {
	all := restoreLookups("a/b.txt", "a/c.txt")
	selected, warnings := selectFileLookups(all, []string{`a\b.txt`})
	if len(selected) != 1 || selected[0].Path != "a/b.txt" || len(warnings) != 0 {
		t.Fatalf("选中 = %v，告警 = %v，期望只匹配 a/b.txt", restorePaths(selected), warnings)
	}

	selected, warnings = selectFileLookups(all, []string{`..\evil`})
	if len(selected) != 0 || len(warnings) != 1 {
		t.Fatalf("穿越范围应被忽略并告警，选中 = %v，告警 = %v", restorePaths(selected), warnings)
	}

	// 版本里存的是 a\b 形态时，用户传 a/b 也应匹配同一条目。
	all = restoreLookups(`a\b.txt`, "a/c.txt")
	selected, warnings = selectFileLookups(all, []string{"a/b.txt"})
	if len(selected) != 1 || selected[0].Path != `a\b.txt` || len(warnings) != 0 {
		t.Fatalf("选中 = %v，告警 = %v，期望匹配 a\\b.txt", restorePaths(selected), warnings)
	}
}

// TestRestoreBackslashAsSeparatorWindows Windows 恢复把清单中的 a\b 写成
// 目录 a 下的 b.txt。
func TestRestoreBackslashAsSeparatorWindows(t *testing.T) {
	f := restoreNewFixture(t)
	f.addFile(`a\b.txt`, []byte("backslash"))
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(t.Context(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if len(report.Errors) != 0 || report.Restored != 1 {
		t.Fatalf("恢复报告 = %+v，期望 1 个文件、无错误", report)
	}
	restoreCheckFile(t, f.restoreDir, "a/b.txt", []byte("backslash"))
	info, err := os.Stat(filepath.Join(f.restoreDir, "a"))
	if err != nil || !info.IsDir() {
		t.Fatalf("应创建目录 a，stat = %v", err)
	}
}
