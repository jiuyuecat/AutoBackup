package full

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/state"
)

// orderedZipEntry 保留 zip 条目的写入顺序（readZip 返回 map 会丢失顺序）。
type orderedZipEntry struct {
	name   string
	data   []byte
	header zip.FileHeader
}

func readZipOrdered(t *testing.T, path string) []orderedZipEntry {
	t.Helper()
	reader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("打开 zip 失败 %s: %v", path, err)
	}
	defer reader.Close()
	return zipFilesOrdered(t, reader.File)
}

func readZipBytesOrdered(t *testing.T, data []byte) []orderedZipEntry {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("读取内存 zip 失败: %v", err)
	}
	return zipFilesOrdered(t, reader.File)
}

func zipFilesOrdered(t *testing.T, files []*zip.File) []orderedZipEntry {
	t.Helper()
	entries := make([]orderedZipEntry, 0, len(files))
	for _, file := range files {
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("打开 zip 条目失败 %s: %v", file.Name, err)
		}
		data, readErr := io.ReadAll(rc)
		closeErr := rc.Close()
		if readErr != nil {
			t.Fatalf("读取 zip 条目失败 %s: %v", file.Name, readErr)
		}
		if closeErr != nil {
			t.Fatalf("关闭 zip 条目失败 %s: %v", file.Name, closeErr)
		}
		entries = append(entries, orderedZipEntry{name: file.Name, data: data, header: file.FileHeader})
	}
	return entries
}

// patternBytes 生成确定但基本不可压缩的内容，避免测试数据过于容易压缩。
func patternBytes(seed, size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte((i*31 + seed*97) % 251)
	}
	return data
}

// withCompressionWorkers 在测试期间替换 CPU 数与默认 worker 数，结束时恢复。
func withCompressionWorkers(t *testing.T, cpuValue, defaultWorkers int) {
	t.Helper()
	oldCPU, oldDefault := compressWorkerCPU, compressDefaultWorkers
	compressWorkerCPU = func() int { return cpuValue }
	compressDefaultWorkers = defaultWorkers
	t.Cleanup(func() {
		compressWorkerCPU = oldCPU
		compressDefaultWorkers = oldDefault
	})
}

// TestCompressionWorkerCount 验证 worker 数按 CPU 核数开启、CPU 读不到时取
// 默认值 4，且多核机器不被固定上限截断。
func TestCompressionWorkerCount(t *testing.T) {
	withCompressionWorkers(t, 8, 4)
	if got := compressionWorkerCount(); got != 8 {
		t.Fatalf("CPU=8 时 worker 数 = %d, want 8", got)
	}
	// 64 核机器按 64 开启，不再被 16 截断。
	withCompressionWorkers(t, 64, 4)
	if got := compressionWorkerCount(); got != 64 {
		t.Fatalf("CPU=64 时 worker 数 = %d, want 64", got)
	}
	// CPU 读不到（0 或负数）时取默认值 4。
	withCompressionWorkers(t, 0, 4)
	if got := compressionWorkerCount(); got != 4 {
		t.Fatalf("CPU=0 时 worker 数 = %d, want 默认 4", got)
	}
	withCompressionWorkers(t, -1, 4)
	if got := compressionWorkerCount(); got != 4 {
		t.Fatalf("CPU=-1 时 worker 数 = %d, want 默认 4", got)
	}
}

