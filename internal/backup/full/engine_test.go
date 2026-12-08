package full

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
)

func TestRunBasicBackup(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()

	files := []struct {
		rel     string
		content string
		mod     time.Time
	}{
		{"root.txt", "root content", time.Date(2024, 1, 2, 3, 4, 5, 0, time.Local)},
		{"中文 文件.txt", "中文内容", time.Date(2024, 2, 3, 4, 5, 6, 0, time.Local)},
		{"sub/dir/data.bin", "binary\x00data", time.Date(2024, 3, 4, 5, 6, 7, 0, time.Local)},
		{"empty.txt", "", time.Date(2024, 4, 5, 6, 7, 8, 0, time.Local)},
	}
	var wantBytes int64
	for _, file := range files {
		path := filepath.Join(src, filepath.FromSlash(file.rel))
		writeTestFile(t, path, file.content)
		setMtime(t, path, file.mod)
		wantBytes += int64(len(file.content))
	}
	// 空目录不应产生 zip 目录条目。
	if err := os.MkdirAll(filepath.Join(src, "empty-dir"), 0o755); err != nil {
		t.Fatalf("创建空目录失败: %v", err)
	}

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}

	wantOutput := filepath.Join(tgt, "fulltest_20261208_030000.zip")
	if result.OutputPath != wantOutput {
		t.Fatalf("OutputPath = %q, want %q", result.OutputPath, wantOutput)
	}
	if result.Files != int64(len(files)) {
		t.Fatalf("Files = %d, want %d", result.Files, len(files))
	}
	if result.Bytes != wantBytes {
		t.Fatalf("Bytes = %d, want %d", result.Bytes, wantBytes)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("不应有 warning: %v", result.Warnings)
	}

	if names := dirNames(t, tgt); len(names) != 1 || names[0] != filepath.Base(wantOutput) {
		t.Fatalf("目标目录文件 = %v, want [%s]（不应残留 .tmp）", names, filepath.Base(wantOutput))
	}

	entries := readZip(t, result.OutputPath)
	assertEntryNames(t, entries, []string{"root.txt", "中文 文件.txt", "sub/dir/data.bin", "empty.txt"})
	for _, file := range files {
		entry, ok := entries[file.rel]
		if !ok {
			t.Fatalf("缺少条目 %q", file.rel)
		}
		if string(entry.data) != file.content {
			t.Fatalf("条目 %q 内容不一致: %q", file.rel, string(entry.data))
		}
		if entry.header.FileInfo().IsDir() || strings.HasSuffix(entry.header.Name, "/") {
			t.Fatalf("条目 %q 不应是目录条目", file.rel)
		}
		if entry.header.Method != zip.Deflate {
			t.Fatalf("条目 %q 压缩方法 = %d, want deflate(8)", file.rel, entry.header.Method)
		}

		diff := entry.header.Modified.Sub(file.mod)
		if diff < 0 {
			diff = -diff
		}
		// FAT 等文件系统只有 2 秒精度；zip 的 DOS 时间也是 2 秒精度。
		if diff > 2*time.Second {
			t.Fatalf("条目 %q mtime = %v, want %v（差 %v）", file.rel, entry.header.Modified, file.mod, diff)
		}
		// DOS 时间字段必须按本地时间写入；若被转成 UTC，解压后时区会偏移。
		if got, want := entry.header.ModifiedDate, dosDate(file.mod); got != want {
			t.Fatalf("条目 %q DOS 日期 = %#x, want %#x（本地时间 %v）", file.rel, got, want, file.mod)
		}
		if got, want := entry.header.ModifiedTime, dosTimeOfDay(file.mod); got != want {
			t.Fatalf("条目 %q DOS 时间 = %#x, want %#x（本地时间 %v）", file.rel, got, want, file.mod)
		}

		info, err := os.Stat(filepath.Join(src, filepath.FromSlash(file.rel)))
		if err != nil {
			t.Fatalf("读取源文件信息失败: %v", err)
		}
		if got, want := entry.header.Mode().Perm(), info.Mode().Perm(); got != want {
			t.Fatalf("条目 %q mode = %04o, want %04o", file.rel, got, want)
		}
	}
}

func TestRunInvalidCompressionLevel(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	writeTestFile(t, filepath.Join(src, "file.txt"), "data")

	for _, level := range []int{-1, 10} {
		task := testTask(src, tgt)
		task.CompressionLevel = level
		if _, err := newTestEngine().Run(context.Background(), task); err == nil || !strings.Contains(err.Error(), "压缩级别") {
			t.Fatalf("CompressionLevel=%d 错误 = %v, want 压缩级别错误", level, err)
		}
	}
	if names := dirNames(t, tgt); len(names) != 0 {
		t.Fatalf("压缩级别无效时不应产生文件: %v", names)
	}
}

