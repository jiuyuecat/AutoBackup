package logfile

import (
	"bytes"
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