// TestParallelZipMatchesSequential 覆盖 25 个大小不一的文件（含中文名、空格名、
// 空文件、只读文件、嵌套目录），断言并行产物的条目数量、顺序、名称、内容、
// CRC、mtime、权限位与旧顺序实现一致。
func TestParallelZipMatchesSequential(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()

	specs := []struct {
		rel  string
		size int
	}{
		{"empty.txt", 0},
		{"a.txt", 1},
		{"UPPER.TXT", 7},
		{"space name.txt", 4096},
		{"中文 文件.txt", 65535},
		{"中文目录/数据 一.bin", 65536},
		{"中文目录/深层/数据 二.bin", 100000},
		{"dir one/file 1.bin", 1 << 20},
		{"dir one/file 2.bin", 2 << 20},
		{"dir one/sub3/leaf.bin", 3 << 20},
		{"dir two/x.bin", 12345},
		{"dir two/y.bin", 999999},
		{"dir two/z.bin", 512},
		{"root2.txt", 255},
		{"root3.txt", 1 << 20},
		{"root4.txt", 70000},
		{"多语言/日本語.txt", 321},
		{"多语言/한국어.txt", 654},
		{"符号 #%&.txt", 77},
		{"dash-under_score.txt", 8},
		{"trailing space .txt", 9},
		{"empty-dir/file.txt", 11},
		{"nested/a/b/c/d/e.txt", 13},
		{"z-last.bin", 4 << 20},
	}

	var wantBytes int64
	for i, spec := range specs {
		path := filepath.Join(src, filepath.FromSlash(spec.rel))
		writeTestBytes(t, path, patternBytes(i, spec.size))
		setMtime(t, path, time.Date(2024, time.Month(1+i%12), 1+i%27, i%24, i%60, (i*2)%60, 0, time.Local))
		wantBytes += int64(spec.size)
	}

	readonlyPath := filepath.Join(src, "readonly.txt")
	writeTestFile(t, readonlyPath, "read only content")
	setMtime(t, readonlyPath, time.Date(2024, 6, 1, 12, 30, 40, 0, time.Local))
	if err := os.Chmod(readonlyPath, 0o444); err != nil {
		t.Fatalf("设置只读失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(readonlyPath, 0o644) })
	wantBytes += int64(len("read only content"))

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	wantFiles := int64(len(specs) + 1)
	if result.Files != wantFiles || result.Bytes != wantBytes {
		t.Fatalf("结果 = %d files/%d bytes, want %d/%d", result.Files, result.Bytes, wantFiles, wantBytes)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("不应有 warning: %v", result.Warnings)
	}

	// 用仍然保留的旧顺序实现（walk + addFileToZip）生成参考 zip。
	engine := newTestEngine()
	filters, err := compileFilters(nil)
	if err != nil {
		t.Fatalf("编译过滤器失败: %v", err)
	}
	orderRS := &runState{engine: engine, warned: make(map[string]struct{})}
	order, err := engine.collectEntries(context.Background(), src, 0, filters, orderRS)
	if err != nil {
		t.Fatalf("收集条目失败: %v", err)
	}
	if len(order) != int(wantFiles) {
		t.Fatalf("收集条目数 = %d, want %d", len(order), wantFiles)
	}

	refPath := filepath.Join(t.TempDir(), "sequential.zip")
	refFile, err := os.Create(refPath)
	if err != nil {
		t.Fatalf("创建参考 zip 失败: %v", err)
	}
	refZip := zip.NewWriter(refFile)
	refZip.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, 6)
	})
	buf := make([]byte, copyBufferSize)
	for _, entry := range order {
		if _, err := addFileToZip(refZip, entry.absPath, entry.relPath, entry.info, buf, context.Background()); err != nil {
			t.Fatalf("顺序写入参考条目失败 %s: %v", entry.relPath, err)
		}
	}
	if err := refZip.Close(); err != nil {
		t.Fatalf("关闭参考 zip 失败: %v", err)
	}
	if err := refFile.Close(); err != nil {
		t.Fatalf("关闭参考文件失败: %v", err)
	}

	got := readZipOrdered(t, result.OutputPath)
	want := readZipOrdered(t, refPath)
	if len(got) != len(want) || len(got) != len(order) {
		t.Fatalf("条目数 got=%d want=%d order=%d", len(got), len(want), len(order))
	}

	for i := range got {
		g, w := got[i], want[i]
		if g.name != order[i].relPath {
			t.Fatalf("第 %d 个条目顺序错误: got %q, want %q", i, g.name, order[i].relPath)
		}
		if g.name != w.name {
			t.Fatalf("第 %d 个条目名不一致: got %q, want %q", i, g.name, w.name)
		}
		if strings.HasSuffix(g.name, "/") || g.header.FileInfo().IsDir() {
			t.Fatalf("不应写入目录条目: %q", g.name)
		}
		if !bytes.Equal(g.data, w.data) {
			t.Fatalf("条目 %q 内容与顺序实现不一致", g.name)
		}
		if g.header.Method != zip.Deflate {
			t.Fatalf("条目 %q 压缩方法 = %d, want deflate", g.name, g.header.Method)
		}
		if g.header.CRC32 != crc32.ChecksumIEEE(g.data) {
			t.Fatalf("条目 %q CRC = %#x, want %#x", g.name, g.header.CRC32, crc32.ChecksumIEEE(g.data))
		}
		if g.header.CRC32 != w.header.CRC32 {
			t.Fatalf("条目 %q CRC 与顺序实现不一致: got %#x, want %#x", g.name, g.header.CRC32, w.header.CRC32)
		}
		if g.header.UncompressedSize64 != uint64(len(g.data)) {
			t.Fatalf("条目 %q 原始大小 = %d, want %d", g.name, g.header.UncompressedSize64, len(g.data))
		}

		srcTime := order[i].info.ModTime()
		if g.header.Modified.Unix() != srcTime.Unix() {
			t.Fatalf("条目 %q mtime = %v, want %v", g.name, g.header.Modified, srcTime)
		}
		if !g.header.Modified.Equal(w.header.Modified) {
			t.Fatalf("条目 %q mtime 与顺序实现不一致: got %v, want %v", g.name, g.header.Modified, w.header.Modified)
		}
		if g.header.ModifiedDate != dosDate(srcTime) || g.header.ModifiedTime != dosTimeOfDay(srcTime) {
			t.Fatalf("条目 %q DOS 时间 = %#x/%#x, want %#x/%#x",
				g.name, g.header.ModifiedDate, g.header.ModifiedTime, dosDate(srcTime), dosTimeOfDay(srcTime))
		}
		if g.header.ModifiedDate != w.header.ModifiedDate || g.header.ModifiedTime != w.header.ModifiedTime {
			t.Fatalf("条目 %q DOS 时间与顺序实现不一致", g.name)
		}

		if g.header.Mode().Perm() != order[i].info.Mode().Perm() {
			t.Fatalf("条目 %q mode = %04o, want %04o", g.name, g.header.Mode().Perm(), order[i].info.Mode().Perm())
		}
		if g.header.Mode().Perm() != w.header.Mode().Perm() {
			t.Fatalf("条目 %q mode 与顺序实现不一致: got %04o, want %04o", g.name, g.header.Mode().Perm(), w.header.Mode().Perm())
		}
		if g.header.CreatorVersion != w.header.CreatorVersion || g.header.ReaderVersion != w.header.ReaderVersion {
			t.Fatalf("条目 %q version 不一致: got creator=%#x reader=%#x, want creator=%#x reader=%#x",
				g.name, g.header.CreatorVersion, g.header.ReaderVersion, w.header.CreatorVersion, w.header.ReaderVersion)
		}

		// 并行条目走 CreateRaw，不应带 data descriptor；UTF-8 标志必须与顺序实现一致。
		if g.header.Flags&0x8 != 0 {
			t.Fatalf("并行条目 %q 不应设置 data descriptor 标志", g.name)
		}
		if g.header.Flags&0x800 != w.header.Flags&0x800 {
			t.Fatalf("条目 %q UTF-8 标志 = %#x, want %#x", g.name, g.header.Flags&0x800, w.header.Flags&0x800)
		}
		// UT 扩展时间戳决定解压后的精确 mtime，必须与顺序实现一致。
		if !bytes.Equal(g.header.Extra, w.header.Extra) {
			t.Fatalf("条目 %q extra = %x, want %x", g.name, g.header.Extra, w.header.Extra)
		}
	}

	// 明确的编码断言：中文名需要 UTF-8 标志，纯 ASCII 名不需要。
	entryByName := make(map[string]orderedZipEntry, len(got))
	for _, entry := range got {
		entryByName[entry.name] = entry
	}
	if entryByName["中文 文件.txt"].header.Flags&0x800 == 0 {
		t.Fatal("中文条目名应设置 UTF-8 标志")
	}
	if entryByName["a.txt"].header.Flags&0x800 != 0 {
		t.Fatal("ASCII 条目名不应设置 UTF-8 标志")
	}
	if len(entryByName["empty.txt"].data) != 0 || entryByName["empty.txt"].header.UncompressedSize64 != 0 {
		t.Fatal("空文件应生成大小为 0 的有效条目")
	}
}

