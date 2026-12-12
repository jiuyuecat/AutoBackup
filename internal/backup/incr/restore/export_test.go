package restore

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
)

// exportReadZip 解析导出的 zip 字节。
func exportReadZip(t *testing.T, data []byte) *zip.Reader {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("导出结果不是合法 zip: %v", err)
	}
	return reader
}

// exportEntries 按条目名建立索引。
func exportEntries(t *testing.T, reader *zip.Reader) map[string]*zip.File {
	t.Helper()
	entries := make(map[string]*zip.File, len(reader.File))
	for _, file := range reader.File {
		if _, exists := entries[file.Name]; exists {
			t.Fatalf("导出 zip 包含重复条目 %q", file.Name)
		}
		entries[file.Name] = file
	}
	return entries
}

// exportReadEntry 读取 zip 条目内容。
func exportReadEntry(t *testing.T, file *zip.File) []byte {
	t.Helper()
	reader, err := file.Open()
	if err != nil {
		t.Fatalf("打开导出条目 %s 失败: %v", file.Name, err)
	}
	data, err := io.ReadAll(reader)
	closeErr := reader.Close()
	if err != nil {
		t.Fatalf("读取导出条目 %s 失败: %v", file.Name, err)
	}
	if closeErr != nil {
		t.Fatalf("关闭导出条目 %s 失败: %v", file.Name, closeErr)
	}
	return data
}

// exportCheckFileEntry 断言普通文件条目内容逐字节一致。
func exportCheckFileEntry(t *testing.T, file *zip.File, want []byte) {
	t.Helper()
	got := exportReadEntry(t, file)
	if len(got) != len(want) {
		t.Fatalf("条目 %s 大小 = %d，期望 %d", file.Name, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("条目 %s 第 %d 字节不一致", file.Name, i)
		}
	}
}

// exportCheckMtime 断言 zip 条目的修改时间。扩展时间戳保留绝对时刻，允许
// DOS 时间的 2 秒精度误差。
func exportCheckMtime(t *testing.T, file *zip.File, want time.Time) {
	t.Helper()
	got := file.Modified
	if got.IsZero() {
		t.Fatalf("条目 %s 缺少修改时间", file.Name)
	}
	diff := got.Sub(want)
	if diff < 0 {
		diff = -diff
	}
	if diff > 2*time.Second {
		t.Fatalf("条目 %s 的修改时间 = %v，期望接近 %v", file.Name, got, want)
	}
}

// exportDirDigest 记录目录下全部普通文件的内容，用于确认导出没有修改卷。
func exportDirDigest(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录 %s 失败: %v", dir, err)
	}
	digest := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("读取文件 %s 失败: %v", entry.Name(), err)
		}
		digest[entry.Name()] = string(data)
	}
	return digest
}

