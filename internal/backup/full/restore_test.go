package full

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"autobackup/internal/state"
)

// restoreZipItem 是手工构造 zip 的一个条目；mode 为 0 时不写入权限位。
type restoreZipItem struct {
	name string
	data []byte
	mode fs.FileMode
	mod  time.Time
}

// restoreWriteZip 用 archive/zip 手工写测试 zip，不依赖备份引擎。
func restoreWriteZip(t *testing.T, path string, items []restoreZipItem) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("创建测试 zip 失败 %s: %v", path, err)
	}
	defer func() { _ = file.Close() }()

	zw := zip.NewWriter(file)
	for _, item := range items {
		header := &zip.FileHeader{Name: item.name, Method: zip.Deflate}
		if !item.mod.IsZero() {
			header.Modified = item.mod
		}
		if item.mode != 0 {
			header.SetMode(item.mode)
		}
		writer, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatalf("创建 zip 条目失败 %s: %v", item.name, err)
		}
		if len(item.data) > 0 {
			if _, err := writer.Write(item.data); err != nil {
				t.Fatalf("写入 zip 条目失败 %s: %v", item.name, err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭测试 zip 失败 %s: %v", path, err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("关闭测试 zip 文件失败 %s: %v", path, err)
	}
}

func restoreReadBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取恢复文件失败 %s: %v", path, err)
	}
	return data
}

func restoreHasWarning(warnings []string, substr string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, substr) {
			return true
		}
	}
	return false
}

// restoreCheckMtime 断言 mtime 与期望相差不超过 2s（zip DOS 时间精度为 2s）。
func restoreCheckMtime(t *testing.T, path string, want time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("读取恢复文件信息失败 %s: %v", path, err)
	}
	diff := info.ModTime().Sub(want)
	if diff < 0 {
		diff = -diff
	}
	if diff > 2*time.Second {
		t.Fatalf("mtime 不符 %s: 实际 %v，期望 %v", path, info.ModTime(), want)
	}
}

// restoreCheckPerm 在 Unix 上断言权限位；Windows 无 Unix mode 语义，跳过。
func restoreCheckPerm(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("读取恢复文件信息失败 %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("权限不符 %s: 实际 %04o，期望 %04o", path, got, want)
	}
}

// restoreListFiles 返回目标目录下所有普通文件的 "/" 相对路径。
func restoreListFiles(t *testing.T, root string) []string {
	t.Helper()
	files := make([]string, 0)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("遍历恢复目录失败 %s: %v", root, err)
	}
	sort.Strings(files)
	return files
}

// restoreAssertNoTemps 断言目标目录下没有恢复临时文件。
func restoreAssertNoTemps(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".autobackup-restore-") || strings.HasSuffix(name, ".tmp") {
			t.Errorf("恢复后残留临时文件: %s", path)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("检查临时文件失败 %s: %v", root, err)
	}
}