// TestParallelLargeFileUsesSerialPath 把阈值调小，覆盖“大文件由 assembler
// 顺序流式压缩”的路径；串行条目带 data descriptor，并行条目不带，可据此确认
// 两条路径都被执行。
func TestParallelLargeFileUsesSerialPath(t *testing.T) {
	prevLimit := compressFileLimit
	compressFileLimit = 1 << 20
	t.Cleanup(func() { compressFileLimit = prevLimit })

	src := t.TempDir()
	tgt := t.TempDir()

	files := []struct {
		rel  string
		size int
	}{
		{"big1.bin", 2<<20 + 123},
		{"big2.bin", 1<<20 + 1},
		{"empty.txt", 0},
		{"small.bin", 512 << 10},
	}
	for i, file := range files {
		path := filepath.Join(src, file.rel)
		writeTestBytes(t, path, patternBytes(i+7, file.size))
		setMtime(t, path, time.Date(2024, 3, 1+i, 8, 9, 10, 0, time.Local))
	}

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}

	got := readZipOrdered(t, result.OutputPath)
	wantOrder := []string{"big1.bin", "big2.bin", "empty.txt", "small.bin"}
	if len(got) != len(wantOrder) {
		t.Fatalf("条目数 = %d, want %d", len(got), len(wantOrder))
	}
	for i, name := range wantOrder {
		if got[i].name != name {
			t.Fatalf("第 %d 个条目 = %q, want %q", i, got[i].name, name)
		}
	}

	for i, file := range files {
		entry := got[i]
		source := filepath.Join(src, file.rel)
		want, err := os.ReadFile(source)
		if err != nil {
			t.Fatalf("读取源文件失败: %v", err)
		}
		if !bytes.Equal(entry.data, want) {
			t.Fatalf("条目 %q 内容不一致", file.rel)
		}
		if entry.header.CRC32 != crc32.ChecksumIEEE(want) {
			t.Fatalf("条目 %q CRC 不一致", file.rel)
		}
		serial := file.size > int(compressFileLimit)
		hasDescriptor := entry.header.Flags&0x8 != 0
		if serial != hasDescriptor {
			t.Fatalf("条目 %q serial=%v, data descriptor=%v（阈值 %d, 大小 %d）",
				file.rel, serial, hasDescriptor, compressFileLimit, file.size)
		}
	}
}

