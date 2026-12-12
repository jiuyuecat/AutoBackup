package full

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"autobackup/internal/logfile"
)

// TestRunSinglePassStatsMatchesEntries 防止统计与收集再次被拆成两遍遍历：
// 静态源下，日志里的统计文件数、collectEntries 的条目数、Run 的成功写入数
// 必须三者相等。固定时钟避免日志文件名/进度节流受影响。
func TestRunSinglePassStatsMatchesEntries(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	for i, name := range []string{"a.txt", "b.bin", "sub/c.txt", "sub/deep/d.bin"} {
		writeTestBytes(t, filepath.Join(src, filepath.FromSlash(name)), []byte(strings.Repeat("x", 100+i)))
	}

	fixed := testTime
	logsDir := filepath.Join(t.TempDir(), "logs")
	logger, err := logfile.Open(logfile.Options{Dir: logsDir, Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatalf("打开日志失败: %v", err)
	}
	engine := New(Options{Log: logger, Now: func() time.Time { return fixed }})

	result, err := engine.Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("关闭日志失败: %v", err)
	}

	// 解析日志中 [扫描] 完成的文件数。
	logFiles, err := os.ReadDir(logsDir)
	if err != nil || len(logFiles) != 1 {
		t.Fatalf("日志文件数不符: %v, %v", logFiles, err)
	}
	raw, err := os.ReadFile(filepath.Join(logsDir, logFiles[0].Name()))
	if err != nil {
		t.Fatalf("读取日志失败: %v", err)
	}
	const marker = "[扫描] 完成，共 "
	idx := strings.Index(string(raw), marker)
	if idx < 0 {
		t.Fatalf("日志缺少扫描完成行: %s", raw)
	}
	rest := string(raw)[idx+len(marker):]
	end := strings.Index(rest, " 个文件")
	if end < 0 {
		t.Fatalf("扫描完成行格式异常: %s", rest)
	}
	loggedN, err := strconv.Atoi(rest[:end])
	if err != nil {
		t.Fatalf("解析日志文件数失败 %q: %v", rest[:end], err)
	}

	// 静态源下 collectEntries 的条目数应与日志、结果一致。
	filters, err := compileFilters(nil)
	if err != nil {
		t.Fatalf("编译过滤器失败: %v", err)
	}
	entries, err := engine.collectEntries(context.Background(), src, 0, filters, &runState{engine: engine, warned: make(map[string]struct{})})
	if err != nil {
		t.Fatalf("收集条目失败: %v", err)
	}

	if loggedN != len(entries) || int(result.Files) != len(entries) {
		t.Fatalf("一次遍历一致性失败: 日志=%d, collectEntries=%d, result.Files=%d", loggedN, len(entries), result.Files)
	}
}
