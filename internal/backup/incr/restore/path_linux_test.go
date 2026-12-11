//go:build linux

package restore

import (
	"os"
	"path/filepath"
	"testing"
)

// TestNormalizeArchivePathsLinux Linux 上反斜杠是合法文件名字符，不做
// 分隔符转换；真正的穿越片段仍被拒绝。
func TestNormalizeArchivePathsLinux(t *testing.T) {
	cases := []string{`a\b.txt`, `sub\a\b`, `\\server\share`, "C:evil.txt", `C:\evil.txt`}
	for _, in := range cases {
		got, err := normalizeRelPath(in)
		if err != nil || got != in {
			t.Errorf("normalizeRelPath(%q) = %q, %v，期望原样", in, got, err)
		}
		got, err = normalizeExportPath(in)
		if err != nil || got != in {
			t.Errorf("normalizeExportPath(%q) = %q, %v，期望原样", in, got, err)
		}
	}

	for _, in := range []string{"../evil.txt", "a/../b", "/abs.txt", "a//b", "a\x00b"} {
		if _, err := normalizeRelPath(in); err == nil {
			t.Errorf("normalizeRelPath(%q) 期望拒绝", in)
		}
		if _, err := normalizeExportPath(in); err == nil {
			t.Errorf("normalizeExportPath(%q) 期望拒绝", in)
		}
	}
}

// TestSelectRestorePathsLinux 用户传入的 a\b 与版本里的 a\b 精确匹配。
func TestSelectRestorePathsLinux(t *testing.T) {
	all := restoreLookups(`a\b.txt`, "a/b.txt")
	selected, warnings := selectFileLookups(all, []string{`a\b.txt`})
	if len(selected) != 1 || selected[0].Path != `a\b.txt` || len(warnings) != 0 {
		t.Fatalf("选中 = %v，告警 = %v，期望只匹配 a\\b.txt", restorePaths(selected), warnings)
	}

	selected, warnings = selectFileLookups(all, []string{"../evil"})
	if len(selected) != 0 || len(warnings) != 1 {
		t.Fatalf("穿越范围应被忽略并告警，选中 = %v，告警 = %v", restorePaths(selected), warnings)
	}
}

// TestRestoreBackslashAsFilenameLinux Linux 恢复把 a\b 写成单个文件。
func TestRestoreBackslashAsFilenameLinux(t *testing.T) {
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
	restoreCheckFile(t, f.restoreDir, `a\b.txt`, []byte("backslash"))
	if _, err := os.Stat(filepath.Join(f.restoreDir, "a")); !os.IsNotExist(err) {
		t.Fatalf("Linux 不应创建目录 a，stat = %v", err)
	}
}