// TestParallelBudgetSmallStillCompletes 用远小于总数据量的预算验证预算等待与
// 释放不会死锁，且条目内容仍然完整。
func TestParallelBudgetSmallStillCompletes(t *testing.T) {
	prevBudget := compressBudget
	compressBudget = 1 << 20
	t.Cleanup(func() { compressBudget = prevBudget })

	src := t.TempDir()
	tgt := t.TempDir()

	const count = 12
	const size = 900 << 10
	var wantBytes int64
	for i := 0; i < count; i++ {
		data := patternBytes(i, size)
		writeTestBytes(t, filepath.Join(src, fmt.Sprintf("f%02d.bin", i)), data)
		wantBytes += int64(len(data))
	}

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if result.Files != count || result.Bytes != wantBytes {
		t.Fatalf("结果 = %d files/%d bytes, want %d/%d", result.Files, result.Bytes, count, wantBytes)
	}

	got := readZipOrdered(t, result.OutputPath)
	if len(got) != count {
		t.Fatalf("条目数 = %d, want %d", len(got), count)
	}
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("f%02d.bin", i)
		if got[i].name != name {
			t.Fatalf("第 %d 个条目 = %q, want %q", i, got[i].name, name)
		}
		want := patternBytes(i, size)
		if !bytes.Equal(got[i].data, want) {
			t.Fatalf("条目 %q 内容不一致", name)
		}
	}
}

