package logfile

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConsoleMirror(t *testing.T) {
	var console bytes.Buffer
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	logger, err := Open(Options{
		Dir:     t.TempDir(),
		Level:   "info",
		Now:     func() time.Time { return now },
		Console: &console,
	})
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	logger.Info("hello %s", "world")
	logger.Debug("hidden")
	if err := logger.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	got := console.String()
	if !strings.Contains(got, "[12:00:00] [INFO] hello world") {
		t.Fatalf("控制台缺少 INFO 日志: %q", got)
	}
	if strings.Contains(got, "hidden") {
		t.Fatalf("控制台不应输出低于阈值的日志: %q", got)
	}
	if strings.Contains(got, "关闭时间") {
		t.Fatalf("关闭尾部只写文件，不应写控制台: %q", got)
	}
}

func TestConsoleColor(t *testing.T) {
	var console bytes.Buffer
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	dir := t.TempDir()
	logger, err := Open(Options{
		Dir:          dir,
		Level:        "info",
		Now:          func() time.Time { return now },
		Console:      &console,
		ConsoleColor: true,
	})
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	logger.Info("info line")
	logger.Warn("warn line")
	logger.Error("error line")
	logger.Debug("hidden")
	if err := logger.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	got := console.String()
	cases := []struct {
		body   string
		prefix string
	}{
		{"[12:00:00] [INFO] info line", "\x1b[36m"},
		{"[12:00:00] [WARN] warn line", "\x1b[33m"},
		{"[12:00:00] [ERROR] error line", "\x1b[31m"},
	}
	for _, c := range cases {
		want := c.prefix + c.body + "\x1b[0m\n"
		if !strings.Contains(got, want) {
			t.Fatalf("控制台缺少着色行 %q，实际输出: %q", want, got)
		}
	}
	if strings.Contains(got, "hidden") {
		t.Fatalf("控制台不应输出低于阈值的日志: %q", got)
	}
	if strings.Contains(got, "\x1b[90m") {
		t.Fatalf("低于阈值的级别不应着色输出: %q", got)
	}
	if strings.Contains(got, "关闭时间") {
		t.Fatalf("关闭尾部只写文件，不应写控制台: %q", got)
	}

	data, err := os.ReadFile(findLogFile(t, dir))
	if err != nil {
		t.Fatalf("读取日志文件失败: %v", err)
	}
	fileText := string(data)
	if strings.Contains(fileText, "\x1b[") {
		t.Fatalf("日志文件不应包含 ANSI 转义: %q", fileText)
	}
	for _, c := range cases {
		if !strings.Contains(fileText, c.body+"\n") {
			t.Fatalf("日志文件缺少未着色行 %q，实际内容: %q", c.body, fileText)
		}
	}
}

// findLogFile 返回目录中唯一的 .log 文件，供测试校验文件日志正文。
func findLogFile(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取日志目录失败: %v", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".log") {
			return filepath.Join(dir, entry.Name())
		}
	}
	t.Fatalf("日志目录中没有 .log 文件: %s", dir)
	return ""
}
