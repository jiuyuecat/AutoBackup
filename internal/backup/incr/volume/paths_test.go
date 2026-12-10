package volume

import (
	"os"
	"path/filepath"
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
	if got := RelativePath("task_b0123456789abcdef0123456789abcdef.dblock.zip"); got != "dblock/task_b0123456789abcdef0123456789abcdef.dblock.zip" {
		t.Errorf("RelativePath = %q", got)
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
