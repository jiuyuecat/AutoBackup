package fsutil

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写入测试文件失败 %s: %v", path, err)
	}
}

func assertMtimeClose(t *testing.T, gotNS, wantNS int64) {
	t.Helper()
	diff := gotNS - wantNS
	if diff < 0 {
		diff = -diff
	}
	// 不同文件系统精度不同（FAT 2s、NTFS 100ns、ext4 ns），留 2s 容差。
	if diff > int64(2*time.Second) {
		t.Fatalf("mtime 不一致: got %d, want %d（差 %d ns）", gotNS, wantNS, diff)
	}
}

func TestStatFileDirAndSymlink(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "hello.txt")
	writeTestFile(t, file, "hello")

	wantTime := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := os.Chtimes(file, wantTime, wantTime); err != nil {
		t.Fatalf("设置测试文件时间失败: %v", err)
	}

	meta, err := Stat(file)
	if err != nil {
		t.Fatalf("Stat(%q) 失败: %v", file, err)
	}
	if meta.Type != "file" {
		t.Fatalf("文件 Type = %q, want file", meta.Type)
	}
	if meta.Size != 5 {
		t.Fatalf("文件 Size = %d, want 5", meta.Size)
	}
	assertMtimeClose(t, meta.MtimeNS, wantTime.UnixNano())

	dirMeta, err := Stat(dir)
	if err != nil {
		t.Fatalf("Stat(%q) 失败: %v", dir, err)
	}
	if dirMeta.Type != "dir" {
		t.Fatalf("目录 Type = %q, want dir", dirMeta.Type)
	}

	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink("hello.txt", link); err != nil {
		t.Logf("当前环境不允许创建符号链接，跳过符号链接断言: %v", err)
		return
	}
	linkMeta, err := Stat(link)
	if err != nil {
		t.Fatalf("Stat(%q) 失败: %v", link, err)
	}
	if linkMeta.Type != "symlink" {
		t.Fatalf("符号链接 Type = %q, want symlink", linkMeta.Type)
	}
	if linkMeta.LinkTarget != "hello.txt" {
		t.Fatalf("符号链接 LinkTarget = %q, want hello.txt", linkMeta.LinkTarget)
	}
}

func TestStatMissing(t *testing.T) {
	if _, err := Stat(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("Stat 不存在的路径应返回错误")
	}
}

func TestStatReadOnlyMode(t *testing.T) {
	file := filepath.Join(t.TempDir(), "readonly.txt")
	writeTestFile(t, file, "x")
	t.Cleanup(func() { _ = os.Chmod(file, 0o644) })

	if err := os.Chmod(file, 0o444); err != nil {
		t.Fatalf("设置只读失败: %v", err)
	}
	meta, err := Stat(file)
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if meta.Mode&0o222 != 0 {
		t.Fatalf("只读文件 Mode = %04o, 期望无写权限", meta.Mode)
	}
}

func TestIsValidNameCommon(t *testing.T) {
	valid := []string{"a", "file.txt", "中文名.txt", "sp ace.txt"}
	for _, name := range valid {
		if err := IsValidName(name); err != nil {
			t.Errorf("IsValidName(%q) = %v, want nil", name, err)
		}
	}

	invalid := []string{"", ".", "..", "a/b", "a\x00b"}
	for _, name := range invalid {
		if err := IsValidName(name); err == nil {
			t.Errorf("IsValidName(%q) = nil, want error", name)
		}
	}
}

func TestListRoots(t *testing.T) {
	roots, err := ListRoots()
	if err != nil {
		t.Fatalf("ListRoots 失败: %v", err)
	}
	if len(roots) == 0 {
		t.Fatal("ListRoots 返回空列表")
	}
	for _, root := range roots {
		if root == "" {
			t.Fatalf("ListRoots 返回空字符串: %v", roots)
		}
		if !filepath.IsAbs(root) {
			t.Fatalf("ListRoots 返回非绝对路径 %q", root)
		}
	}
}

func TestLockExclusiveAndRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locks", "test.lock")

	l1, err := NewLock(path)
	if err != nil {
		t.Fatalf("NewLock 失败: %v", err)
	}
	defer l1.Close()
	if err := l1.Lock(); err != nil {
		t.Fatalf("第一次 Lock 失败: %v", err)
	}
	if err := l1.Lock(); err != nil {
		t.Fatalf("同一实例重复 Lock 应幂等, got %v", err)
	}

	l2, err := NewLock(path)
	if err != nil {
		t.Fatalf("第二个 NewLock 失败: %v", err)
	}
	defer l2.Close()
	if err := l2.Lock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("锁被占用时 Lock = %v, want ErrLocked", err)
	}

	if err := l1.Unlock(); err != nil {
		t.Fatalf("Unlock 失败: %v", err)
	}
	if err := l1.Unlock(); err != nil {
		t.Fatalf("重复 Unlock 应幂等, got %v", err)
	}
	if err := l2.Lock(); err != nil {
		t.Fatalf("释放后 Lock 失败: %v", err)
	}
	if err := l2.Unlock(); err != nil {
		t.Fatalf("l2 Unlock 失败: %v", err)
	}

	if err := l2.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	if err := l2.Close(); err != nil {
		t.Fatalf("重复 Close 应幂等, got %v", err)
	}
	if err := l2.Lock(); err == nil {
		t.Fatal("Close 之后 Lock 应返回错误")
	}

	l3, err := NewLock(path)
	if err != nil {
		t.Fatalf("关闭后重新 NewLock 失败: %v", err)
	}
	defer l3.Close()
	if err := l3.Lock(); err != nil {
		t.Fatalf("关闭后重新 Lock 失败: %v", err)
	}
	if err := l3.Unlock(); err != nil {
		t.Fatalf("l3 Unlock 失败: %v", err)
	}
}

func TestAtomicRenameOverwrite(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup.zip.tmp")
	dst := filepath.Join(dir, "backup.zip")
	writeTestFile(t, src, "new content")
	writeTestFile(t, dst, "old content")

	if err := AtomicRename(src, dst); err != nil {
		t.Fatalf("AtomicRename 失败: %v", err)
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("读取目标文件失败: %v", err)
	}
	if string(got) != "new content" {
		t.Fatalf("目标内容 = %q, want %q", got, "new content")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("源文件应已不存在, Stat err = %v", err)
	}

	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("创建子目录失败: %v", err)
	}
	renamed := filepath.Join(dir, "sub2")
	if err := AtomicRename(sub, renamed); err != nil {
		t.Fatalf("目录 AtomicRename 失败: %v", err)
	}
	if fi, err := os.Stat(renamed); err != nil || !fi.IsDir() {
		t.Fatalf("目录改名结果异常: fi=%v err=%v", fi, err)
	}

	if err := AtomicRename(filepath.Join(dir, "missing"), filepath.Join(dir, "x")); err == nil {
		t.Fatal("改名不存在的源应返回错误")
	}
}

func TestSyncDir(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "a.txt"), "a")
	if err := SyncDir(dir); err != nil {
		t.Fatalf("SyncDir 失败: %v", err)
	}
}

func TestApplyMetaMtimeAndReadOnly(t *testing.T) {
	file := filepath.Join(t.TempDir(), "data.bin")
	writeTestFile(t, file, "payload")
	t.Cleanup(func() { _ = os.Chmod(file, 0o644) })

	wantTime := time.Date(2021, 2, 3, 4, 5, 6, 0, time.UTC)
	meta := Meta{
		Type:    "file",
		Size:    7,
		MtimeNS: wantTime.UnixNano(),
		Mode:    0o444,
	}
	if warns := ApplyMeta(file, meta); len(warns) != 0 {
		t.Fatalf("ApplyMeta 返回告警: %v", warns)
	}

	got, err := Stat(file)
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	assertMtimeClose(t, got.MtimeNS, wantTime.UnixNano())
	if got.Mode&0o222 != 0 {
		t.Fatalf("ApplyMeta 后 Mode = %04o, 期望只读", got.Mode)
	}

	meta.Mode = 0o644
	if warns := ApplyMeta(file, meta); len(warns) != 0 {
		t.Fatalf("ApplyMeta 恢复可写返回告警: %v", warns)
	}
	got, err = Stat(file)
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if got.Mode&0o200 == 0 {
		t.Fatalf("ApplyMeta 后 Mode = %04o, 期望可写", got.Mode)
	}
}

