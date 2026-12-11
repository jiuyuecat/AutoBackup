package restore

import (
	"archive/zip"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
)

const (
	// maxOpenBlockVolumes 限制同时打开的 dblock 数，避免大版本恢复时耗尽
	// 文件句柄。恢复是串行的，少量缓存即可覆盖同一文件跨卷的访问。
	maxOpenBlockVolumes = 8
	// maxUnknownBlockSize 是块大小未知（索引记录 size<=0）时的读取上限，
	// 防止损坏的卷声明超大条目导致内存耗尽。
	maxUnknownBlockSize = 512 << 20
	// maxCachedBlocks 是已校验块数据的 LRU 条目上限。默认块大小 1MiB，
	// 上限 64 条约 64MiB；重复解压、重复哈希同一块是常见场景（多个版本
	// 共享块、导出与恢复同一文件），缓存只存活一次运行。
	maxCachedBlocks = 64
)

// cachedBlock 是 LRU 中的一个已校验块。
type cachedBlock struct {
	id   int64
	data []byte
}

// blockStore 按卷名缓存已打开的 dblock，按 block ID 缓存已校验的块内容。
// 读取单个块时重新计算 SHA256 与索引记录比对；缓存命中表示数据已校验过，
// 调用方不得修改返回的字节。所有缓存均限制条目数并可并发访问。
type blockStore struct {
	dir string
	max int

	// mu 保护卷记录、打开的卷与 LRU 顺序；读块时持有它直到数据校验完成，
	// 避免并发淘汰把正在读的 zip 卷关闭。
	mu      sync.Mutex
	volumes map[int64]*index.RemoteVolume
	open    map[string]*openVolume
	order   []string

	// cacheMu 保护块数据 LRU；与 mu 同时出现时总是先 mu 后 cacheMu。
	cacheMu    sync.Mutex
	cacheItems map[int64]*list.Element
	cacheOrder *list.List
}

// openVolume 是一个打开中的 dblock。
type openVolume struct {
	name    string
	file    *os.File
	entries map[string]*zip.File
}

// newBlockStore 创建块读取器；dir 是任务备份目标目录。
func newBlockStore(dir string) *blockStore {
	return &blockStore{
		dir:        dir,
		max:        maxOpenBlockVolumes,
		volumes:    make(map[int64]*index.RemoteVolume),
		open:       make(map[string]*openVolume),
		cacheItems: make(map[int64]*list.Element),
		cacheOrder: list.New(),
	}
}

// close 关闭全部已打开的卷、清空卷记录与块缓存。可重复调用。
func (s *blockStore) close() {
	s.mu.Lock()
	for name, volume := range s.open {
		_ = volume.file.Close()
		delete(s.open, name)
	}
	s.volumes = make(map[int64]*index.RemoteVolume)
	s.order = nil
	s.mu.Unlock()

	s.cacheMu.Lock()
	s.cacheItems = make(map[int64]*list.Element)
	s.cacheOrder.Init()
	s.cacheMu.Unlock()
}

// cached 返回已校验的块数据；命中时把条目移到 LRU 末尾。
func (s *blockStore) cached(id int64) ([]byte, bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	element, ok := s.cacheItems[id]
	if !ok {
		return nil, false
	}
	s.cacheOrder.MoveToBack(element)
	return element.Value.(*cachedBlock).data, true
}

// remember 缓存已校验的块数据，超过上限时淘汰最久未使用的条目。
func (s *blockStore) remember(id int64, data []byte) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if element, ok := s.cacheItems[id]; ok {
		element.Value.(*cachedBlock).data = data
		s.cacheOrder.MoveToBack(element)
		return
	}
	s.cacheItems[id] = s.cacheOrder.PushBack(&cachedBlock{id: id, data: data})
	for s.cacheOrder.Len() > maxCachedBlocks {
		oldest := s.cacheOrder.Front()
		s.cacheOrder.Remove(oldest)
		delete(s.cacheItems, oldest.Value.(*cachedBlock).id)
	}
}

