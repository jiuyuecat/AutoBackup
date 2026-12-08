package logfile

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// stepClock 按顺序返回注入的时间；耗尽后重复最后一个，供 Open/正文/Close 使用。
type stepClock struct {
	mu    sync.Mutex
	times []time.Time
	next  int
}

func (c *stepClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.next >= len(c.times) {
		return c.times[len(c.times)-1]
	}
	t := c.times[c.next]
	c.next++
	return t
}

type sinkEntry struct {
	timeStr string
	level   string
	msg     string
}

type recordingSink struct {
	mu      sync.Mutex
	entries []sinkEntry
}

func (s *recordingSink) AddLog(timeStr, level, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, sinkEntry{timeStr: timeStr, level: level, msg: msg})
}

func (s *recordingSink) snapshot() []sinkEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]sinkEntry, len(s.entries))
	copy(out, s.entries)
	return out
}

func mustOpen(t *testing.T, opts Options) *Logger {
	t.Helper()
	l, err := Open(opts)
	if err != nil {
		t.Fatalf("Open(%+v): %v", opts, err)
	}
	return l
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s: %v", path, err)
	}
	return string(data)
}

func TestFileName(t *testing.T) {
	cases := []struct {
		name string
		now  time.Time
		want string
	}{
		{"中午", time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local), "2026.12.8_1200.log"},
		{"凌晨补零", time.Date(2026, 12, 8, 3, 5, 0, 0, time.Local), "2026.12.8_0305.log"},
		{"零点", time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local), "2026.1.2_0000.log"},
		{"单月单日", time.Date(2026, 7, 4, 0, 44, 0, 0, time.Local), "2026.7.4_0044.log"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			now := tc.now
			l := mustOpen(t, Options{Dir: dir, Now: func() time.Time { return now }})
			if err := l.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, tc.want)); err != nil {
				names, _ := os.ReadDir(dir)
				var got []string
				for _, e := range names {
					got = append(got, e.Name())
				}
				t.Fatalf("期望文件 %s 存在，实际 %v（%v）", tc.want, got, err)
			}
		})
	}
}

func TestHeaderBodyTail(t *testing.T) {
	dir := t.TempDir()
	clock := &stepClock{times: []time.Time{
		time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local),   // 文件头/文件名
		time.Date(2026, 12, 8, 12, 0, 1, 0, time.Local),   // Debug
		time.Date(2026, 12, 8, 12, 0, 2, 0, time.Local),   // Error
		time.Date(2026, 12, 8, 12, 34, 56, 0, time.Local), // Close
	}}
	sink := &recordingSink{}
	l := mustOpen(t, Options{Dir: dir, Level: "debug", Now: clock.now, Sink: sink})
	l.Debug("value %d", 1)
	l.Error("boom")
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	want := strings.Join([]string{
		"# 启动时间 2026-12-08 12:00:00",
		"# 日志文件 2026.12.8_1200.log",
		"",
		"[12:00:01] [DEBUG] value 1",
		"[12:00:02] [ERROR] boom",
		"",
		"# 关闭时间 2026-12-08 12:34:56",
		"",
	}, "\n")
	got := readFile(t, filepath.Join(dir, "2026.12.8_1200.log"))
	if got != want {
		t.Fatalf("文件内容不符\n--- 期望 ---\n%s\n--- 实际 ---\n%s", want, got)
	}

	wantSink := []sinkEntry{
		{"12:00:01", "debug", "value 1"},
		{"12:00:02", "error", "boom"},
	}
	gotSink := sink.snapshot()
	if len(gotSink) != len(wantSink) {
		t.Fatalf("Sink 条数 = %d, 期望 %d: %+v", len(gotSink), len(wantSink), gotSink)
	}
	for i := range wantSink {
		if gotSink[i] != wantSink[i] {
			t.Errorf("Sink[%d] = %+v, 期望 %+v", i, gotSink[i], wantSink[i])
		}
	}
}

func TestLevelFilter(t *testing.T) {
	fixed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	cases := []struct {
		name    string
		level   string
		want    []string
		dropped []string
	}{
		{"空级别默认info", "", []string{"INFO", "WARN", "ERROR"}, []string{"TRACE", "DEBUG"}},
		{"trace全开", "trace", []string{"TRACE", "DEBUG", "INFO", "WARN", "ERROR"}, nil},
		{"warn只留警告以上", "warn", []string{"WARN", "ERROR"}, []string{"TRACE", "DEBUG", "INFO"}},
		{"error只留错误", "ERROR", []string{"ERROR"}, []string{"TRACE", "DEBUG", "INFO", "WARN"}},
		{"未知级别回退info", "verbose", []string{"INFO", "WARN", "ERROR"}, []string{"TRACE", "DEBUG"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sink := &recordingSink{}
			l := mustOpen(t, Options{
				Dir:   dir,
				Level: tc.level,
				Now:   func() time.Time { return fixed },
				Sink:  sink,
			})
			l.Trace("t")
			l.Debug("d")
			l.Info("i")
			l.Warn("w")
			l.Error("e")
			if err := l.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			content := readFile(t, filepath.Join(dir, "2026.12.8_1200.log"))
			for _, level := range tc.want {
				if !strings.Contains(content, "["+level+"]") {
					t.Errorf("缺少 %s 行:\n%s", level, content)
				}
			}
			for _, level := range tc.dropped {
				if strings.Contains(content, "["+level+"]") {
					t.Errorf("不应出现 %s 行:\n%s", level, content)
				}
			}
			if len(sink.snapshot()) != len(tc.want) {
				t.Errorf("Sink 条数 = %d, 期望 %d", len(sink.snapshot()), len(tc.want))
			}
			for _, e := range sink.snapshot() {
				if e.level != strings.ToLower(e.level) {
					t.Errorf("Sink 级别应为小写，实际 %q", e.level)
				}
			}
		})
	}
}