func TestRunEmptySource(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if result.Files != 0 || result.Bytes != 0 {
		t.Fatalf("空目录结果 = %+v, want 0 files/0 bytes", result)
	}
	entries := readZip(t, result.OutputPath)
	if len(entries) != 0 {
		t.Fatalf("空目录 zip 条目 = %v, want 空", sortedNames(entries))
	}
}

func TestRunLargeFile(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()

	data := make([]byte, 5*1024*1024+123)
	for i := range data {
		data[i] = byte((i*31 + 7) % 251)
	}
	writeTestBytes(t, filepath.Join(src, "large.bin"), data)

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if result.Files != 1 || result.Bytes != int64(len(data)) {
		t.Fatalf("结果 = %+v, want 1 file / %d bytes", result, len(data))
	}
	entries := readZip(t, result.OutputPath)
	entry, ok := entries["large.bin"]
	if !ok {
		t.Fatal("缺少 large.bin 条目")
	}
	if !bytes.Equal(entry.data, data) {
		t.Fatalf("large.bin 内容不一致: got %d bytes, want %d bytes", len(entry.data), len(data))
	}
}

func TestRunOutputNameSameSecondCollision(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	writeTestFile(t, filepath.Join(src, "file.txt"), "data")

	base := filepath.Join(tgt, "fulltest_20261208_030000.zip")
	writeTestFile(t, base, "old backup")
	baseTmp := base + ".tmp"
	writeTestFile(t, baseTmp, "stale tmp")

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	want := filepath.Join(tgt, "fulltest_20261208_030000_2.zip")
	if result.OutputPath != want {
		t.Fatalf("OutputPath = %q, want %q", result.OutputPath, want)
	}
	if data, err := os.ReadFile(base); err != nil || string(data) != "old backup" {
		t.Fatalf("旧备份被修改: data=%q err=%v", data, err)
	}
	if data, err := os.ReadFile(baseTmp); err != nil || string(data) != "stale tmp" {
		t.Fatalf("已有 .tmp 被修改: data=%q err=%v", data, err)
	}
	if _, err := os.Stat(want + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("成功备份后 %s.tmp 不应存在: %v", want, err)
	}
	if entries := readZip(t, result.OutputPath); len(entries) != 1 {
		t.Fatalf("新 zip 条目数 = %d, want 1", len(entries))
	}
}

func TestRunCancelBeforeStart(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	writeTestFile(t, filepath.Join(src, "file.txt"), "data")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := newTestEngine().Run(ctx, testTask(src, tgt)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run 错误 = %v, want context.Canceled", err)
	}
	if names := dirNames(t, tgt); len(names) != 0 {
		t.Fatalf("取消后目标目录 = %v, want 空", names)
	}
}

