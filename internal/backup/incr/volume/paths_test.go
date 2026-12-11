package volume

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPathLayout(t *testing.T) {
	target := t.TempDir()
	cases := []struct {
		name string
		want string
	}{
		{"task_b0123456789abcdef0123456789abcdef.dblock.zip", filepath.Join(target, "dblock")},
		{"task_i0123456789abcdef0123456789abcdef.dindex.zip", filepath.Join(target, "dindex")},
		{"task_20260101_010101.dlist.zip", target},
		{"other.txt", target},
	}
	for _, tc := range cases {
		if got := filepath.Dir(Path(target, tc.name)); got != tc.want {
			t.Errorf("Path(%s) 目录 = %s，期望 %s", tc.name, got, tc.want)
		}
	}
}

func TestScanLayout(t *testing.T) {
	target := t.TempDir()
	if err := EnsureLayout(target); err != nil {
		t.Fatalf("EnsureLayout 失败: %v", err)
	}
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("写入 %s 失败: %v", path, err)
		}
	}
	write(filepath.Join(target, "task_20260101_010101.dlist.zip"))
	write(filepath.Join(target, "dblock", "task_b0123456789abcdef0123456789abcdef.dblock.zip"))
	write(filepath.Join(target, "dindex", "task_i0123456789abcdef0123456789abcdef.dindex.zip"))
	write(filepath.Join(target, "notes.txt"))
	write(filepath.Join(target, "dblock", "ignore.bin"))
	// 放错子目录的卷不是正式卷：dblock 出现在根目录、dlist 出现在 dblock/。
	write(filepath.Join(target, "task_b00000000000000000000000000000000.dblock.zip"))
	write(filepath.Join(target, "dblock", "task_20260101_010102.dlist.zip"))

	files, err := ScanLayout(target)
	if err != nil {
		t.Fatalf("ScanLayout 失败: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("扫描到 %d 个卷，期望 3: %+v", len(files), files)
	}
	want := []string{
		"dblock/task_b0123456789abcdef0123456789abcdef.dblock.zip",
		"dindex/task_i0123456789abcdef0123456789abcdef.dindex.zip",
		"task_20260101_010101.dlist.zip",
	}
	for i, item := range files {
		if item.Rel != want[i] {
			t.Errorf("第 %d 个 Rel = %q，期望 %q", i, item.Rel, want[i])
		}
	}
}

func TestScanFiles(t *testing.T) {
	target := t.TempDir()
	if err := EnsureLayout(target); err != nil {
		t.Fatalf("EnsureLayout 失败: %v", err)
	}
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("创建目录失败: %v", err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("写入 %s 失败: %v", path, err)
		}
	}
	write(filepath.Join(target, "task_20260101_010101.dlist.zip"))
	write(filepath.Join(target, "stray.txt"))
	write(filepath.Join(target, "dblock", "task_b0123456789abcdef0123456789abcdef.dblock.zip"))
	write(filepath.Join(target, "dblock", "ignore.bin"))
	write(filepath.Join(target, "dindex", "other-i00000000000000000000000000000000.dindex.zip"))
	// tmp 内部文件、子目录本身都不在结果中。
	write(filepath.Join(TempDir(target), "task_dblock.tmp-1"))
	if err := os.Mkdir(filepath.Join(target, "orphan-20260101_010101"), 0o755); err != nil {
		t.Fatalf("创建隔离目录失败: %v", err)
	}

	files, err := ScanFiles(target)
	if err != nil {
		t.Fatalf("ScanFiles 失败: %v", err)
	}
	want := []string{
		"dblock/ignore.bin",
		"dblock/task_b0123456789abcdef0123456789abcdef.dblock.zip",
		"dindex/other-i00000000000000000000000000000000.dindex.zip",
		"stray.txt",
		"task_20260101_010101.dlist.zip",
	}
	got := make([]string, 0, len(files))
	for _, file := range files {
		got = append(got, file.Rel)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ScanFiles = %v，期望 %v", got, want)
	}
	for _, file := range files {
		if file.Name == "" || file.Size != 1 {
			t.Errorf("DiskFile 字段不完整: %+v", file)
		}
	}
}

func TestScanFilesSkipsSymlink(t *testing.T) {
	target := t.TempDir()
	if err := EnsureLayout(target); err != nil {
		t.Fatalf("EnsureLayout 失败: %v", err)
	}
	realPath := filepath.Join(target, "real.dlist.zip")
	if err := os.WriteFile(realPath, []byte("x"), 0o644); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	linkPath := filepath.Join(target, "link.dlist.zip")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Skipf("当前环境不支持符号链接: %v", err)
	}

	files, err := ScanFiles(target)
	if err != nil {
		t.Fatalf("ScanFiles 失败: %v", err)
	}
	for _, file := range files {
		if file.Name == "link.dlist.zip" {
			t.Fatalf("符号链接不应出现在结果中: %+v", files)
		}
	}
}

