package full

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"autobackup/internal/config"
)

// testTime 是文件名与日志测试使用的固定本地时间，避免依赖真实时钟。
var testTime = time.Date(2026, 12, 8, 3, 0, 0, 0, time.Local)

func newTestEngine() *Engine {
	return newTestEngineAt(testTime)
}

func newTestEngineAt(now time.Time) *Engine {
	return New(Options{Now: func() time.Time { return now }})
}

func testTask(source, target string) config.Task {
	return config.Task{
		ID:               "fulltest",
		Name:             "fulltest",
		Type:             config.TaskTypeFull,
		SourcePath:       source,
		TargetPath:       target,
		CompressionLevel: 6,
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	writeTestBytes(t, path, []byte(content))
}

func writeTestBytes(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建目录失败 %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写入测试文件失败 %s: %v", path, err)
	}
}

func setMtime(t *testing.T, path string, mod time.Time) {
	t.Helper()
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatalf("设置文件时间失败 %s: %v", path, err)
	}
}

// dosDate/dosTimeOfDay 按 zip 的 DOS 时间格式（本地时间字段、2 秒精度）编码，
// 用于断言 zip 条目时间没有被转成 UTC。
func dosDate(t time.Time) uint16 {
	return uint16((t.Year()-1980)<<9 | int(t.Month())<<5 | t.Day())
}

func dosTimeOfDay(t time.Time) uint16 {
	return uint16(t.Hour()<<11 | t.Minute()<<5 | t.Second()/2)
}

type zipEntry struct {
	data   []byte
	header *zip.FileHeader
}

// readZip 读取 zip 全部条目（含内容），键为条目名。
func readZip(t *testing.T, path string) map[string]zipEntry {
	t.Helper()
	reader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("打开 zip 失败 %s: %v", path, err)
	}
	defer reader.Close()

	entries := make(map[string]zipEntry, len(reader.File))
	for _, file := range reader.File {
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("打开 zip 条目失败 %s: %v", file.Name, err)
		}
		data, err := io.ReadAll(rc)
		closeErr := rc.Close()
		if err != nil {
			t.Fatalf("读取 zip 条目失败 %s: %v", file.Name, err)
		}
		if closeErr != nil {
			t.Fatalf("关闭 zip 条目失败 %s: %v", file.Name, closeErr)
		}
		header := file.FileHeader
		entries[file.Name] = zipEntry{data: data, header: &header}
	}
	return entries
}

func sortedNames(entries map[string]zipEntry) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func assertEntryNames(t *testing.T, entries map[string]zipEntry, want []string) {
	t.Helper()
	got := sortedNames(entries)
	wantCopy := append([]string(nil), want...)
	sort.Strings(wantCopy)
	if strings.Join(got, "\n") != strings.Join(wantCopy, "\n") {
		t.Fatalf("zip 条目不符\n实际: %v\n期望: %v", got, wantCopy)
	}
}

func hasWarning(warnings []string, substr string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, substr) {
			return true
		}
	}
	return false
}

// writePlaceholderZip 写一个仅用于保留策略测试的占位文件（不要求是有效 zip）。
func writePlaceholderZip(t *testing.T, path string, mod time.Time) {
	t.Helper()
	writeTestFile(t, path, "placeholder")
	setMtime(t, path, mod)
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录失败 %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}