func TestRestoreBasic(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "fulltest_20261208_030000.zip")
	mod := time.Date(2024, 5, 6, 7, 8, 10, 0, time.Local)
	binary := []byte{0x00, 0x01, 0xff, 0xfe, 'a', 'b', 0x00}
	items := []restoreZipItem{
		{name: "docs/", mode: os.ModeDir | 0o750, mod: mod},
		{name: "docs/readme.txt", data: []byte("hello restore"), mode: 0o640, mod: mod},
		{name: "empty.bin", mode: 0o644, mod: mod},
		{name: "中文 文件.txt", data: []byte("中文内容"), mode: 0o644, mod: mod},
		{name: "bin/data.bin", data: binary, mode: 0o600, mod: mod},
	}
	restoreWriteZip(t, zipPath, items)

	target := filepath.Join(t.TempDir(), "restore-target")
	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}

	wantBytes := int64(len("hello restore") + len("中文内容") + len(binary))
	if report.Files != 4 || report.Bytes != wantBytes {
		t.Fatalf("报告不符: Files=%d Bytes=%d，期望 Files=4 Bytes=%d", report.Files, report.Bytes, wantBytes)
	}
	if report.Skipped != 0 {
		t.Fatalf("不应有跳过条目，实际 %d: %v", report.Skipped, report.Warnings)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("不应有告警: %v", report.Warnings)
	}

	files := map[string][]byte{
		"docs/readme.txt": []byte("hello restore"),
		"empty.bin":       {},
		"中文 文件.txt":       []byte("中文内容"),
		"bin/data.bin":    binary,
	}
	for name, want := range files {
		path := filepath.Join(target, filepath.FromSlash(name))
		if got := restoreReadBytes(t, path); !bytes.Equal(got, want) {
			t.Fatalf("文件内容不符 %s: 实际 %q，期望 %q", name, got, want)
		}
		restoreCheckMtime(t, path, mod)
	}

	docs := filepath.Join(target, "docs")
	info, err := os.Stat(docs)
	if err != nil {
		t.Fatalf("恢复目录不存在 %s: %v", docs, err)
	}
	if !info.IsDir() {
		t.Fatalf("恢复路径不是目录: %s", docs)
	}
	restoreCheckMtime(t, docs, mod)
	restoreCheckPerm(t, docs, 0o750)
	restoreCheckPerm(t, filepath.Join(target, "docs", "readme.txt"), 0o640)
	restoreCheckPerm(t, filepath.Join(target, "bin", "data.bin"), 0o600)
	if got := restoreListFiles(t, target); len(got) != 4 {
		t.Fatalf("恢复文件数量不符: %v", got)
	}
	restoreAssertNoTemps(t, target)
}

func TestRestoreConflictPolicies(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "conflict.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: "a.txt", data: []byte("new"), mode: 0o644},
	})

	tests := []struct {
		name         string
		conflict     string
		wantOriginal string
		wantRenamed  string
		wantFiles    int64
		wantSkipped  int64
	}{
		{name: "overwrite", conflict: "overwrite", wantOriginal: "new", wantFiles: 1},
		{name: "overwrite 空值", conflict: "", wantOriginal: "new", wantFiles: 1},
		{name: "skip", conflict: "skip", wantOriginal: "old", wantSkipped: 1},
		{name: "rename", conflict: "rename", wantOriginal: "old", wantRenamed: "new", wantFiles: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target := t.TempDir()
			original := filepath.Join(target, "a.txt")
			writeTestFile(t, original, "old")

			report, err := Restore(context.Background(), RestoreOptions{
				ZipPath:   zipPath,
				TargetDir: target,
				Conflict:  tc.conflict,
			})
			if err != nil {
				t.Fatalf("恢复失败: %v", err)
			}
			if report.Files != tc.wantFiles || report.Skipped != tc.wantSkipped {
				t.Fatalf("报告不符: Files=%d Skipped=%d，期望 Files=%d Skipped=%d",
					report.Files, report.Skipped, tc.wantFiles, tc.wantSkipped)
			}
			if got := string(restoreReadBytes(t, original)); got != tc.wantOriginal {
				t.Fatalf("原文件内容不符: 实际 %q，期望 %q", got, tc.wantOriginal)
			}
			if tc.wantRenamed != "" {
				renamed := filepath.Join(target, "a_1.txt")
				if got := string(restoreReadBytes(t, renamed)); got != tc.wantRenamed {
					t.Fatalf("重命名文件内容不符: 实际 %q，期望 %q", got, tc.wantRenamed)
				}
			}
		})
	}

	t.Run("rename 递增", func(t *testing.T) {
		target := t.TempDir()
		writeTestFile(t, filepath.Join(target, "a.txt"), "old")
		writeTestFile(t, filepath.Join(target, "a_1.txt"), "occupied")

		report, err := Restore(context.Background(), RestoreOptions{
			ZipPath:   zipPath,
			TargetDir: target,
			Conflict:  "rename",
		})
		if err != nil {
			t.Fatalf("恢复失败: %v", err)
		}
		if report.Files != 1 {
			t.Fatalf("文件数不符: %d", report.Files)
		}
		if got := string(restoreReadBytes(t, filepath.Join(target, "a_2.txt"))); got != "new" {
			t.Fatalf("a_2.txt 内容不符: %q", got)
		}
		if got := string(restoreReadBytes(t, filepath.Join(target, "a.txt"))); got != "old" {
			t.Fatalf("原文件被改动: %q", got)
		}
	})
}

