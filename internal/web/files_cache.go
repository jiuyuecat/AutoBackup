package web

import (
	"container/list"
	"strings"
	"sync"
	"time"
)

const (
	// filesCacheRecordCapacity 限制缓存的完整记录切片数量。每个版本的全部
	// 文件记录可能很大，容量保持较小；children 缓存条目只保存当前目录的直接
	// 子项，可以多放一些。
	filesCacheRecordCapacity   = 4
	filesCacheChildrenCapacity = 8
	// filesCacheTTL 是缓存条目的绝对存活时间；命中不会续期，避免大切片在
	// 用户反复翻页时被永久持有。
	filesCacheTTL = 45 * time.Second
)

// filesCache 为 /api/tasks/{id}/files 提供短期缓存：
//   - records：任务/恢复源 + 版本 + 签名 -> 完整 fileDTO 记录；
//   - children：任务/恢复源 + 版本 + 签名 + 目录前缀 -> 已折叠直接子项。
//
// 增量任务用 generation 空串，依赖 TTL 与删除时的主动失效；全量任务用
// zip 路径 + size + mtime 作为 generation，zip 被替换后自动换 key。
type filesCache struct {
	records  *lruCache[[]fileDTO]
	children *lruCache[cachedChildren]
}

type cachedChildren struct {
	files        []fileDTO
	recordsTotal int
}

func newFilesCache(now func() time.Time) *filesCache {
	if now == nil {
		now = time.Now
	}
	return &filesCache{
		records:  newLRUCache[[]fileDTO](filesCacheRecordCapacity, filesCacheTTL, now),
		children: newLRUCache[cachedChildren](filesCacheChildrenCapacity, filesCacheTTL, now),
	}
}

func filesRecordKey(source, version, generation string) string {
	return source + "\x00" + version + "\x00" + generation
}

func filesChildrenKey(source, version, generation, prefix string) string {
	return source + "\x00" + version + "\x00" + generation + "\x00" + prefix
}

func (c *filesCache) getRecords(source, version, generation string) ([]fileDTO, bool) {
	if c == nil || c.records == nil {
		return nil, false
	}
	return c.records.get(filesRecordKey(source, version, generation))
}

func (c *filesCache) putRecords(source, version, generation string, files []fileDTO) {
	if c == nil || c.records == nil {
		return
	}
	c.records.put(filesRecordKey(source, version, generation), files)
}

func (c *filesCache) getChildren(source, version, generation, prefix string) ([]fileDTO, int, bool) {
	if c == nil || c.children == nil {
		return nil, 0, false
	}
	value, ok := c.children.get(filesChildrenKey(source, version, generation, prefix))
	if !ok {
		return nil, 0, false
	}
	return value.files, value.recordsTotal, true
}

func (c *filesCache) putChildren(source, version, generation, prefix string, children []fileDTO, recordsTotal int) {
	if c == nil || c.children == nil {
		return
	}
	c.children.put(filesChildrenKey(source, version, generation, prefix), cachedChildren{
		files:        children,
		recordsTotal: recordsTotal,
	})
}

// invalidateChildren 在完整记录重新加载后清掉同版本所有前缀的折叠结果，
// 防止 records 已更新而 children 仍返回旧目录。
func (c *filesCache) invalidateChildren(source, version string) {
	if c == nil || c.children == nil {
		return
	}
	prefix := source + "\x00" + version + "\x00"
	c.children.removeMatching(func(key string) bool {
		return strings.HasPrefix(key, prefix)
	})
}

// invalidateTask 删除任务/恢复源的全部缓存；任务删除、任务更新和版本删除
// 都会调用，避免缓存跨过配置或版本生命周期。
func (c *filesCache) invalidateTask(source string) {
	if c == nil {
		return
	}
	prefix := source + "\x00"
	if c.records != nil {
		c.records.removeMatching(func(key string) bool {
			return strings.HasPrefix(key, prefix)
		})
	}
	if c.children != nil {
		c.children.removeMatching(func(key string) bool {
			return strings.HasPrefix(key, prefix)
		})
	}
}

// lruCache 是一个带绝对 TTL 的并发安全 LRU。值按引用保存；调用方不应在
// 放入后修改切片内容。
type lruCache[V any] struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	order      *list.List
	items      map[string]*list.Element
}

type lruEntry[V any] struct {
	key     string
	value   V
	expires time.Time
}

func newLRUCache[V any](maxEntries int, ttl time.Duration, now func() time.Time) *lruCache[V] {
	if maxEntries < 1 {
		maxEntries = 1
	}
	if now == nil {
		now = time.Now
	}
	return &lruCache[V]{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        now,
		order:      list.New(),
		items:      make(map[string]*list.Element, maxEntries),
	}
}

func (c *lruCache[V]) get(key string) (V, bool) {
	var zero V
	c.mu.Lock()
	defer c.mu.Unlock()

	element, ok := c.items[key]
	if !ok {
		return zero, false
	}
	entry := element.Value.(*lruEntry[V])
	if c.ttl > 0 && !c.now().Before(entry.expires) {
		c.order.Remove(element)
		delete(c.items, key)
		return zero, false
	}
	c.order.MoveToFront(element)
	return entry.value, true
}

func (c *lruCache[V]) put(key string, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()

	expires := time.Time{}
	if c.ttl > 0 {
		expires = c.now().Add(c.ttl)
	}
	if element, ok := c.items[key]; ok {
		entry := element.Value.(*lruEntry[V])
		entry.value = value
		entry.expires = expires
		c.order.MoveToFront(element)
		return
	}

	element := c.order.PushFront(&lruEntry[V]{key: key, value: value, expires: expires})
	c.items[key] = element
	for len(c.items) > c.maxEntries {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*lruEntry[V]).key)
	}
}

func (c *lruCache[V]) removeMatching(match func(string) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for key, element := range c.items {
		if !match(key) {
			continue
		}
		c.order.Remove(element)
		delete(c.items, key)
	}
}