// TestParallelOpenFailureWarnsAndContinues 直接调用 writeEntries，验证读取前
// 打开失败只记录 warning 并跳过，不产生 zip 条目也不影响后续文件。
func TestParallelOpenFailureWarnsAndContinues(t *testing.T) {
	dir := t.TempDir()

	validPath := filepath.Join(dir, "ok.txt")
	writeTestFile(t, validPath, "ok content")
	validInfo, err := os.Stat(validPath)
	if err != nil {
		t.Fatalf("读取有效文件信息失败: %v", err)
	}

	gonePath := filepath.Join(dir, "gone.txt")
	writeTestFile(t, gonePath, "gone")
	goneInfo, err := os.Stat(gonePath)
	if err != nil {
		t.Fatalf("读取待删除文件信息失败: %v", err)
	}
	if err := os.Remove(gonePath); err != nil {
		t.Fatalf("删除文件失败: %v", err)
	}

	engine := newTestEngine()
	rs := &runState{
		engine:     engine,
		taskID:     "skipped",
		outputPath: "out.zip",
		filesTotal: 2,
		bytesTotal: validInfo.Size(),
		warned:     make(map[string]struct{}),
	}
	entries := []fileEntry{
		{absPath: gonePath, relPath: "gone.txt", info: goneInfo},
		{absPath: validPath, relPath: "ok.txt", info: validInfo},
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	filesDone, bytesDone, err := engine.writeEntries(context.Background(), zw, entries, 6, rs)
	if err != nil {
		t.Fatalf("writeEntries 失败: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 zip 失败: %v", err)
	}
	if filesDone != 1 || bytesDone != validInfo.Size() {
		t.Fatalf("统计 = %d files/%d bytes, want 1/%d", filesDone, bytesDone, validInfo.Size())
	}
	if !hasWarning(rs.warnings, "跳过文件 gone.txt") {
		t.Fatalf("缺少打开失败 warning: %v", rs.warnings)
	}
	if len(rs.warnings) != 1 {
		t.Fatalf("warning 数 = %d, want 1: %v", len(rs.warnings), rs.warnings)
	}

	got := readZipBytesOrdered(t, buf.Bytes())
	if len(got) != 1 || got[0].name != "ok.txt" || string(got[0].data) != "ok content" {
		t.Fatalf("zip 条目不符合预期: %+v", got)
	}
}

// TestRunStateUpdateReportsStartedAt 验证进度上报把本次运行开始时刻写入
// Active.StartedAt（UTC RFC3339），供前端计算累积平均 ETA。
func TestRunStateUpdateReportsStartedAt(t *testing.T) {
	bus := state.New(10)
	started := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	engine := New(Options{Bus: bus, Now: func() time.Time { return started }})
	rs := &runState{
		engine:     engine,
		taskID:     "eta",
		outputPath: "out.zip",
		startedAt:  started,
		warned:     make(map[string]struct{}),
	}
	rs.update("scanning", 0, 0, "")
	var active state.Active
	for _, a := range bus.Snapshot().Active {
		if a.TaskID == "eta" {
			active = a
		}
	}
	if active.StartedAt != started.Format(time.RFC3339) {
		t.Fatalf("started_at = %q，期望 %q", active.StartedAt, started.Format(time.RFC3339))
	}
}

// TestParallelProgressStats 验证 assembler 写条目时更新 filesDone/bytesDone，
// 最终进度与成功写入的条目完全一致。
func TestParallelProgressStats(t *testing.T) {
	src := t.TempDir()
	const count = 20
	var total int64
	for i := 0; i < count; i++ {
		data := patternBytes(i, 1000+i*37)
		writeTestBytes(t, filepath.Join(src, fmt.Sprintf("f%02d.bin", i)), data)
		total += int64(len(data))
	}

	bus := state.New(50)
	engine := New(Options{Bus: bus, Now: func() time.Time { return testTime }})
	filters, err := compileFilters(nil)
	if err != nil {
		t.Fatalf("编译过滤器失败: %v", err)
	}
	rs := &runState{
		engine:     engine,
		taskID:     "progresstask",
		outputPath: "out.zip",
		warned:     make(map[string]struct{}),
	}
	entries, err := engine.collectEntries(context.Background(), src, 0, filters, rs)
	if err != nil {
		t.Fatalf("收集条目失败: %v", err)
	}
	rs.filesTotal = int64(len(entries))
	rs.bytesTotal = total

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	filesDone, bytesDone, err := engine.writeEntries(context.Background(), zw, entries, 6, rs)
	if err != nil {
		t.Fatalf("writeEntries 失败: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 zip 失败: %v", err)
	}
	if filesDone != count || bytesDone != total {
		t.Fatalf("统计 = %d files/%d bytes, want %d/%d", filesDone, bytesDone, count, total)
	}

	var active *state.Active
	for _, item := range bus.Snapshot().Active {
		if item.TaskID == "progresstask" {
			copied := item
			active = &copied
		}
	}
	if active == nil {
		t.Fatal("未找到 active 进度")
	}
	if active.Phase != "compressing" {
		t.Fatalf("Phase = %q, want compressing", active.Phase)
	}
	if active.FilesDone != count || active.BytesDone != total {
		t.Fatalf("进度 = %d files/%d bytes, want %d/%d", active.FilesDone, active.BytesDone, count, total)
	}
	if active.FilesTotal != count || active.BytesTotal != total {
		t.Fatalf("总量 = %d files/%d bytes, want %d/%d", active.FilesTotal, active.BytesTotal, count, total)
	}
	if active.CurrentFile != entries[len(entries)-1].relPath {
		t.Fatalf("CurrentFile = %q, want %q", active.CurrentFile, entries[len(entries)-1].relPath)
	}
}

// TestParallelWriteEntriesHonorsCancel 验证取消时 writeEntries 立即返回
// context.Canceled，而不是等待 worker 跑完。
func TestParallelWriteEntriesHonorsCancel(t *testing.T) {
	src := t.TempDir()
	for i := 0; i < 8; i++ {
		writeTestBytes(t, filepath.Join(src, fmt.Sprintf("f%02d.bin", i)), patternBytes(i, 1<<20))
	}

	engine := newTestEngine()
	filters, err := compileFilters(nil)
	if err != nil {
		t.Fatalf("编译过滤器失败: %v", err)
	}
	rs := &runState{engine: engine, taskID: "cancel", outputPath: "out.zip", warned: make(map[string]struct{})}
	entries, err := engine.collectEntries(context.Background(), src, 0, filters, rs)
	if err != nil {
		t.Fatalf("收集条目失败: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	filesDone, bytesDone, err := engine.writeEntries(ctx, zw, entries, 6, rs)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("错误 = %v, want context.Canceled", err)
	}
	if filesDone != 0 || bytesDone != 0 {
		t.Fatalf("取消后统计 = %d files/%d bytes, want 0/0", filesDone, bytesDone)
	}
}