func TestRestorePathSafety(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}

	invalid := []string{
		"../evil.txt",
		"/abs.txt",
		"a/../../evil.txt",
	}
	if runtime.GOOS == "windows" {
		// Linux 允许这些文件名；Windows 必须跳过。
		invalid = append(invalid, `C:\evil.txt`, "C:evil.txt", "CON", "NUL", "a<b.txt", "trail.", "trail ")
	}

	items := []restoreZipItem{{name: "ok.txt", data: []byte("ok"), mode: 0o644}}
	for _, name := range invalid {
		items = append(items, restoreZipItem{name: name, data: []byte("evil"), mode: 0o644})
	}
	zipPath := filepath.Join(base, "unsafe.zip")
	restoreWriteZip(t, zipPath, items)

	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Files != 1 {
		t.Fatalf("合法文件数不符: %d，告警: %v", report.Files, report.Warnings)
	}
	if report.Skipped != int64(len(invalid)) {
		t.Fatalf("跳过数不符: %d，期望 %d，告警: %v",
			report.Skipped, len(invalid), report.Warnings)
	}
	for _, name := range invalid {
		if !restoreHasWarning(report.Warnings, name) {
			t.Fatalf("缺少条目 %q 的告警: %v", name, report.Warnings)
		}
	}

	if got := restoreListFiles(t, target); len(got) != 1 || got[0] != "ok.txt" {
		t.Fatalf("目标目录出现非法条目: %v", got)
	}
	for _, outside := range []string{
		filepath.Join(base, "evil.txt"),
		filepath.Join(base, "a", "evil.txt"),
	} {
		if _, err := os.Lstat(outside); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("目标目录外出现文件: %s（err=%v）", outside, err)
		}
	}
	restoreAssertNoTemps(t, target)
}

func TestRestoreCaseConflict(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "case.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: "A.txt", data: []byte("upper"), mode: 0o644},
		{name: "a.txt", data: []byte("lower"), mode: 0o644},
	})

	target := filepath.Join(t.TempDir(), "target")
	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}

	if runtime.GOOS == "windows" {
		if report.Files != 1 || report.Skipped != 1 {
			t.Fatalf("Windows 上应保留首个: Files=%d Skipped=%d，告警: %v",
				report.Files, report.Skipped, report.Warnings)
		}
		if !restoreHasWarning(report.Warnings, "大小写") {
			t.Fatalf("缺少大小写冲突告警: %v", report.Warnings)
		}
		if got := string(restoreReadBytes(t, filepath.Join(target, "A.txt"))); got != "upper" {
			t.Fatalf("保留的文件内容不符: %q", got)
		}
		return
	}

	// Linux 区分大小写，两个文件都应恢复。
	if report.Files != 2 || report.Skipped != 0 {
		t.Fatalf("Linux 上两个文件都应恢复: Files=%d Skipped=%d，告警: %v",
			report.Files, report.Skipped, report.Warnings)
	}
	if got := string(restoreReadBytes(t, filepath.Join(target, "A.txt"))); got != "upper" {
		t.Fatalf("A.txt 内容不符: %q", got)
	}
	if got := string(restoreReadBytes(t, filepath.Join(target, "a.txt"))); got != "lower" {
		t.Fatalf("a.txt 内容不符: %q", got)
	}
}

func TestRestoreDirectoryMetadata(t *testing.T) {
	mod := time.Date(2021, 2, 3, 4, 5, 8, 0, time.Local)
	zipPath := filepath.Join(t.TempDir(), "dirs.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: "sub/", mode: os.ModeDir | 0o700, mod: mod},
		{name: "sub/deep/", mode: os.ModeDir | 0o755, mod: mod},
		{name: "sub/deep/file.txt", data: []byte("content"), mode: 0o644, mod: mod},
	})

	target := filepath.Join(t.TempDir(), "target")
	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Files != 1 {
		t.Fatalf("文件数不符: %d", report.Files)
	}

	for _, dir := range []string{"sub", "sub/deep"} {
		path := filepath.Join(target, filepath.FromSlash(dir))
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("目录不存在 %s: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("不是目录: %s", dir)
		}
		// 写文件会改变父目录 mtime，恢复流程必须在最后还原。
		restoreCheckMtime(t, path, mod)
	}
	restoreCheckPerm(t, filepath.Join(target, "sub"), 0o700)
	restoreCheckPerm(t, filepath.Join(target, "sub", "deep"), 0o755)
}