// TestExportZipWholeVersion 导出一个完整增量版本，校验内容、目录、符号链接、
// 权限、mtime 与条目路径，并确认卷文件未被修改。
func TestExportZipWholeVersion(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture
	before := exportDirDigest(t, f.volumeDir)

	var buf bytes.Buffer
	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}, &buf)
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}

	if result.Files != 4 {
		t.Errorf("Files = %d，期望 4", result.Files)
	}
	wantBytes := int64(len(std.big) + len(std.small) + len(std.nested))
	if result.Bytes != wantBytes {
		t.Errorf("Bytes = %d，期望 %d", result.Bytes, wantBytes)
	}
	if len(result.Warnings) != 0 {
		t.Errorf("Warnings = %v，期望为空", result.Warnings)
	}

	entries := exportEntries(t, exportReadZip(t, buf.Bytes()))
	wantFiles := map[string][]byte{
		"big.bin":        std.big,
		"small.txt":      std.small,
		"empty.txt":      nil,
		"sub/nested.txt": std.nested,
	}
	for name, want := range wantFiles {
		file, ok := entries[name]
		if !ok {
			t.Fatalf("导出 zip 缺少条目 %s，实际条目 %v", name, exportNames(entries))
		}
		if file.FileInfo().IsDir() {
			t.Fatalf("条目 %s 被导出成目录", name)
		}
		exportCheckFileEntry(t, file, want)
	}

	if file := entries["small.txt"]; file.Mode().Perm() != 0o640 {
		t.Errorf("small.txt 权限 = %04o，期望 0640", file.Mode().Perm())
	}
	if file := entries["big.bin"]; file.Mode().Perm() != 0o644 {
		t.Errorf("big.bin 权限 = %04o，期望 0644", file.Mode().Perm())
	}
	exportCheckMtime(t, entries["small.txt"], restoreTestMtime())

	for _, name := range []string{"sub/", "deep/a/b/"} {
		file, ok := entries[name]
		if !ok {
			t.Fatalf("导出 zip 缺少目录条目 %q，实际条目 %v", name, exportNames(entries))
		}
		if !file.FileInfo().IsDir() {
			t.Fatalf("条目 %q 不是目录", name)
		}
		if !strings.HasSuffix(name, "/") {
			t.Fatalf("目录条目 %q 未以 / 结尾", name)
		}
	}

	if f.canSymlink {
		link, ok := entries["link.txt"]
		if !ok {
			t.Fatalf("导出 zip 缺少符号链接条目，实际条目 %v", exportNames(entries))
		}
		if link.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("link.txt 不是符号链接条目: %v", link.Mode())
		}
		if got := string(exportReadEntry(t, link)); got != "small.txt" {
			t.Errorf("符号链接内容 = %q，期望 small.txt", got)
		}
	}

	after := exportDirDigest(t, f.volumeDir)
	if len(after) != len(before) {
		t.Fatalf("导出后卷目录文件数 = %d，期望 %d", len(after), len(before))
	}
	for name, data := range before {
		if after[name] != data {
			t.Fatalf("导出修改了卷文件 %s", name)
		}
	}
}

// TestExportZipProgressCallback 验证 OnProgress 回调：至少一个条目时被调用、
// 总数与终态 result 口径一致、done 值单调不减、最后一个回调等于终态。
func TestExportZipProgressCallback(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture

	var calls []struct{ filesDone, filesTotal, bytesDone, bytesTotal int64 }
	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
		OnProgress: func(fd, ft, bd, bt int64) {
			calls = append(calls, struct{ filesDone, filesTotal, bytesDone, bytesTotal int64 }{fd, ft, bd, bt})
		},
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	if len(calls) == 0 {
		t.Fatal("期望 OnProgress 至少被调用一次，实际 0 次")
	}
	// 每个回调的总数必须固定，且与终态 result 口径一致。
	wantBytesTotal := int64(len(std.big) + len(std.small) + len(std.nested))
	wantFilesTotal := int64(4)
	for i, c := range calls {
		if c.filesTotal != wantFilesTotal || c.bytesTotal != wantBytesTotal {
			t.Errorf("第 %d 次回调总数 = %d/%d，期望 %d/%d", i, c.filesTotal, c.bytesTotal, wantFilesTotal, wantBytesTotal)
		}
		if i > 0 {
			prev := calls[i-1]
			if c.filesDone < prev.filesDone || c.bytesDone < prev.bytesDone {
				t.Errorf("第 %d 次回调进度倒退: %+v -> %+v", i, prev, c)
			}
		}
	}
	last := calls[len(calls)-1]
	if last.filesDone != result.Files || last.bytesDone != result.Bytes {
		t.Errorf("最后回调 = %d/%d，终态 result = %d/%d", last.filesDone, last.bytesDone, result.Files, result.Bytes)
	}
}

// TestExportZipNoProgressCallback 不传 OnProgress 时行为与原来一致（无回调，
// 导出仍成功）。现有测试均不传回调，这里显式验证不会因 nil 回调出错。
func TestExportZipNoProgressCallback(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture
	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("不传回调时导出失败: %v", err)
	}
	if result.Files != 4 {
		t.Errorf("Files = %d，期望 4", result.Files)
	}
}

