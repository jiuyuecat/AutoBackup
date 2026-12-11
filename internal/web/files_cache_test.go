package web

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestFilesCacheRecordsLRUAndTTL(t *testing.T) {
	now := time.Unix(1_765_000_000, 0)
	cache := newFilesCache(func() time.Time { return now })

	cache.putRecords("task", "1", "", []fileDTO{{Path: "a.txt"}})
	if files, ok := cache.getRecords("task", "1", ""); !ok || len(files) != 1 || files[0].Path != "a.txt" {
		t.Fatalf("记录缓存命中失败: %+v, ok=%v", files, ok)
	}

	// 记录容量为 filesCacheRecordCapacity；再写满后最早条目应被淘汰。
	for i := 0; i < filesCacheRecordCapacity; i++ {
		version := strconv.Itoa(100 + i)
		cache.putRecords("task", version, "", []fileDTO{{Path: version}})
	}
	if _, ok := cache.getRecords("task", "1", ""); ok {
		t.Fatal("LRU 应淘汰最早的记录缓存")
	}

	// TTL 到期后必须重新加载。
	cache.putRecords("ttl-task", "1", "", []fileDTO{{Path: "ttl"}})
	now = now.Add(filesCacheTTL + time.Second)
	if _, ok := cache.getRecords("ttl-task", "1", ""); ok {
		t.Fatal("TTL 过期后记录缓存仍命中")
	}
}

func TestFilesCacheChildrenGenerationAndInvalidate(t *testing.T) {
	now := time.Unix(1_765_000_000, 0)
	cache := newFilesCache(func() time.Time { return now })

	cache.putChildren("task", "1", "sig-a", "dir", []fileDTO{{Path: "dir/a.txt"}}, 1)
	if children, total, ok := cache.getChildren("task", "1", "sig-a", "dir"); !ok ||
		len(children) != 1 || total != 1 || children[0].Path != "dir/a.txt" {
		t.Fatalf("目录缓存命中失败: %+v total=%d ok=%v", children, total, ok)
	}
	if _, _, ok := cache.getChildren("task", "1", "sig-b", "dir"); ok {
		t.Fatal("generation 变化后不应命中旧目录缓存")
	}

	cache.putChildren("other", "1", "", "dir", []fileDTO{{Path: "dir/x"}}, 1)
	cache.putRecords("task", "1", "", []fileDTO{{Path: "dir/a.txt"}})
	cache.putRecords("other", "1", "", []fileDTO{{Path: "dir/x"}})
	cache.invalidateTask("task")
	if _, _, ok := cache.getChildren("task", "1", "sig-a", "dir"); ok {
		t.Fatal("invalidateTask 未清除目录缓存")
	}
	if _, ok := cache.getRecords("task", "1", ""); ok {
		t.Fatal("invalidateTask 未清除记录缓存")
	}
	if _, _, ok := cache.getChildren("other", "1", "", "dir"); !ok {
		t.Fatal("invalidateTask 误删了其他任务的缓存")
	}
	if _, ok := cache.getRecords("other", "1", ""); !ok {
		t.Fatal("invalidateTask 误删了其他任务的记录缓存")
	}
}

func TestFilesCacheInvalidateChildrenKeepsOtherVersions(t *testing.T) {
	cache := newFilesCache(func() time.Time { return time.Unix(1_765_000_000, 0) })
	cache.putChildren("task", "1", "", "a", []fileDTO{{Path: "a/x"}}, 1)
	cache.putChildren("task", "2", "", "a", []fileDTO{{Path: "a/y"}}, 1)
	cache.putRecords("task", "1", "", []fileDTO{{Path: "a/x"}})

	cache.invalidateChildren("task", "1")
	if _, _, ok := cache.getChildren("task", "1", "", "a"); ok {
		t.Fatal("invalidateChildren 未清除同版本目录缓存")
	}
	if _, _, ok := cache.getChildren("task", "2", "", "a"); !ok {
		t.Fatal("invalidateChildren 误删其他版本")
	}
	if _, ok := cache.getRecords("task", "1", ""); !ok {
		t.Fatal("invalidateChildren 不应删除记录缓存")
	}
}

func TestZipCacheGenerationChangesWithFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "version.zip")
	if err := os.WriteFile(path, []byte("a"), 0o644); err != nil {
		t.Fatalf("写入 zip 失败: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat 失败: %v", err)
	}
	first := zipCacheGeneration(path, info)

	if err := os.WriteFile(path, []byte("bravo-bravo"), 0o644); err != nil {
		t.Fatalf("覆盖 zip 失败: %v", err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("stat 失败: %v", err)
	}
	second := zipCacheGeneration(path, info)
	if first == second {
		t.Fatalf("zip 内容/大小变化后指纹未变: %q", first)
	}
}