func TestRestoreLongPath(t *testing.T) {
	part := strings.Repeat("d", 40)
	rel := strings.Join([]string{"long", part, part, part, part, part, part, part, "file.txt"}, "/")
	if len(rel) <= 260 {
		t.Fatalf("测试路径不够长: %d", len(rel))
	}

	zipPath := filepath.Join(t.TempDir(), "long.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: rel, data: []byte("deep"), mode: 0o644},
	})

	target := filepath.Join(t.TempDir(), "target")
	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复超长路径失败: %v", err)
	}
	if report.Files != 1 || report.Skipped != 0 {
		t.Fatalf("报告不符: Files=%d Skipped=%d，告警: %v",
			report.Files, report.Skipped, report.Warnings)
	}
	if got := string(restoreReadBytes(t, filepath.Join(target, filepath.FromSlash(rel)))); got != "deep" {
		t.Fatalf("超长路径文件内容不符: %q", got)
	}
}

func TestRestoreSkipsSymlink(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "symlink.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: "link", data: []byte("../../outside"), mode: os.ModeSymlink | 0o777},
		{name: "normal.txt", data: []byte("ok"), mode: 0o644},
	})

	target := filepath.Join(t.TempDir(), "target")
	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Files != 1 || report.Skipped != 0 {
		t.Fatalf("报告不符: Files=%d Skipped=%d，告警: %v",
			report.Files, report.Skipped, report.Warnings)
	}
	if !restoreHasWarning(report.Warnings, "符号链接") {
		t.Fatalf("缺少符号链接告警: %v", report.Warnings)
	}
	if _, err := os.Lstat(filepath.Join(target, "link")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("符号链接条目不应被创建（err=%v）", err)
	}
}

func TestRestoreRejectsSymlinkParent(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("仅在 Linux 上创建符号链接")
	}

	base := t.TempDir()
	target := filepath.Join(base, "target")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("创建外部目录失败: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(target, "sub")); err != nil {
		t.Fatalf("创建符号链接失败: %v", err)
	}

	zipPath := filepath.Join(base, "escape.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: "sub/pwn.txt", data: []byte("escaped"), mode: 0o644},
	})

	report, err := Restore(context.Background(), RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Files != 0 || report.Skipped != 1 {
		t.Fatalf("报告不符: Files=%d Skipped=%d，告警: %v",
			report.Files, report.Skipped, report.Warnings)
	}
	if _, err := os.Lstat(filepath.Join(outside, "pwn.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("经由符号链接写到了目标目录外（err=%v）", err)
	}
}

func TestRestoreCancel(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "cancel.zip")
	items := make([]restoreZipItem, 0, 32)
	for i := 0; i < 32; i++ {
		items = append(items, restoreZipItem{
			name: filepath.ToSlash(filepath.Join("data", "file-"+string(rune('a'+i%26))+".bin")),
			data: bytes.Repeat([]byte{byte(i)}, 32*1024),
			mode: 0o644,
		})
	}
	restoreWriteZip(t, zipPath, items)

	target := filepath.Join(t.TempDir(), "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := Restore(ctx, RestoreOptions{ZipPath: zipPath, TargetDir: target})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后应返回 context.Canceled，实际: %v", err)
	}
	restoreAssertNoTemps(t, target)
}