// exportNames 返回条目名列表，便于失败时定位。
func exportNames(entries map[string]*zip.File) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	return names
}

// TestExportZipLatestVersion 验证 VersionID=0 使用最新版本。
func TestExportZipLatestVersion(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture

	var buf bytes.Buffer
	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
	}, &buf)
	if err != nil {
		t.Fatalf("导出最新版本失败: %v", err)
	}
	if result.Files != 4 {
		t.Errorf("Files = %d，期望 4", result.Files)
	}
	entries := exportEntries(t, exportReadZip(t, buf.Bytes()))
	if _, ok := entries["big.bin"]; !ok {
		t.Fatalf("最新版本导出缺少 big.bin，实际条目 %v", exportNames(entries))
	}
}

// TestExportZipCorruptBlock 篡改 dblock 条目后导出返回校验错误。
func TestExportZipCorruptBlock(t *testing.T) {
	f := restoreNewFixture(t)
	okData := []byte("good content")
	badData := []byte("bad content")
	f.addFile("ok.txt", okData)
	f.addFile("bad.txt", badData)
	f.build()

	ctx := context.Background()
	badHash := core.HashBase64(badData)
	block, err := f.db.FindBlock(ctx, badHash, int64(len(badData)))
	if err != nil {
		t.Fatalf("查询测试块失败: %v", err)
	}
	volumeRecord, err := f.db.GetVolume(ctx, block.VolumeID)
	if err != nil {
		t.Fatalf("查询测试卷失败: %v", err)
	}
	restoreRewriteZipEntry(t, volume.Path(f.volumeDir, volumeRecord.Name), badHash, []byte("BAD CONTENT"))

	var buf bytes.Buffer
	_, err = ExportZip(ctx, ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}, &buf)
	if err == nil {
		t.Fatal("期望块校验错误，实际导出成功")
	}
	if !strings.Contains(err.Error(), "校验失败") {
		t.Fatalf("错误 = %v，期望包含校验失败", err)
	}
}

// TestExportZipFullHashMismatch blockset.full_hash 错误时导出失败。
func TestExportZipFullHashMismatch(t *testing.T) {
	f := restoreNewFixture(t)
	f.addFileBadFullHash("bad-full.txt", []byte("content with wrong full hash"))
	f.build()

	_, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "内容校验失败") {
		t.Fatalf("错误 = %v，期望内容校验失败", err)
	}
}

// TestExportZipSkipsInvalidEntries 非法路径跳过并告警，合法文件继续。
func TestExportZipSkipsInvalidEntries(t *testing.T) {
	f := restoreNewFixture(t)
	f.addEmptyFile("../evil.txt")
	f.addFile("safe.txt", []byte("safe content"))
	f.build()

	var buf bytes.Buffer
	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}, &buf)
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	if result.Files != 1 || result.Bytes != int64(len("safe content")) {
		t.Errorf("Files = %d, Bytes = %d，期望 1 / %d", result.Files, result.Bytes, len("safe content"))
	}
	if !restoreWarningContains(result.Warnings, "非法") {
		t.Errorf("Warnings = %v，期望包含非法路径告警", result.Warnings)
	}

	entries := exportEntries(t, exportReadZip(t, buf.Bytes()))
	if len(entries) != 1 {
		t.Fatalf("条目 = %v，期望只有 safe.txt", exportNames(entries))
	}
	exportCheckFileEntry(t, entries["safe.txt"], []byte("safe content"))
}

