package restore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
)

// TestRestoreWholeVersion 整版本恢复：内容逐字节、空文件、目录、符号链接、
// 元数据、进度清理与日志。
func TestRestoreWholeVersion(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture

	logDir := filepath.Join(f.baseDir, "logs")
	logger, err := logfile.Open(logfile.Options{Dir: logDir})
	if err != nil {
		t.Fatalf("打开日志失败: %v", err)
	}
	bus := state.New(50)

	engine := New(Options{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.restoreDir,
		Log:       logger,
		Bus:       bus,
	})
	report, err := engine.Restore(context.Background(), Request{VersionID: f.filesetID}, f.task)
	if err != nil {
		t.Fatalf("整版本恢复失败: %v", err)
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("关闭日志失败: %v", err)
	}

	if report.Restored != 4 {
		t.Errorf("Restored = %d，期望 4", report.Restored)
	}
	wantBytes := int64(len(std.big) + len(std.small) + len(std.nested))
	if report.Bytes != wantBytes {
		t.Errorf("Bytes = %d，期望 %d", report.Bytes, wantBytes)
	}
	if report.Skipped != 0 {
		t.Errorf("Skipped = %d，期望 0", report.Skipped)
	}
	if len(report.Errors) != 0 {
		t.Errorf("Errors = %v，期望为空", report.Errors)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Warnings = %v，期望为空", report.Warnings)
	}

	restoreCheckFile(t, f.restoreDir, "big.bin", std.big)
	restoreCheckFile(t, f.restoreDir, "small.txt", std.small)
	restoreCheckFile(t, f.restoreDir, "sub/nested.txt", std.nested)

	emptyPath := filepath.Join(f.restoreDir, "empty.txt")
	info, err := os.Stat(emptyPath)
	if err != nil {
		t.Fatalf("空文件未恢复: %v", err)
	}
	if info.Size() != 0 {
		t.Errorf("空文件大小 = %d，期望 0", info.Size())
	}

	for _, dir := range []string{"sub", "deep/a/b"} {
		info, err := os.Stat(filepath.Join(f.restoreDir, filepath.FromSlash(dir)))
		if err != nil {
			t.Fatalf("目录 %s 未恢复: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s 不是目录", dir)
		}
	}

	if f.canSymlink {
		linkPath := filepath.Join(f.restoreDir, "link.txt")
		info, err := os.Lstat(linkPath)
		if err != nil {
			t.Fatalf("符号链接未恢复: %v", err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("link.txt 不是符号链接: %v", info.Mode())
		}
		target, err := os.Readlink(linkPath)
		if err != nil {
			t.Fatalf("读取符号链接失败: %v", err)
		}
		if target != "small.txt" {
			t.Errorf("符号链接目标 = %q，期望 small.txt", target)
		}
	}

	restoreCheckMtime(t, filepath.Join(f.restoreDir, "big.bin"))
	restoreCheckMtime(t, filepath.Join(f.restoreDir, "small.txt"))
	restoreCheckMtime(t, filepath.Join(f.restoreDir, "sub"))
	restoreCheckMode(t, filepath.Join(f.restoreDir, "big.bin"), 0o644)
	restoreCheckMode(t, filepath.Join(f.restoreDir, "small.txt"), 0o640)

	if active := bus.Snapshot().Active; len(active) != 0 {
		t.Errorf("恢复结束后 active 未清理: %+v", active)
	}

	logText := restoreReadLog(t, logDir)
	if !strings.Contains(logText, "[恢复]") {
		t.Errorf("日志缺少逐文件恢复记录:\n%s", logText)
	}
	if !strings.Contains(logText, "恢复完成") {
		t.Errorf("日志缺少完成记录:\n%s", logText)
	}
	restoreAssertNoTmp(t, f.restoreDir)
}

// TestRestoreReadsBlocksFromSubdirs 确认 dblock/dindex 位于子目录时恢复仍能
// 按索引记录定位并读取数据块。
func TestRestoreReadsBlocksFromSubdirs(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture

	files, err := volume.ScanLayout(f.volumeDir)
	if err != nil {
		t.Fatalf("扫描卷布局失败: %v", err)
	}
	var dblock, dindex int
	for _, file := range files {
		switch {
		case strings.HasSuffix(file.Name, ".dblock.zip"):
			if !strings.HasPrefix(file.Rel, volume.DirBlocks+"/") {
				t.Fatalf("dblock 不在 %s/ 下: %s", volume.DirBlocks, file.Rel)
			}
			dblock++
		case strings.HasSuffix(file.Name, ".dindex.zip"):
			if !strings.HasPrefix(file.Rel, volume.DirIndexes+"/") {
				t.Fatalf("dindex 不在 %s/ 下: %s", volume.DirIndexes, file.Rel)
			}
			dindex++
		}
	}
	if dblock == 0 || dindex == 0 {
		t.Fatalf("卷布局缺少 dblock(%d)/dindex(%d)", dblock, dindex)
	}

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("从新布局恢复失败: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("从新布局恢复出错: %v", report.Errors)
	}
	restoreCheckFile(t, f.restoreDir, "big.bin", std.big)
}

// TestRestoreRange 范围恢复：单个文件与目录前缀。
func TestRestoreRange(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture
	ctx := context.Background()

	t.Run("单文件", func(t *testing.T) {
		dir := filepath.Join(f.baseDir, "restore-single")
		engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: dir})
		report, err := engine.Restore(ctx, Request{Paths: []string{"small.txt"}}, f.task)
		if err != nil {
			t.Fatalf("单文件恢复失败: %v", err)
		}
		if report.Restored != 1 || report.Bytes != int64(len(std.small)) {
			t.Errorf("Restored = %d, Bytes = %d，期望 1 / %d", report.Restored, report.Bytes, len(std.small))
		}
		restoreCheckFile(t, dir, "small.txt", std.small)
		restoreCheckAbsent(t, filepath.Join(dir, "big.bin"))
		restoreCheckAbsent(t, filepath.Join(dir, "empty.txt"))
		restoreCheckAbsent(t, filepath.Join(dir, "sub"))
		restoreAssertNoTmp(t, dir)
	})

	t.Run("目录前缀", func(t *testing.T) {
		dir := filepath.Join(f.baseDir, "restore-sub")
		engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: dir})
		report, err := engine.Restore(ctx, Request{Paths: []string{"sub"}}, f.task)
		if err != nil {
			t.Fatalf("目录恢复失败: %v", err)
		}
		if report.Restored != 1 {
			t.Errorf("Restored = %d，期望 1", report.Restored)
		}
		restoreCheckFile(t, dir, "sub/nested.txt", std.nested)
		restoreCheckAbsent(t, filepath.Join(dir, "big.bin"))
		restoreCheckAbsent(t, filepath.Join(dir, "small.txt"))
	})

	t.Run("未匹配范围", func(t *testing.T) {
		dir := filepath.Join(f.baseDir, "restore-missing")
		engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: dir})
		report, err := engine.Restore(ctx, Request{Paths: []string{"not-there"}}, f.task)
		if err != nil {
			t.Fatalf("未匹配范围恢复失败: %v", err)
		}
		if report.Restored != 0 {
			t.Errorf("Restored = %d，期望 0", report.Restored)
		}
		if !restoreWarningContains(report.Warnings, "不存在") {
			t.Errorf("Warnings = %v，期望包含“不存在”", report.Warnings)
		}
	})
}