func TestRunCancelMidway(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	const fileCount = 12
	const fileSize = 2 << 20
	buf := make([]byte, fileSize)
	for i := 0; i < fileCount; i++ {
		if _, err := io.ReadFull(rand.Reader, buf); err != nil {
			t.Fatalf("生成随机数据失败: %v", err)
		}
		writeTestBytes(t, filepath.Join(src, fmt.Sprintf("f%02d.bin", i)), buf)
	}

	bus := state.New(50)
	task := testTask(src, tgt)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := New(Options{Bus: bus, Now: func() time.Time { return testTime }})

	type outcome struct {
		result Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := engine.Run(ctx, task)
		done <- outcome{result: result, err: err}
	}()

	deadline := time.Now().Add(20 * time.Second)
	cancelled := false
	for time.Now().Before(deadline) {
		for _, active := range bus.Snapshot().Active {
			if active.TaskID == task.ID && active.FilesDone >= 1 {
				cancel()
				cancelled = true
				break
			}
		}
		if cancelled {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !cancelled {
		t.Fatal("未观察到压缩进度，无法验证中途取消")
	}

	select {
	case out := <-done:
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("Run 错误 = %v, want context.Canceled", out.err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("取消后 Run 未在 20s 内返回")
	}

	for _, name := range dirNames(t, tgt) {
		if strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".tmp") {
			t.Fatalf("取消后残留半成品: %s", name)
		}
	}
	for _, active := range bus.Snapshot().Active {
		if active.TaskID == task.ID {
			t.Fatalf("取消后 active 未清空: %+v", active)
		}
	}
}

func TestRunPrecheckErrors(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	tgt := filepath.Join(base, "tgt")
	if err := os.MkdirAll(tgt, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	insideTarget := filepath.Join(src, "inner-target")
	if err := os.MkdirAll(insideTarget, 0o755); err != nil {
		t.Fatalf("创建嵌套目标失败: %v", err)
	}
	outer := filepath.Join(base, "outer")
	outerSrc := filepath.Join(outer, "source")
	if err := os.MkdirAll(outerSrc, 0o755); err != nil {
		t.Fatalf("创建外层目录失败: %v", err)
	}
	sourceFile := filepath.Join(base, "source-file")
	writeTestFile(t, sourceFile, "x")
	targetFile := filepath.Join(base, "target-file")
	writeTestFile(t, targetFile, "x")

	tests := []struct {
		name   string
		mutate func(*config.Task)
		want   string
	}{
		{"类型不是 full", func(task *config.Task) { task.Type = config.TaskTypeIncremental }, "只支持 full"},
		{"源路径为相对路径", func(task *config.Task) { task.SourcePath = filepath.Join("relative", "src") }, "绝对路径"},
		{"目标路径为相对路径", func(task *config.Task) { task.TargetPath = filepath.Join("relative", "tgt") }, "绝对路径"},
		{"源目录不存在", func(task *config.Task) { task.SourcePath = filepath.Join(base, "missing-src") }, "源目录不存在"},
		{"源不是目录", func(task *config.Task) { task.SourcePath = sourceFile }, "源路径不是目录"},
		{"目标不是目录", func(task *config.Task) { task.TargetPath = targetFile }, "目标路径不是目录"},
		{"源目标相同", func(task *config.Task) { task.TargetPath = src }, "不能相同"},
		{"目标位于源内部", func(task *config.Task) { task.TargetPath = insideTarget }, "目标目录不能位于源目录内部"},
		{"源位于目标内部", func(task *config.Task) {
			task.SourcePath = outerSrc
			task.TargetPath = outer
		}, "源目录不能位于目标目录内部"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			task := testTask(src, tgt)
			test.mutate(&task)
			before := dirNames(t, tgt)
			if _, err := newTestEngine().Run(context.Background(), task); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Run 错误 = %v, want 包含 %q", err, test.want)
			}
			after := dirNames(t, tgt)
			if strings.Join(before, "|") != strings.Join(after, "|") {
				t.Fatalf("预检失败后目标目录发生变化: before=%v after=%v", before, after)
			}
		})
	}
}

func TestRunCreatesMissingTarget(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}
	writeTestFile(t, filepath.Join(src, "a.txt"), "hello")

	target := filepath.Join(base, "missing", "nested-target")
	res, err := newTestEngine().Run(context.Background(), testTask(src, target))
	if err != nil {
		t.Fatalf("目标目录不存在时应自动创建并完成备份: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		t.Fatalf("目标目录未创建: info=%v err=%v", info, err)
	}
	if _, err := os.Stat(res.OutputPath); err != nil {
		t.Fatalf("备份产物不存在: %v", err)
	}
	if res.Files != 1 {
		t.Fatalf("备份文件数 = %d, 期望 1", res.Files)
	}
}

func TestRunInvalidFilterRegex(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	writeTestFile(t, filepath.Join(src, "file.txt"), "data")

	task := testTask(src, tgt)
	task.Filters = []config.Filter{{Kind: config.FilterKindInclude, Pattern: "["}}

	if _, err := newTestEngine().Run(context.Background(), task); err == nil || !strings.Contains(err.Error(), "正则") {
		t.Fatalf("Run 错误 = %v, want 正则错误", err)
	}
	if names := dirNames(t, tgt); len(names) != 0 {
		t.Fatalf("过滤正则无效时不应产生文件: %v", names)
	}
}

func TestRunReadOnlyFileIncluded(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	path := filepath.Join(src, "readonly.txt")
	writeTestFile(t, path, "read only content")
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatalf("设置只读失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if result.Files != 1 {
		t.Fatalf("Files = %d, want 1（只读文件应可备份）", result.Files)
	}
	entries := readZip(t, result.OutputPath)
	if string(entries["readonly.txt"].data) != "read only content" {
		t.Fatalf("只读文件内容不一致: %q", string(entries["readonly.txt"].data))
	}
}

func TestRunLogMessages(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	content := strings.Repeat("a", 1024*1024)
	writeTestFile(t, filepath.Join(src, "a.bin"), content)
	writeTestFile(t, filepath.Join(src, "b.bin"), content)

	logsDir := filepath.Join(t.TempDir(), "logs")
	fixed := testTime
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

	logFiles, err := os.ReadDir(logsDir)
	if err != nil {
		t.Fatalf("读取日志目录失败: %v", err)
	}
	if len(logFiles) != 1 {
		t.Fatalf("日志文件数 = %d, want 1", len(logFiles))
	}
	raw, err := os.ReadFile(filepath.Join(logsDir, logFiles[0].Name()))
	if err != nil {
		t.Fatalf("读取日志失败: %v", err)
	}
	text := string(raw)

	checks := []string{
		"[INFO] [扫描] 正在统计文件: " + src,
		"[INFO] [扫描] 完成，共 2 个文件，总大小 2.0MB",
		"[INFO] [压缩] 准备中...",
		"[INFO] [压缩] 完成，文件数: 2",
		fmt.Sprintf("[INFO] [fulltest] 完成 — 2 files, 用时 0.00s, %s", result.OutputPath),
	}
	for _, check := range checks {
		if !strings.Contains(text, check) {
			t.Fatalf("日志缺少 %q\n完整日志:\n%s", check, text)
		}
	}
}