// TestExportZipUnknownType 未知条目类型跳过并告警。
func TestExportZipUnknownType(t *testing.T) {
	var buf bytes.Buffer
	run := &exportRun{result: ExportResult{Warnings: []string{}}}
	zw := zip.NewWriter(&buf)
	err := run.writeEntry(context.Background(), zw, index.FileLookup{
		Path: "socket.sock", Type: "socket",
	})
	if closeErr := zw.Close(); closeErr != nil {
		t.Fatalf("关闭 zip 失败: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("未知类型应跳过而不是失败: %v", err)
	}
	if !restoreWarningContains(run.result.Warnings, "未知") {
		t.Fatalf("Warnings = %v，期望包含未知类型告警", run.result.Warnings)
	}
	if run.result.Files != 0 {
		t.Errorf("Files = %d，期望 0", run.result.Files)
	}
}

// TestExportZipMissingBlockset 大小非 0 但 blockset_id 为空属于索引损坏，
// 导出必须失败，不能产出空文件。
func TestExportZipMissingBlockset(t *testing.T) {
	f := restoreNewFixture(t)
	f.addFile("ok.txt", []byte("ok"))
	f.addFileNoBlockset("anomaly.txt", []byte("not stored"))
	f.build()

	var buf bytes.Buffer
	_, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}, &buf)
	if err == nil || !strings.Contains(err.Error(), "缺少块序列") {
		t.Fatalf("错误 = %v，期望缺少块序列", err)
	}
}

// TestExportZipPreflightErrors 覆盖参数校验、缺失索引库/目录与版本不存在。
func TestExportZipPreflightErrors(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture
	ctx := context.Background()

	noVersions := restoreNewFixture(t)

	cases := []struct {
		name string
		opts ExportOptions
		want string
	}{
		{
			name: "空索引目录",
			opts: ExportOptions{TaskID: f.task.ID, TargetDir: f.volumeDir},
			want: "索引目录不能为空",
		},
		{
			name: "空任务ID",
			opts: ExportOptions{IndexDir: f.indexDir, TargetDir: f.volumeDir},
			want: "任务 ID 不能为空",
		},
		{
			name: "空备份目录",
			opts: ExportOptions{IndexDir: f.indexDir, TaskID: f.task.ID},
			want: "备份目标目录不能为空",
		},
		{
			name: "负版本号",
			opts: ExportOptions{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.volumeDir, VersionID: -1},
			want: "不能为负数",
		},
		{
			name: "索引库不存在",
			opts: ExportOptions{IndexDir: filepath.Join(f.baseDir, "noindex"), TaskID: f.task.ID, TargetDir: f.volumeDir},
			want: "索引库不存在",
		},
		{
			name: "备份目录不存在",
			opts: ExportOptions{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: filepath.Join(f.baseDir, "novolumes")},
			want: "备份目标目录不存在",
		},
		{
			name: "版本不存在",
			opts: ExportOptions{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.volumeDir, VersionID: 9999},
			want: "版本 9999 不存在",
		},
		{
			name: "没有版本",
			opts: ExportOptions{IndexDir: noVersions.indexDir, TaskID: noVersions.task.ID, TargetDir: noVersions.volumeDir},
			want: "没有可导出的版本",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ExportZip(ctx, tc.opts, &bytes.Buffer{})
			if err == nil {
				t.Fatalf("期望错误包含 %q，实际为 nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误 %q 不包含 %q", err.Error(), tc.want)
			}
		})
	}
}

// TestExportZipCancel 已取消的上下文直接返回 context.Canceled。
func TestExportZipCancel(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var buf bytes.Buffer
	_, err := ExportZip(ctx, ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}, &buf)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("错误 = %v，期望 context.Canceled", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("取消后仍写入 %d 字节", buf.Len())
	}
}

// TestExportZipConcurrent 并发导出同一版本，确认每次调用独立 DB/blockStore。
func TestExportZipConcurrent(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture

	const workers = 4
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			var buf bytes.Buffer
			_, err := ExportZip(context.Background(), ExportOptions{
				IndexDir:  f.indexDir,
				TaskID:    f.task.ID,
				TargetDir: f.volumeDir,
				VersionID: f.filesetID,
			}, &buf)
			if err == nil {
				reader, readErr := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
				if readErr != nil {
					err = readErr
				} else if len(reader.File) == 0 {
					err = errors.New("导出结果为空")
				}
			}
			errs <- err
		}()
	}
	for i := 0; i < workers; i++ {
		if err := <-errs; err != nil {
			t.Errorf("并发导出失败: %v", err)
		}
	}
}

