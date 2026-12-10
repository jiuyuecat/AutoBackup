package rebuild

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"autobackup/internal/backup/incr/volume"
)

func TestCollectNamesStrictAndSequence(t *testing.T) {
	dir := t.TempDir()
	const task = "task"

	validBlock := task + "_b0123456789abcdef0123456789abcdef.dblock.zip"
	validIndex := task + "_i0123456789abcdef0123456789abcdef.dindex.zip"
	list := task + "_20261208_030405.dlist.zip"
	listSeq := task + "_20261208_030405_2.dlist.zip"

	write := func(name string) {
		t.Helper()
		path := volume.Path(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("创建卷子目录失败: %v", err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("写入 %s 失败: %v", path, err)
		}
	}
	for _, name := range []string{validBlock, validIndex, list, listSeq} {
		write(name)
	}
	invalidVolumeLike := []string{
		task + "_20261208_030405_0.dlist.zip",
		// 大写 hex：避免与 validBlock 在 Windows 大小写不敏感文件系统上同名。
		task + "_bABCDEF0123456789abcdef0123456789.dblock.zip",
	}
	for _, name := range append(invalidVolumeLike, task+"_notes.txt", "other_20261208_030405.dlist.zip") {
		write(name)
	}

	s := &scanner{ctx: context.Background(), taskID: task, targetDir: dir}
	names, err := s.collectNames()
	if err != nil {
		t.Fatalf("collectNames 失败: %v", err)
	}
	if want := []string{validBlock}; !reflect.DeepEqual(names.dblocks, want) {
		t.Errorf("dblocks = %v，期望 %v", names.dblocks, want)
	}
	if want := []string{validIndex}; !reflect.DeepEqual(names.indexes, want) {
		t.Errorf("indexes = %v，期望 %v", names.indexes, want)
	}
	if want := []string{list, listSeq}; !reflect.DeepEqual(names.dlists, want) {
		t.Errorf("dlists = %v，期望 %v", names.dlists, want)
	}

	// 只有“像本任务卷但命名不严格”的文件产生警告；其他任务与普通文件安静跳过。
	if len(s.warnings) != len(invalidVolumeLike) {
		t.Fatalf("warnings = %v，期望 %d 条", s.warnings, len(invalidVolumeLike))
	}
	for _, name := range invalidVolumeLike {
		found := false
		for _, warning := range s.warnings {
			if strings.Contains(warning, name) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("warnings 缺少对 %s 的告警: %v", name, s.warnings)
		}
	}
}