func TestApplyMetaMissingPath(t *testing.T) {
	warns := ApplyMeta(filepath.Join(t.TempDir(), "missing"), Meta{Type: "file", Mode: 0o644})
	if len(warns) == 0 {
		t.Fatal("ApplyMeta 对不存在的路径应返回告警")
	}
}

func TestMetaJSONFieldOrder(t *testing.T) {
	b, err := json.Marshal(Meta{
		Type:    "file",
		Size:    5,
		MtimeNS: 123,
		Mode:    0o644,
		Attrs:   32,
		UID:     1,
		GID:     2,
	})
	if err != nil {
		t.Fatalf("Meta JSON 编码失败: %v", err)
	}
	want := `{"type":"file","size":5,"mtime_ns":123,"mode":420,"attrs":32,"uid":1,"gid":2,"link_target":""}`
	if string(b) != want {
		t.Fatalf("Meta JSON = %s\nwant %s", b, want)
	}
}

func TestCaseInsensitiveFSIsStableAndCleansProbe(t *testing.T) {
	dir := t.TempDir()
	first := CaseInsensitiveFS(dir)
	second := CaseInsensitiveFS(dir)
	if first != second {
		t.Fatalf("连续探测结果不一致: %v / %v", first, second)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取探测目录失败: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("探测后目录中残留文件: %v", entries)
	}
}

func TestIsValidNameErrorMessages(t *testing.T) {
	err := IsValidName("..")
	if err == nil || !strings.Contains(err.Error(), "..") {
		t.Fatalf("错误信息应包含原因, got %v", err)
	}
}

func TestCaseSensitivityKeyIncludesDirectory(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first")
	second := filepath.Join(root, "second")
	for _, dir := range []string{first, second} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建目录失败: %v", err)
		}
	}

	key1, ok := caseSensitivityKey(first)
	if !ok || key1 == "" {
		t.Fatalf("首个目录未得到缓存键: %q, ok=%v", key1, ok)
	}
	key2, ok := caseSensitivityKey(second)
	if !ok || key2 == "" {
		t.Fatalf("第二个目录未得到缓存键: %q, ok=%v", key2, ok)
	}
	if key1 == key2 {
		t.Fatalf("不同目录不应共享缓存键: %q", key1)
	}
	again, ok := caseSensitivityKey(first)
	if !ok || again != key1 {
		t.Fatalf("同一目录缓存键不稳定: %q -> %q", key1, again)
	}
}

func TestCaseSensitivityCacheIsBounded(t *testing.T) {
	cache := &caseSensitivityCache{entries: make(map[string]bool, caseSensitivityCacheLimit)}
	for i := 0; i < caseSensitivityCacheLimit*3; i++ {
		cache.store(fmt.Sprintf("key-%d", i), i%2 == 0)
		if got := cache.len(); got > caseSensitivityCacheLimit {
			t.Fatalf("缓存条目数 %d 超过上限 %d", got, caseSensitivityCacheLimit)
		}
	}
	if cache.len() == 0 {
		t.Fatal("缓存清空后应保留最后一次写入的条目")
	}
	// 清空策略下，最近写入的键必须仍可命中。
	if _, ok := cache.load(fmt.Sprintf("key-%d", caseSensitivityCacheLimit*3-1)); !ok {
		t.Fatal("最后一次写入的键应仍在缓存中")
	}
}