// TestExportZipInvalidEntryNames 结构不安全的条目名必须被跳过。
func TestExportZipInvalidEntryNames(t *testing.T) {
	// Windows 与 Unix 对路径分隔符的处理不同；这里只验证与平台无关的
	// 结构规则，避免测试依赖当前系统的文件名校验。
	for _, path := range []string{"../evil", "/abs", "a//b", "a/../b", "a/./b"} {
		if _, err := normalizeExportPath(path); err == nil {
			t.Errorf("路径 %q 应被拒绝", path)
		}
	}
	for _, path := range []string{"a.txt", "sub/a.txt", "a b/c d.txt"} {
		if got, err := normalizeExportPath(path); err != nil || got != path {
			t.Errorf("路径 %q 应通过，got=%q err=%v", path, got, err)
		}
	}
}

// TestExportZipOnWarningCallback 验证 OnWarning：每条警告（含 flushSuppressed
// 的截断汇总行）都按 result.Warnings 的顺序回调一次，内容与终态完全一致。
func TestExportZipOnWarningCallback(t *testing.T) {
	f := restoreNewFixture(t)
	f.addEmptyFile("../evil.txt")
	f.addFile("safe.txt", []byte("safe content"))
	f.build()

	var got []string
	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
		OnWarning: func(msg string) { got = append(got, msg) },
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	if len(result.Warnings) == 0 {
		t.Fatal("期望至少一条警告")
	}
	if len(got) != len(result.Warnings) {
		t.Fatalf("OnWarning 调用 %d 次，result.Warnings 有 %d 条", len(got), len(result.Warnings))
	}
	for i := range got {
		if got[i] != result.Warnings[i] {
			t.Errorf("第 %d 条回调 = %q，期望 %q", i, got[i], result.Warnings[i])
		}
	}
}

// TestExportZipOnWarningNilSafe 不传 OnWarning 时（浏览器下载路径）行为不变：
// 警告仍进入 result.Warnings，导出不因 nil 回调出错。
func TestExportZipOnWarningNilSafe(t *testing.T) {
	f := restoreNewFixture(t)
	f.addEmptyFile("../evil.txt")
	f.addFile("safe.txt", []byte("safe content"))
	f.build()

	result, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("不传 OnWarning 时导出失败: %v", err)
	}
	if !restoreWarningContains(result.Warnings, "非法") {
		t.Errorf("Warnings = %v，期望包含非法路径告警", result.Warnings)
	}
}

// TestExportZipOnWarningFlushSuppressed 验证被截断的警告不逐条回调，
// 但末尾的汇总提示会通过 OnWarning 回调，与 result.Warnings 一一对应。
func TestExportZipOnWarningFlushSuppressed(t *testing.T) {
	run := &exportRun{
		result:    ExportResult{Warnings: []string{}},
		onWarning: func(string) {},
	}
	var got []string
	run.onWarning = func(msg string) { got = append(got, msg) }
	for i := 0; i < maxReportItems+7; i++ {
		run.warnf("警告 %d", i)
	}
	if len(got) != maxReportItems {
		t.Fatalf("截断前回调 %d 次，期望 %d", len(got), maxReportItems)
	}
	run.flushSuppressed()
	if len(run.result.Warnings) != maxReportItems+1 {
		t.Fatalf("Warnings = %d 条，期望 %d", len(run.result.Warnings), maxReportItems+1)
	}
	if len(got) != maxReportItems+1 {
		t.Fatalf("flushSuppressed 后回调 %d 次，期望 %d", len(got), maxReportItems+1)
	}
	if got[len(got)-1] != run.result.Warnings[len(run.result.Warnings)-1] {
		t.Errorf("汇总回调 = %q，期望 %q", got[len(got)-1], run.result.Warnings[len(run.result.Warnings)-1])
	}
}