// readBlock 读取一个块：按 block ID 命中已校验缓存时直接返回；否则按
// block.volume_id 定位 dblock，取出同名 zip 条目，重新计算 SHA256 与索引
// 记录比对。任何不一致都返回中文错误，调用方把该文件标记为失败。
func (s *blockStore) readBlock(ctx context.Context, db *index.DB, block *index.Block) ([]byte, error) {
	if block == nil {
		return nil, errors.New("块记录为空")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if data, ok := s.cached(block.ID); ok {
		return data, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	volume, err := s.volumeRecordLocked(ctx, db, block.VolumeID)
	if err != nil {
		return nil, err
	}
	opened, err := s.openVolumeLocked(volume.Name)
	if err != nil {
		return nil, err
	}

	entry, ok := opened.entries[block.Hash]
	if !ok {
		return nil, fmt.Errorf("数据卷 %s 中缺少块 %s", volume.Name, block.Hash)
	}

	limit := block.Size
	if limit <= 0 {
		limit = maxUnknownBlockSize
	}
	if entry.UncompressedSize64 > uint64(limit) {
		return nil, fmt.Errorf("数据卷 %s 的块 %s 大小 %d 超过索引记录 %d 字节",
			volume.Name, block.Hash, entry.UncompressedSize64, limit)
	}

	reader, err := entry.Open()
	if err != nil {
		return nil, fmt.Errorf("打开数据卷 %s 的块 %s 失败: %w", volume.Name, block.Hash, err)
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, limit+1))
	closeErr := reader.Close()
	if readErr != nil {
		return nil, fmt.Errorf("读取数据卷 %s 的块 %s 失败: %w", volume.Name, block.Hash, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("关闭数据卷 %s 的块 %s 失败: %w", volume.Name, block.Hash, closeErr)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("数据卷 %s 的块 %s 超过索引记录大小 %d 字节", volume.Name, block.Hash, block.Size)
	}
	if actual := core.HashBase64(data); actual != block.Hash {
		return nil, fmt.Errorf("数据卷 %s 的块 %s 校验失败：实际哈希 %s", volume.Name, block.Hash, actual)
	}
	if block.Size > 0 && int64(len(data)) != block.Size {
		return nil, fmt.Errorf("数据卷 %s 的块 %s 大小 %d 与索引记录 %d 不一致",
			volume.Name, block.Hash, len(data), block.Size)
	}

	s.remember(block.ID, data)
	return data, nil
}

// volumeRecordLocked 读取并缓存块所属的卷记录；调用方持有 mu。
func (s *blockStore) volumeRecordLocked(ctx context.Context, db *index.DB, id int64) (*index.RemoteVolume, error) {
	if record, ok := s.volumes[id]; ok {
		return record, nil
	}
	record, err := db.GetVolume(ctx, id)
	if err != nil {
		if errors.Is(err, index.ErrNotFound) {
			return nil, fmt.Errorf("块引用的卷 %d 不存在", id)
		}
		return nil, err
	}
	if !volume.ValidName(record.Name) {
		return nil, fmt.Errorf("索引库中的卷名 %q 不是合法文件名", record.Name)
	}
	s.volumes[id] = record
	return record, nil
}

// openVolumeLocked 打开 dblock 并缓存；超过上限时按最近最少使用淘汰。
// 调用方持有 mu，保证淘汰不会关闭正在读取的卷。
func (s *blockStore) openVolumeLocked(name string) (*openVolume, error) {
	if opened, ok := s.open[name]; ok {
		s.touchLocked(name)
		return opened, nil
	}

	for len(s.open) >= s.max {
		s.evictOldestLocked()
	}

	path := volume.Path(s.dir, name)
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开数据卷失败 %s: %w", path, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("读取数据卷大小失败 %s: %w", path, err)
	}
	reader, err := zip.NewReader(file, info.Size())
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("读取数据卷 %s 失败: %w", path, err)
	}

	entries := make(map[string]*zip.File, len(reader.File))
	for _, entry := range reader.File {
		if _, exists := entries[entry.Name]; !exists {
			entries[entry.Name] = entry
		}
	}

	opened := &openVolume{name: name, file: file, entries: entries}
	s.open[name] = opened
	s.order = append(s.order, name)
	return opened, nil
}

// touchLocked 把卷移到 LRU 末尾；调用方持有 mu。
func (s *blockStore) touchLocked(name string) {
	for i, item := range s.order {
		if item != name {
			continue
		}
		s.order = append(s.order[:i], s.order[i+1:]...)
		s.order = append(s.order, name)
		return
	}
}

// evictOldestLocked 关闭并移除最久未使用的卷；调用方持有 mu。
func (s *blockStore) evictOldestLocked() {
	if len(s.order) == 0 {
		return
	}
	name := s.order[0]
	s.order = s.order[1:]
	if opened, ok := s.open[name]; ok {
		_ = opened.file.Close()
		delete(s.open, name)
	}
}