// TestRestoreConflictPolicies 覆盖 overwrite/skip/rename 与已存在目录复用。
func TestRestoreConflictPolicies(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture
	ctx := context.Background()

	newEngine := func(dir, policy string) *Engine {
		return New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: dir, Conflict: policy})
	}
	writeOld := func(t *testing.T, dir string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建目标目录失败: %v", err)
		}
		path := filepath.Join(dir, "small.txt")
		if err := os.WriteFile(path, []byte("old content"), 0o644); err != nil {
			t.Fatalf("写入旧文件失败: %v", err)
		}
		return path
	}

	t.Run("overwrite", func(t *testing.T) {
		dir := filepath.Join(f.baseDir, "conflict-overwrite")
		path := writeOld(t, dir)
		report, err := newEngine(dir, ConflictOverwrite).Restore(ctx, Request{Paths: []string{"small.txt"}}, f.task)
		if err != nil {
			t.Fatalf("overwrite 恢复失败: %v", err)
		}
		if report.Restored != 1 {
			t.Errorf("Restored = %d，期望 1", report.Restored)
		}
		restoreCheckFile(t, dir, "small.txt", std.small)
		if data, _ := os.ReadFile(path); string(data) != string(std.small) {
			t.Errorf("overwrite 后内容 = %q", data)
		}
		restoreAssertNoTmp(t, dir)
	})

	t.Run("skip", func(t *testing.T) {
		dir := filepath.Join(f.baseDir, "conflict-skip")
		path := writeOld(t, dir)
		report, err := newEngine(dir, ConflictSkip).Restore(ctx, Request{Paths: []string{"small.txt"}}, f.task)
		if err != nil {
			t.Fatalf("skip 恢复失败: %v", err)
		}
		if report.Restored != 0 || report.Skipped != 1 {
			t.Errorf("Restored = %d, Skipped = %d，期望 0 / 1", report.Restored, report.Skipped)
		}
		if data, _ := os.ReadFile(path); string(data) != "old content" {
			t.Errorf("skip 后内容 = %q，期望保持旧内容", data)
		}
		if len(report.Warnings) != 0 {
			t.Errorf("用户选择的 skip 不应产生警告: %v", report.Warnings)
		}
	})

	t.Run("rename", func(t *testing.T) {
		dir := filepath.Join(f.baseDir, "conflict-rename")
		path := writeOld(t, dir)
		report, err := newEngine(dir, ConflictRename).Restore(ctx, Request{Paths: []string{"small.txt"}}, f.task)
		if err != nil {
			t.Fatalf("rename 恢复失败: %v", err)
		}
		if report.Restored != 1 || report.Skipped != 0 {
			t.Errorf("Restored = %d, Skipped = %d，期望 1 / 0", report.Restored, report.Skipped)
		}
		if data, _ := os.ReadFile(path); string(data) != "old content" {
			t.Errorf("原文件被覆盖: %q", data)
		}
		restoreCheckFile(t, dir, "small_1.txt", std.small)
	})

	t.Run("rename 点文件", func(t *testing.T) {
		dot := restoreNewFixture(t)
		dot.addFile(".env", []byte("new dotenv"))
		dot.build()
		dir := filepath.Join(dot.baseDir, "conflict-dot")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建目标目录失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("old dotenv"), 0o644); err != nil {
			t.Fatalf("写入旧点文件失败: %v", err)
		}
		engine := New(Options{
			IndexDir: dot.indexDir, TaskID: dot.task.ID,
			TargetDir: dir, Conflict: ConflictRename,
		})
		report, err := engine.Restore(ctx, Request{}, dot.task)
		if err != nil {
			t.Fatalf("点文件 rename 恢复失败: %v", err)
		}
		if report.Restored != 1 {
			t.Errorf("Restored = %d，期望 1", report.Restored)
		}
		restoreCheckFile(t, dir, ".env", []byte("old dotenv"))
		restoreCheckFile(t, dir, ".env_1", []byte("new dotenv"))
	})

	t.Run("复用已存在目录", func(t *testing.T) {
		dir := filepath.Join(f.baseDir, "conflict-dir")
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatalf("创建旧目录失败: %v", err)
		}
		report, err := newEngine(dir, ConflictOverwrite).Restore(ctx, Request{Paths: []string{"sub"}}, f.task)
		if err != nil {
			t.Fatalf("目录复用恢复失败: %v", err)
		}
		if report.Restored != 1 || report.Skipped != 0 {
			t.Errorf("Restored = %d, Skipped = %d，期望 1 / 0", report.Restored, report.Skipped)
		}
		restoreCheckFile(t, dir, "sub/nested.txt", std.nested)
	})
}

