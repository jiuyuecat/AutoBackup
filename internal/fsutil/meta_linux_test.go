//go:build linux

package fsutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestStatLinuxOwnership(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file.txt")
	writeTestFile(t, file, "x")
	if err := os.Chmod(file, 0o640); err != nil {
		t.Fatalf("Chmod 失败: %v", err)
	}

	meta, err := Stat(file)
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if meta.Mode != 0o640 {
		t.Fatalf("Mode = %04o, want 0640", meta.Mode)
	}
	if meta.UID != uint32(os.Getuid()) {
		t.Fatalf("UID = %d, want %d", meta.UID, os.Getuid())
	}
	if meta.GID != uint32(os.Getgid()) {
		t.Fatalf("GID = %d, want %d", meta.GID, os.Getgid())
	}
}

func TestIsSpecialLinux(t *testing.T) {
	dir := t.TempDir()

	regular := filepath.Join(dir, "regular.txt")
	writeTestFile(t, regular, "x")
	special, err := IsSpecial(regular)
	if err != nil {
		t.Fatalf("IsSpecial(%q) 失败: %v", regular, err)
	}
	if special {
		t.Fatalf("普通文件被误判为特殊文件")
	}

	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	special, err = IsSpecial(sub)
	if err != nil {
		t.Fatalf("IsSpecial(%q) 失败: %v", sub, err)
	}
	if special {
		t.Fatalf("普通目录被误判为特殊文件")
	}

	fifo := filepath.Join(dir, "pipe")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("创建 FIFO 失败: %v", err)
	}
	special, err = IsSpecial(fifo)
	if err != nil {
		t.Fatalf("IsSpecial(%q) 失败: %v", fifo, err)
	}
	if !special {
		t.Fatalf("FIFO 未被识别为特殊文件")
	}

	link := filepath.Join(dir, "pipe-link")
	if err := os.Symlink("pipe", link); err != nil {
		t.Fatalf("创建符号链接失败: %v", err)
	}
	special, err = IsSpecial(link)
	if err != nil {
		t.Fatalf("IsSpecial(%q) 失败: %v", link, err)
	}
	if special {
		t.Fatalf("指向 FIFO 的符号链接不应被当作特殊文件（lstat 语义）")
	}
}

func TestApplyMetaSymlinkSkipped(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	writeTestFile(t, target, "x")
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatalf("Chmod 失败: %v", err)
	}
	targetTime := time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(target, targetTime, targetTime); err != nil {
		t.Fatalf("Chtimes 失败: %v", err)
	}

	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink("target.txt", link); err != nil {
		t.Fatalf("创建符号链接失败: %v", err)
	}

	warns := ApplyMeta(link, Meta{
		Type:    "symlink",
		Mode:    0o444,
		MtimeNS: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano(),
	})
	if len(warns) != 0 {
		t.Fatalf("ApplyMeta(符号链接) 返回告警: %v", warns)
	}

	fi, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("Lstat 目标失败: %v", err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("符号链接的 ApplyMeta 不应修改目标权限, got %04o", fi.Mode().Perm())
	}
	got, err := Stat(target)
	if err != nil {
		t.Fatalf("Stat 目标失败: %v", err)
	}
	assertMtimeClose(t, got.MtimeNS, targetTime.UnixNano())
}

func TestApplyMetaNonRootOwnerWarning(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("当前为 root，跳过非 root 属主告警测试")
	}

	file := filepath.Join(t.TempDir(), "owned.txt")
	writeTestFile(t, file, "x")
	wantTime := time.Date(2022, 7, 8, 9, 10, 11, 0, time.UTC)

	warns := ApplyMeta(file, Meta{
		Type:    "file",
		MtimeNS: wantTime.UnixNano(),
		Mode:    0o640,
		UID:     12345,
		GID:     12345,
	})
	if len(warns) == 0 {
		t.Fatal("非 root 恢复属主应返回告警")
	}
	if !strings.Contains(warns[0].Error(), "权限不足") {
		t.Fatalf("告警内容不含权限原因: %v", warns[0])
	}

	meta, err := Stat(file)
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if meta.Mode != 0o640 {
		t.Fatalf("属主恢复失败不应影响 mode, got %04o", meta.Mode)
	}
	assertMtimeClose(t, meta.MtimeNS, wantTime.UnixNano())
}

// TestApplyMetaWithSourceZeroOwner Linux 源的 0/0 是真实 root:root，非 root
// 恢复必须告警；Windows 源或来源未知时维持跳过。
func TestApplyMetaWithSourceZeroOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 运行时可以恢复属主，跳过非 root 告警测试")
	}

	file := filepath.Join(t.TempDir(), "zero.txt")
	writeTestFile(t, file, "x")
	zero := Meta{Type: "file", Mode: 0o640, UID: 0, GID: 0}

	hasOwnerWarning := func(warns []error) bool {
		for _, warn := range warns {
			if strings.Contains(warn.Error(), "属主未恢复") {
				return true
			}
		}
		return false
	}

	if warns := ApplyMetaWithSource(file, zero, "linux"); !hasOwnerWarning(warns) {
		t.Fatalf("Linux 源 0/0 非 root 恢复应告警，warns = %v", warns)
	}
	if warns := ApplyMetaWithSource(file, zero, "windows"); hasOwnerWarning(warns) {
		t.Fatalf("Windows 源不应告警，warns = %v", warns)
	}
	if warns := ApplyMeta(file, zero); hasOwnerWarning(warns) {
		t.Fatalf("来源未知应保持跳过，warns = %v", warns)
	}
}

func TestApplyMetaRootChown(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("非 root，跳过 chown 测试")
	}

	file := filepath.Join(t.TempDir(), "root-owned.txt")
	writeTestFile(t, file, "x")

	warns := ApplyMeta(file, Meta{Type: "file", Mode: 0o600, UID: 12345, GID: 12345})
	if len(warns) != 0 {
		t.Fatalf("root 下 ApplyMeta 返回告警: %v", warns)
	}

	meta, err := Stat(file)
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if meta.UID != 12345 || meta.GID != 12345 {
		t.Fatalf("属主 = %d/%d, want 12345/12345", meta.UID, meta.GID)
	}
}

func TestUnixFileModeSpecialBits(t *testing.T) {
	fm := unixFileMode(0o4755)
	if fm&os.ModeSetuid == 0 || fm.Perm() != 0o755 {
		t.Fatalf("unixFileMode(04755) = %v, 缺少 setuid 或权限位", fm)
	}

	fm = unixFileMode(0o1777)
	if fm&os.ModeSticky == 0 || fm.Perm() != 0o777 {
		t.Fatalf("unixFileMode(01777) = %v, 缺少 sticky 或权限位", fm)
	}

	fm = unixFileMode(0o2750)
	if fm&os.ModeSetgid == 0 || fm.Perm() != 0o750 {
		t.Fatalf("unixFileMode(02750) = %v, 缺少 setgid 或权限位", fm)
	}
}
