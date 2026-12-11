package full

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSymlinkFileFollowed(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	outside := t.TempDir()

	writeTestFile(t, filepath.Join(src, "root.txt"), "root content")
	target := filepath.Join(outside, "target.txt")
	writeTestFile(t, target, "followed content")

	if err := os.Symlink(target, filepath.Join(src, "link.txt")); err != nil {
		t.Skipf("当前环境不允许创建文件符号链接: %v", err)
	}
	if err := os.Symlink("root.txt", filepath.Join(src, "link-rel.txt")); err != nil {
		t.Skipf("当前环境不允许创建相对符号链接: %v", err)
	}

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	entries := readZip(t, result.OutputPath)
	assertEntryNames(t, entries, []string{"root.txt", "link.txt", "link-rel.txt"})
	if string(entries["link.txt"].data) != "followed content" {
		t.Fatalf("link.txt 内容 = %q, want 跟随目标内容", string(entries["link.txt"].data))
	}
	if string(entries["link-rel.txt"].data) != "root content" {
		t.Fatalf("link-rel.txt 内容 = %q, want root content", string(entries["link-rel.txt"].data))
	}
}

// TestSymlinkDuplicateDirectoryVisitedOnce 验证两个符号链接指向同一真实
// 目录时，visited 文件 ID 会阻止第二次重复遍历。
func TestSymlinkDuplicateDirectoryVisitedOnce(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "inside.txt"), "inside")

	if err := os.Symlink(outside, filepath.Join(src, "link1")); err != nil {
		t.Skipf("当前环境不允许创建目录符号链接: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(src, "link2")); err != nil {
		t.Skipf("当前环境不允许创建目录符号链接: %v", err)
	}

	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if result.Files != 1 {
		t.Fatalf("重复目录应只遍历一次，Files = %d", result.Files)
	}
	entries := readZip(t, result.OutputPath)
	if _, ok := entries["link1/inside.txt"]; !ok {
		t.Fatalf("应保留首次遍历内容: %v", sortedNames(entries))
	}
	if _, ok := entries["link2/inside.txt"]; ok {
		t.Fatalf("重复目录不应再次写入: %v", sortedNames(entries))
	}
}

func TestSymlinkDirectoryLoop(t *testing.T) {
	src := t.TempDir()
	tgt := t.TempDir()

	a := filepath.Join(src, "a")
	b := filepath.Join(src, "b")
	if err := os.Mkdir(a, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.Mkdir(b, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	writeTestFile(t, filepath.Join(a, "one.txt"), "one")
	writeTestFile(t, filepath.Join(b, "two.txt"), "two")

	if err := os.Symlink(b, filepath.Join(a, "to-b")); err != nil {
		t.Skipf("当前环境不允许创建目录符号链接: %v", err)
	}
	if err := os.Symlink(a, filepath.Join(b, "to-a")); err != nil {
		t.Skipf("当前环境不允许创建目录符号链接: %v", err)
	}
	if err := os.Symlink(src, filepath.Join(src, "self")); err != nil {
		t.Skipf("当前环境不允许创建目录符号链接: %v", err)
	}

	// 测试不设超时断言：若循环防护失效，Run 会无限递归/挂起，由 go test 超时暴露。
	result, err := newTestEngine().Run(context.Background(), testTask(src, tgt))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if result.Files == 0 {
		t.Fatal("目录循环场景仍应备份到普通文件")
	}
	entries := readZip(t, result.OutputPath)
	if len(entries) == 0 {
		t.Fatal("目录循环场景生成了空 zip")
	}
}