func TestRestoreInvalidInputs(t *testing.T) {
	dir := t.TempDir()

	badZip := filepath.Join(dir, "bad.zip")
	writeTestBytes(t, badZip, []byte("this is not a zip"))
	if _, err := Restore(context.Background(), RestoreOptions{
		ZipPath:   badZip,
		TargetDir: filepath.Join(dir, "bad-target"),
	}); err == nil {
		t.Fatal("损坏 zip 应返回错误")
	}

	if _, err := Restore(context.Background(), RestoreOptions{
		ZipPath:   filepath.Join(dir, "missing.zip"),
		TargetDir: filepath.Join(dir, "missing-target"),
	}); err == nil {
		t.Fatal("不存在的 zip 应返回错误")
	}

	emptyZip := filepath.Join(dir, "empty.zip")
	restoreWriteZip(t, emptyZip, nil)
	fileTarget := filepath.Join(dir, "not-a-dir")
	writeTestFile(t, fileTarget, "x")
	if _, err := Restore(context.Background(), RestoreOptions{
		ZipPath:   emptyZip,
		TargetDir: fileTarget,
	}); err == nil {
		t.Fatal("目标路径是文件时应返回错误")
	}

	if _, err := Restore(context.Background(), RestoreOptions{
		ZipPath:   emptyZip,
		TargetDir: filepath.Join(dir, "invalid-conflict"),
		Conflict:  "replace",
	}); err == nil || !strings.Contains(err.Error(), "冲突策略") {
		t.Fatalf("非法冲突策略应返回中文错误，实际: %v", err)
	}

	if _, err := Restore(context.Background(), RestoreOptions{
		ZipPath:   dir,
		TargetDir: filepath.Join(dir, "dir-target"),
	}); err == nil {
		t.Fatal("zip 路径是目录时应返回错误")
	}

	emptyTarget := filepath.Join(dir, "empty-target")
	report, err := Restore(context.Background(), RestoreOptions{
		ZipPath:   emptyZip,
		TargetDir: emptyTarget,
	})
	if err != nil {
		t.Fatalf("空 zip 恢复失败: %v", err)
	}
	if report.Files != 0 || report.Bytes != 0 || report.Skipped != 0 {
		t.Fatalf("空 zip 报告不符: %+v", report)
	}
	info, err := os.Stat(emptyTarget)
	if err != nil || !info.IsDir() {
		t.Fatalf("空 zip 也应创建目标目录: info=%v err=%v", info, err)
	}
}

func TestRestoreProgressKeepsOtherTasks(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "progress.zip")
	restoreWriteZip(t, zipPath, []restoreZipItem{
		{name: "a.txt", data: []byte("a"), mode: 0o644},
		{name: "b.txt", data: []byte("b"), mode: 0o644},
	})

	bus := state.New(10)
	bus.UpdateActive(state.Active{TaskID: "backup", Phase: "compressing", FilesDone: 3})

	target := filepath.Join(t.TempDir(), "target")
	report, err := Restore(context.Background(), RestoreOptions{
		ZipPath:   zipPath,
		TargetDir: target,
		TaskID:    "restore-test",
		Bus:       bus,
	})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Files != 2 {
		t.Fatalf("文件数不符: %d", report.Files)
	}

	active := bus.Snapshot().Active
	if len(active) != 1 || active[0].TaskID != "backup" {
		t.Fatalf("恢复结束应移除本任务并保留其他任务: %+v", active)
	}
}

// TestRestoreReportsKindAndJobID 验证全量恢复上报的 Active 带 kind/job_id，
// 系统状态页据此区分恢复与备份；Kind 留空时按 restore 处理。
func TestRestoreReportsKindAndJobID(t *testing.T) {
	bus := state.New(10)

	run := &restoreRun{bus: bus, taskID: "restore-kind", kind: "restore", jobID: "job-42"}
	run.progress("")
	active, ok := bus.ActiveByTask("restore-kind")
	if !ok || active.Kind != "restore" || active.JobID != "job-42" {
		t.Fatalf("恢复进度缺少 kind/job_id: %+v ok=%v", active, ok)
	}

	runDefault := &restoreRun{bus: bus, taskID: "restore-default"}
	runDefault.progress("")
	if active, _ := bus.ActiveByTask("restore-default"); active.Kind != "restore" {
		t.Fatalf("空 Kind 应按 restore 上报，实际 %q", active.Kind)
	}
}