func TestEnsureLayoutIdempotent(t *testing.T) {
	target := t.TempDir()
	for i := 0; i < 3; i++ {
		if err := EnsureLayout(target); err != nil {
			t.Fatalf("第 %d 次 EnsureLayout 失败: %v", i+1, err)
		}
	}
	for _, dir := range []string{DirBlocks, DirIndexes} {
		info, err := os.Stat(filepath.Join(target, dir))
		if err != nil {
			t.Fatalf("布局目录 %s 不存在: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s 不是目录", dir)
		}
	}
}

func TestScanLayoutMissingDirs(t *testing.T) {
	files, err := ScanLayout(t.TempDir())
	if err != nil {
		t.Fatalf("ScanLayout 失败: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("空目录应返回 0 个卷: %+v", files)
	}
}

func TestTempDirHelpers(t *testing.T) {
	target := t.TempDir()
	if got, want := TempDir(target), filepath.Join(target, "tmp"); got != want {
		t.Fatalf("TempDir = %q，期望 %q", got, want)
	}

	// 目录不存在时静默忽略。
	RemoveEmptyTempDir(target)

	if err := os.MkdirAll(TempDir(target), 0o755); err != nil {
		t.Fatalf("创建 tmp 失败: %v", err)
	}
	RemoveEmptyTempDir(target)
	if _, err := os.Stat(TempDir(target)); !os.IsNotExist(err) {
		t.Fatalf("空 tmp 应删除，stat 错误 = %v", err)
	}

	// 非空目录保留。
	if err := os.MkdirAll(TempDir(target), 0o755); err != nil {
		t.Fatalf("创建 tmp 失败: %v", err)
	}
	keep := filepath.Join(TempDir(target), "keep.tmp")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatalf("写入保留文件失败: %v", err)
	}
	RemoveEmptyTempDir(target)
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("非空 tmp 应保留: %v", err)
	}

	// 同名普通文件不是目录，不能删除。
	fileTarget := t.TempDir()
	tmpFile := filepath.Join(fileTarget, DirTemp)
	if err := os.WriteFile(tmpFile, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatalf("写入同名文件失败: %v", err)
	}
	RemoveEmptyTempDir(fileTarget)
	if got, err := os.ReadFile(tmpFile); err != nil || string(got) != "not-a-dir" {
		t.Fatalf("tmp 普通文件不应被删除: %q, %v", got, err)
	}
}

func TestMigrateLegacyTempDirRenamesPending(t *testing.T) {
	target := t.TempDir()
	legacy := filepath.Join(target, LegacyDirTemp)
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatalf("创建旧临时目录失败: %v", err)
	}
	pending := filepath.Join(legacy, "task01.pending.json")
	if err := os.WriteFile(pending, []byte(`{"task_id":"task01","volumes":[]}`), 0o644); err != nil {
		t.Fatalf("写入 pending 清单失败: %v", err)
	}
	stale := filepath.Join(legacy, "task01_dblock.tmp-1")
	if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
		t.Fatalf("写入残留文件失败: %v", err)
	}

	MigrateLegacyTempDir(target)

	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("旧 .tmp 应迁移后消失，stat 错误 = %v", err)
	}
	migrated := filepath.Join(TempDir(target), "task01.pending.json")
	if _, err := os.Stat(migrated); err != nil {
		t.Fatalf("pending 清单应迁移到 tmp: %v", err)
	}
	if _, err := os.Stat(filepath.Join(TempDir(target), "task01_dblock.tmp-1")); err != nil {
		t.Fatalf("残留文件应迁移到 tmp: %v", err)
	}
}

func TestMigrateLegacyTempDirRemovesEmptyLegacy(t *testing.T) {
	target := t.TempDir()
	if err := os.MkdirAll(filepath.Join(target, LegacyDirTemp), 0o755); err != nil {
		t.Fatalf("创建旧临时目录失败: %v", err)
	}
	if err := os.MkdirAll(TempDir(target), 0o755); err != nil {
		t.Fatalf("创建新临时目录失败: %v", err)
	}

	MigrateLegacyTempDir(target)

	if _, err := os.Stat(filepath.Join(target, LegacyDirTemp)); !os.IsNotExist(err) {
		t.Fatalf("空旧 .tmp 应删除，stat 错误 = %v", err)
	}
	if info, err := os.Stat(TempDir(target)); err != nil || !info.IsDir() {
		t.Fatalf("新 tmp 应保留: %v", err)
	}
}

func TestMigrateLegacyTempDirKeepsNonEmptyLegacy(t *testing.T) {
	target := t.TempDir()
	legacy := filepath.Join(target, LegacyDirTemp)
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatalf("创建旧临时目录失败: %v", err)
	}
	if err := os.MkdirAll(TempDir(target), 0o755); err != nil {
		t.Fatalf("创建新临时目录失败: %v", err)
	}
	keep := filepath.Join(legacy, "other.pending.json")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatalf("写入旧目录文件失败: %v", err)
	}

	MigrateLegacyTempDir(target)

	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("非空旧 .tmp 不应删除: %v", err)
	}
	if info, err := os.Stat(TempDir(target)); err != nil || !info.IsDir() {
		t.Fatalf("新 tmp 应保留: %v", err)
	}
}