// TestRestoreRejectsUnsafePaths 验证路径穿越、绝对路径、盘符与平台非法名。
func TestRestoreRejectsUnsafePaths(t *testing.T) {
	f := restoreNewFixture(t)
	invalidAll := []string{"../evil.txt", "/abs.txt", "sub/../../escape.txt"}
	// 盘符只对 Windows 非法；Linux 会把 C:foo / C:\foo 当作普通文件名恢复。
	invalidWindows := []string{`C:\evil.txt`, "C:evil.txt", "CON", "a<b.txt", "trail.", "trail "}
	for _, path := range invalidAll {
		f.addEmptyFile(path)
	}
	for _, path := range invalidWindows {
		f.addEmptyFile(path)
	}
	f.addFile("safe.txt", []byte("safe content"))
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}

	wantSkipped := int64(len(invalidAll))
	wantRestored := int64(1)
	if runtime.GOOS == "windows" {
		wantSkipped += int64(len(invalidWindows))
	} else {
		wantRestored += int64(len(invalidWindows))
	}
	if report.Restored != wantRestored {
		t.Errorf("Restored = %d，期望 %d", report.Restored, wantRestored)
	}
	if report.Skipped != wantSkipped {
		t.Errorf("Skipped = %d，期望 %d", report.Skipped, wantSkipped)
	}
	if len(report.Errors) != 0 {
		t.Errorf("Errors = %v，期望为空", report.Errors)
	}
	for _, path := range invalidAll {
		// %q 会把反斜杠转义，比较转义后的形式。
		if !restoreWarningContains(report.Warnings, strings.ReplaceAll(path, `\`, `\\`)) {
			t.Errorf("Warnings 未包含非法路径 %q: %v", path, report.Warnings)
		}
	}
	restoreCheckFile(t, f.restoreDir, "safe.txt", []byte("safe content"))

	// 目标目录之外不能出现任何文件。
	restoreCheckAbsent(t, filepath.Join(f.baseDir, "evil.txt"))
	restoreCheckAbsent(t, filepath.Join(filepath.Dir(f.baseDir), "evil.txt"))
	restoreCheckAbsent(t, filepath.Join(f.baseDir, "escape.txt"))
	restoreCheckAbsent(t, filepath.Join(f.baseDir, "abs.txt"))
	if runtime.GOOS == "windows" {
		for _, path := range invalidWindows {
			// Windows 保留名/非法字符本身无法被 Lstat，任何错误都说明没有恢复。
			restoreCheckNoFile(t, filepath.Join(f.restoreDir, path))
		}
	}
	restoreAssertNoTmp(t, f.restoreDir)
}

// TestRestoreCaseConflict Windows 目标上 A.txt/a.txt 只保留首个；Linux 两个
// 文件都合法。
func TestRestoreCaseConflict(t *testing.T) {
	f := restoreNewFixture(t)
	f.addFile("A.txt", []byte("upper"))
	f.addFile("a.txt", []byte("lower"))
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}

	if runtime.GOOS == "windows" {
		if report.Restored != 1 || report.Skipped != 1 {
			t.Errorf("Restored = %d, Skipped = %d，期望 1 / 1", report.Restored, report.Skipped)
		}
		if !restoreWarningContains(report.Warnings, "大小写") {
			t.Errorf("Warnings = %v，期望包含大小写冲突说明", report.Warnings)
		}
		restoreCheckFile(t, f.restoreDir, "A.txt", []byte("upper"))
		return
	}

	if report.Restored != 2 || report.Skipped != 0 {
		t.Errorf("Restored = %d, Skipped = %d，期望 2 / 0", report.Restored, report.Skipped)
	}
	restoreCheckFile(t, f.restoreDir, "A.txt", []byte("upper"))
	restoreCheckFile(t, f.restoreDir, "a.txt", []byte("lower"))
}

// TestRestoreCaseConflictAncestor 祖先目录大小写冲突：Windows 上 dir/b.txt
// 不能静默写进 Dir；Linux 上 Dir 与 dir 是两个合法目录。
func TestRestoreCaseConflictAncestor(t *testing.T) {
	f := restoreNewFixture(t)
	f.addDir("Dir")
	f.addFile("Dir/a.txt", []byte("upper"))
	f.addDir("dir")
	f.addFile("dir/b.txt", []byte("lower"))
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}

	if runtime.GOOS != "windows" {
		if report.Restored != 2 || report.Skipped != 0 {
			t.Errorf("Restored = %d, Skipped = %d，期望 2 / 0", report.Restored, report.Skipped)
		}
		restoreCheckFile(t, f.restoreDir, "Dir/a.txt", []byte("upper"))
		restoreCheckFile(t, f.restoreDir, "dir/b.txt", []byte("lower"))
		return
	}

	// dir 目录条目与 dir/b.txt 都因祖先 Dir 的大小写冲突被跳过。
	if report.Restored != 1 || report.Skipped != 2 {
		t.Errorf("Restored = %d, Skipped = %d，期望 1 / 2", report.Restored, report.Skipped)
	}
	if !restoreWarningContains(report.Warnings, "大小写") {
		t.Errorf("Warnings = %v，期望包含大小写冲突说明", report.Warnings)
	}
	restoreCheckFile(t, f.restoreDir, "Dir/a.txt", []byte("upper"))
	if _, statErr := os.Stat(filepath.Join(f.restoreDir, "Dir", "b.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("dir/b.txt 不应写进 Dir，stat 错误 = %v", statErr)
	}
}

// TestRestoreCorruptBlock 篡改 dblock 条目内容后该文件失败，其他文件继续。
func TestRestoreCorruptBlock(t *testing.T) {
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
	volumePath := volume.Path(f.volumeDir, volumeRecord.Name)
	// 同长度替换，zip CRC 仍然有效，只有 SHA256 校验能发现损坏。
	restoreRewriteZipEntry(t, volumePath, badHash, []byte("BAD CONTENT"))

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(ctx, Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Restored != 1 {
		t.Errorf("Restored = %d，期望 1（仅好文件）", report.Restored)
	}
	if len(report.Errors) == 0 {
		t.Errorf("期望有块校验错误")
	}
	if !restoreWarningContains(report.Errors, "校验失败") {
		t.Errorf("Errors = %v，期望包含校验失败", report.Errors)
	}
	restoreCheckFile(t, f.restoreDir, "ok.txt", okData)
	restoreCheckAbsent(t, filepath.Join(f.restoreDir, "bad.txt"))
	restoreAssertNoTmp(t, f.restoreDir)
}

// TestRestoreFullHashMismatch blockset.full_hash 与内容不一致时该文件失败，
// 其他文件继续恢复。
func TestRestoreFullHashMismatch(t *testing.T) {
	f := restoreNewFixture(t)
	okData := []byte("good content")
	f.addFile("ok.txt", okData)
	f.addFileBadFullHash("bad-full.txt", []byte("content with wrong full hash"))
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Restored != 1 {
		t.Errorf("Restored = %d，期望 1", report.Restored)
	}
	if len(report.Errors) != 1 || !restoreWarningContains(report.Errors, "文件内容校验失败") {
		t.Errorf("Errors = %v，期望包含文件内容校验失败", report.Errors)
	}
	restoreCheckFile(t, f.restoreDir, "ok.txt", okData)
	restoreCheckAbsent(t, filepath.Join(f.restoreDir, "bad-full.txt"))
	restoreAssertNoTmp(t, f.restoreDir)
}

// TestRestoreCancel 已取消的 ctx 与块读取中途取消都返回 context.Canceled，
// 且不留下临时文件。
func TestRestoreCancel(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture

	t.Run("预先取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: filepath.Join(f.baseDir, "cancel-early")})
		if _, err := engine.Restore(ctx, Request{}, f.task); !errors.Is(err, context.Canceled) {
			t.Fatalf("错误 = %v，期望 context.Canceled", err)
		}
	})

	t.Run("块读取中取消", func(t *testing.T) {
		dir := filepath.Join(f.baseDir, "cancel-blocks")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		restoreBlockHook = func() {
			cancel()
			restoreBlockHook = nil
		}
		defer func() { restoreBlockHook = nil }()

		engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: dir})
		report, err := engine.Restore(ctx, Request{Paths: []string{"big.bin"}}, f.task)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("错误 = %v，期望 context.Canceled", err)
		}
		if report.Restored != 0 {
			t.Errorf("Restored = %d，期望 0", report.Restored)
		}
		if len(report.Errors) != 0 {
			t.Errorf("取消不应记为文件错误: %v", report.Errors)
		}
		restoreCheckAbsent(t, filepath.Join(dir, "big.bin"))
		restoreAssertNoTmp(t, dir)
	})
}

// TestRestoreLongPath 恢复总长度超过 260 字符的路径（Windows 历史限制）。
func TestRestoreLongPath(t *testing.T) {
	f := restoreNewFixture(t)
	segment := strings.Repeat("d", 60)
	file := strings.Repeat("f", 60) + ".txt"
	rel := strings.Join([]string{segment, segment, segment, segment, file}, "/")
	if len(rel) <= 260 {
		t.Fatalf("测试路径长度 %d 不足以覆盖长路径场景", len(rel))
	}
	data := []byte("long path content")
	f.addFile(rel, data)
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("长路径恢复失败: %v", err)
	}
	if report.Restored != 1 {
		t.Errorf("Restored = %d，期望 1", report.Restored)
	}
	restoreCheckFile(t, f.restoreDir, rel, data)
}

// TestRestoreMissingBlockset 大小非 0 但 blockset_id 为空时该文件失败，
// 不创建空文件，也不计入 Restored/Bytes；其他文件继续恢复。
func TestRestoreMissingBlockset(t *testing.T) {
	f := restoreNewFixture(t)
	okData := []byte("good content")
	f.addFile("ok.txt", okData)
	f.addFileNoBlockset("anomaly.txt", []byte("not stored"))
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Restored != 1 || report.Bytes != int64(len(okData)) {
		t.Errorf("Restored = %d, Bytes = %d，期望 1 / %d", report.Restored, report.Bytes, len(okData))
	}
	if len(report.Errors) != 1 || !restoreWarningContains(report.Errors, "缺少块序列") {
		t.Errorf("Errors = %v，期望包含缺少块序列", report.Errors)
	}
	if _, statErr := os.Stat(filepath.Join(f.restoreDir, "anomaly.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("缺少块序列的文件不应创建，stat 错误 = %v", statErr)
	}
	restoreCheckFile(t, f.restoreDir, "ok.txt", okData)
}

// TestRestoreNonEmptyFileEmptyBlockset 大小非 0 但 blockset 长度为 0 时该文件
// 失败，不创建空文件，也不计入 Restored/Bytes；其他文件继续恢复。
func TestRestoreNonEmptyFileEmptyBlockset(t *testing.T) {
	f := restoreNewFixture(t)
	okData := []byte("good content")
	f.addFile("ok.txt", okData)
	f.addFileEmptyBlockset("bad.txt", []byte("data without blocks"))
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Restored != 1 || report.Bytes != int64(len(okData)) {
		t.Errorf("Restored = %d, Bytes = %d，期望 1 / %d", report.Restored, report.Bytes, len(okData))
	}
	if len(report.Errors) != 1 || !restoreWarningContains(report.Errors, "块序列") ||
		!restoreWarningContains(report.Errors, "长度为 0") {
		t.Errorf("Errors = %v，期望包含空块序列错误", report.Errors)
	}
	restoreCheckFile(t, f.restoreDir, "ok.txt", okData)
	restoreCheckAbsent(t, filepath.Join(f.restoreDir, "bad.txt"))
	restoreAssertNoTmp(t, f.restoreDir)
}

// TestRestoreEmptyFileFullHashMismatch 空文件的 blockset.full_hash 与空内容
// SHA256 不一致时记为错误，不生成该文件。
func TestRestoreEmptyFileFullHashMismatch(t *testing.T) {
	f := restoreNewFixture(t)
	okData := []byte("good content")
	f.addFile("ok.txt", okData)
	f.addFileBadFullHash("empty-bad.txt", nil)
	f.build()

	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	report, err := engine.Restore(context.Background(), Request{}, f.task)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if report.Restored != 1 {
		t.Errorf("Restored = %d，期望 1", report.Restored)
	}
	if len(report.Errors) != 1 || !restoreWarningContains(report.Errors, "文件内容校验失败") {
		t.Errorf("Errors = %v，期望包含文件内容校验失败", report.Errors)
	}
	restoreCheckFile(t, f.restoreDir, "ok.txt", okData)
	restoreCheckAbsent(t, filepath.Join(f.restoreDir, "empty-bad.txt"))
	restoreAssertNoTmp(t, f.restoreDir)
}

// TestRestorePreflightErrors 覆盖参数校验、索引库/备份目录缺失与版本不存在。
func TestRestorePreflightErrors(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture
	ctx := context.Background()

	otherTask := f.task
	otherTask.ID = "other"
	fullTask := f.task
	fullTask.Type = config.TaskTypeFull
	missingVolumeTask := f.task
	missingVolumeTask.TargetPath = filepath.Join(f.baseDir, "missing-volumes")

	target := filepath.Join(f.baseDir, "preflight")
	cases := []struct {
		name string
		opts Options
		task config.Task
		req  Request
		want string
	}{
		{
			name: "空索引目录",
			opts: Options{TaskID: f.task.ID, TargetDir: target},
			task: f.task, want: "索引目录不能为空",
		},
		{
			name: "空任务ID",
			opts: Options{IndexDir: f.indexDir, TargetDir: target},
			task: f.task, want: "任务 ID 不能为空",
		},
		{
			name: "空目标目录",
			opts: Options{IndexDir: f.indexDir, TaskID: f.task.ID},
			task: f.task, want: "恢复目标目录不能为空",
		},
		{
			name: "非法冲突策略",
			opts: Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: target, Conflict: "replace"},
			task: f.task, want: "冲突策略",
		},
		{
			name: "任务ID不一致",
			opts: Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: target},
			task: otherTask, want: "任务 ID 不一致",
		},
		{
			name: "任务类型不符",
			opts: Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: target},
			task: fullTask, want: "增量恢复只支持",
		},
		{
			name: "索引库不存在",
			opts: Options{IndexDir: filepath.Join(f.baseDir, "noindex"), TaskID: f.task.ID, TargetDir: target},
			task: f.task, want: "索引库不存在",
		},
		{
			name: "备份目标不存在",
			opts: Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: target},
			task: missingVolumeTask, want: "备份目标目录不存在",
		},
		{
			name: "版本不存在",
			opts: Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: target},
			task: f.task, req: Request{VersionID: 9999}, want: "版本 9999 不存在",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.opts).Restore(ctx, tc.req, tc.task)
			if err == nil {
				t.Fatalf("期望错误包含 %q，实际为 nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误 %q 不包含 %q", err.Error(), tc.want)
			}
		})
	}
}

// TestRestoreNoVersions 没有版本时返回明确的中文错误。
func TestRestoreNoVersions(t *testing.T) {
	f := restoreNewFixture(t)
	engine := New(Options{IndexDir: f.indexDir, TaskID: f.task.ID, TargetDir: f.restoreDir})
	_, err := engine.Restore(context.Background(), Request{}, f.task)
	if err == nil || !strings.Contains(err.Error(), "没有可恢复的版本") {
		t.Fatalf("错误 = %v，期望提示没有可恢复的版本", err)
	}
}

// restoreReadLog 读取日志目录中唯一文件的内容。
func restoreReadLog(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取日志目录失败: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("日志目录包含 %d 个文件，期望 1", len(entries))
	}
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("读取日志文件失败: %v", err)
	}
	return string(data)
}

// TestRestoreReportCapsWarningsAndErrors 警告/错误超过上限后只累计计数，
// 报告末尾追加一条汇总提示。
func TestRestoreReportCapsWarningsAndErrors(t *testing.T) {
	run := &restoreRun{report: Report{Warnings: []string{}, Errors: []string{}}}
	for i := 0; i < maxReportItems+7; i++ {
		run.warnf("警告 %d", i)
		run.errorf("错误 %d", i)
	}
	run.flushSuppressed()

	if len(run.report.Warnings) != maxReportItems+1 {
		t.Fatalf("Warnings 条数 = %d，期望 %d", len(run.report.Warnings), maxReportItems+1)
	}
	if got := run.report.Warnings[maxReportItems]; !strings.Contains(got, "7 条警告") {
		t.Errorf("Warnings 汇总 = %q，期望包含 7 条警告", got)
	}
	if len(run.report.Errors) != maxReportItems+1 {
		t.Fatalf("Errors 条数 = %d，期望 %d", len(run.report.Errors), maxReportItems+1)
	}
	if got := run.report.Errors[maxReportItems]; !strings.Contains(got, "7 条错误") {
		t.Errorf("Errors 汇总 = %q，期望包含 7 条错误", got)
	}
}
