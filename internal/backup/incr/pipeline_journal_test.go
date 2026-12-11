package incr

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/backup/incr/volume"
)

// journalRead 读取并解析 pending 清单。
func journalRead(t *testing.T, path string) pendingJournalFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 pending 清单失败: %v", err)
	}
	var journal pendingJournalFile
	if err := json.Unmarshal(data, &journal); err != nil {
		t.Fatalf("解析 pending 清单失败: %v\n内容: %s", err, data)
	}
	return journal
}

// journalAssertNoTemp 断言 tmp 下除清单文件外没有临时文件残留。
func journalAssertNoTemp(t *testing.T, tmpDir, journalName string) {
	t.Helper()
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("读取 tmp 失败: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() == journalName {
			continue
		}
		t.Fatalf("tmp 下存在意外文件 %s，原子写不应留下临时文件", entry.Name())
	}
}

func TestPendingJournalAddRemoveClear(t *testing.T) {
	target := t.TempDir()
	const taskID = "task01"
	journalName := taskID + ".pending.json"
	journalPath := filepath.Join(volume.TempDir(target), journalName)

	var warnings []string
	j := newPendingJournal(target, taskID, func(format string, args ...any) {
		warnings = append(warnings, format)
	})
	if len(warnings) != 0 {
		t.Fatalf("构造 journal 不应产生 warning: %v", warnings)
	}
	if info, err := os.Stat(volume.TempDir(target)); err != nil || !info.IsDir() {
		t.Fatalf("构造 journal 应创建 tmp 目录: %v", err)
	}

	// 乱序添加 + 重复添加：文件内容应排序、去重。
	j.add(taskID + "_b" + strings.Repeat("b", 32) + ".dblock.zip")
	j.add(taskID + "_i" + strings.Repeat("a", 32) + ".dindex.zip")
	j.add(taskID + "_b" + strings.Repeat("b", 32) + ".dblock.zip")

	got := journalRead(t, journalPath)
	if got.TaskID != taskID {
		t.Fatalf("task_id = %q, 期望 %q", got.TaskID, taskID)
	}
	want := []string{
		taskID + "_b" + strings.Repeat("b", 32) + ".dblock.zip",
		taskID + "_i" + strings.Repeat("a", 32) + ".dindex.zip",
	}
	if len(got.Volumes) != len(want) {
		t.Fatalf("volumes = %v, 期望 %v", got.Volumes, want)
	}
	for i := range want {
		if got.Volumes[i] != want[i] {
			t.Fatalf("volumes[%d] = %q, 期望 %q（应按名称排序）", i, got.Volumes[i], want[i])
		}
	}
	journalAssertNoTemp(t, volume.TempDir(target), journalName)

	// 移除一个不存在的名字不改变内容；移除已有名字后只保留剩余项。
	j.remove("no-such-volume")
	j.remove(want[0])
	got = journalRead(t, journalPath)
	if len(got.Volumes) != 1 || got.Volumes[0] != want[1] {
		t.Fatalf("remove 后 volumes = %v, 期望仅 %q", got.Volumes, want[1])
	}
	journalAssertNoTemp(t, volume.TempDir(target), journalName)

	// clear 删除清单文件；重复 clear 是 no-op。
	j.clear()
	if _, err := os.Stat(journalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clear 后清单文件应删除，stat 错误 = %v", err)
	}
	j.clear()
	if len(warnings) != 0 {
		t.Fatalf("正常操作不应产生 warning: %v", warnings)
	}
}

func TestPendingJournalNoopWhenDisabled(t *testing.T) {
	target := t.TempDir()
	j := newPendingJournal("", "task01", func(string, ...any) {})
	j.add("x")
	j.remove("x")
	j.clear()
	j = newPendingJournal(target, "", func(string, ...any) {})
	j.add("x")
	j.clear()

	if _, err := os.Stat(volume.TempDir(target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("taskID 为空时不应创建 tmp，stat 错误 = %v", err)
	}
}

func TestPendingJournalWriteErrorOnlyWarns(t *testing.T) {
	// 目标路径是普通文件：无法创建 tmp，构造时记 warning，后续调用不 panic。
	targetFile := filepath.Join(t.TempDir(), "target-file")
	if err := os.WriteFile(targetFile, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("写入目标文件失败: %v", err)
	}

	var warnings []string
	j := newPendingJournal(targetFile, "task01", func(format string, args ...any) {
		warnings = append(warnings, format)
	})
	if len(warnings) != 1 {
		t.Fatalf("构造失败应记一条 warning，实际 %v", warnings)
	}
	j.add("task01_b" + strings.Repeat("a", 32) + ".dblock.zip")
	j.remove("task01_b" + strings.Repeat("a", 32) + ".dblock.zip")
	j.clear()
	if len(warnings) != 1 {
		t.Fatalf("禁用后的操作不应继续产生 warning: %v", warnings)
	}
}

func TestPipelineRemovesPendingJournalOnSuccess(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("journal")
	h.write("a.txt", []byte("alpha"))

	result := h.mustRun(task)
	if !result.NewVersion {
		t.Fatal("应创建新版本")
	}
	journalPath := filepath.Join(volume.TempDir(h.target), task.ID+".pending.json")
	if _, err := os.Stat(journalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("成功运行后 pending 清单应删除，stat 错误 = %v", err)
	}
}