func TestSameMinuteConflictSuffix(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	now := func() time.Time { return fixed }

	first := mustOpen(t, Options{Dir: dir, Now: now})
	first.Info("first")
	if err := first.Close(); err != nil {
		t.Fatalf("Close first: %v", err)
	}
	firstContent := readFile(t, filepath.Join(dir, "2026.12.8_1200.log"))

	second := mustOpen(t, Options{Dir: dir, Now: now})
	if err := second.Close(); err != nil {
		t.Fatalf("Close second: %v", err)
	}
	third := mustOpen(t, Options{Dir: dir, Now: now})
	if err := third.Close(); err != nil {
		t.Fatalf("Close third: %v", err)
	}

	for _, name := range []string{"2026.12.8_1200_2.log", "2026.12.8_1200_3.log"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("期望文件 %s 存在: %v", name, err)
		}
	}
	if got := readFile(t, filepath.Join(dir, "2026.12.8_1200.log")); got != firstContent {
		t.Fatalf("原文件被覆盖\n期望:\n%s\n实际:\n%s", firstContent, got)
	}
	secondContent := readFile(t, filepath.Join(dir, "2026.12.8_1200_2.log"))
	if !strings.Contains(secondContent, "# 日志文件 2026.12.8_1200_2.log") {
		t.Errorf("_2 文件头未引用自身文件名:\n%s", secondContent)
	}
}

func TestCloseIdempotentAndWriteAfterClose(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	l := mustOpen(t, Options{Dir: dir, Now: func() time.Time { return fixed }})
	l.Info("before")
	if err := l.Close(); err != nil {
		t.Fatalf("第一次 Close: %v", err)
	}
	path := filepath.Join(dir, "2026.12.8_1200.log")
	afterFirst := readFile(t, path)

	if err := l.Close(); err != nil {
		t.Fatalf("第二次 Close 应返回 nil: %v", err)
	}
	if n := strings.Count(readFile(t, path), "# 关闭时间"); n != 1 {
		t.Fatalf("关闭时间出现 %d 次, 期望 1", n)
	}

	l.Info("after close")
	l.Error("after close")
	if got := readFile(t, path); got != afterFirst {
		t.Fatalf("Close 后写日志改变了文件:\n%s", got)
	}
}

func TestWithoutSink(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	l := mustOpen(t, Options{Dir: dir, Now: func() time.Time { return fixed }})
	l.Info("no sink")
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "2026.12.8_1200.log")), "[INFO] no sink") {
		t.Fatal("日志未写入文件")
	}
}

func TestConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	sink := &recordingSink{}
	l := mustOpen(t, Options{Dir: dir, Now: func() time.Time { return fixed }, Sink: sink})

	const goroutines = 8
	const perGoroutine = 50
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				l.Info("msg-%d-%d", g, i)
			}
		}(g)
	}
	wg.Wait()
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	content := readFile(t, filepath.Join(dir, "2026.12.8_1200.log"))
	lineRe := regexp.MustCompile(`^\[\d{2}:\d{2}:\d{2}\] \[INFO\] msg-\d+-\d+$`)
	var body []string
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "[") {
			body = append(body, line)
		}
	}
	want := goroutines * perGoroutine
	if len(body) != want {
		t.Fatalf("正文行数 = %d, 期望 %d", len(body), want)
	}
	seen := make(map[string]bool, want)
	for _, line := range body {
		if !lineRe.MatchString(line) {
			t.Fatalf("行被撕裂或格式错误: %q", line)
		}
		msg := line[strings.LastIndex(line, " ")+1:]
		if seen[msg] {
			t.Fatalf("重复行: %q", line)
		}
		seen[msg] = true
	}
	if len(sink.snapshot()) != want {
		t.Fatalf("Sink 条数 = %d, 期望 %d", len(sink.snapshot()), want)
	}
}

func TestOpenEmptyDir(t *testing.T) {
	if l, err := Open(Options{Dir: ""}); err == nil {
		_ = l.Close()
		t.Fatal("空日志目录应返回错误")
	}
}

func TestFormattedMessage(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	l := mustOpen(t, Options{Dir: dir, Now: func() time.Time { return fixed }})
	l.Info("%s done: %d%%", "backup", 100)
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	content := readFile(t, filepath.Join(dir, "2026.12.8_1200.log"))
	if !strings.Contains(content, "[INFO] backup done: 100%") {
		t.Errorf("格式化输出不符合预期:\n%s", content)
	}
}
