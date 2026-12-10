package restore

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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
)

// blockStore 按卷名缓存已打开的 dblock，读取单个块并按索引记录校验
// SHA256。只读，不修改卷文件。
type blockStore struct {
	dir   string
	max   int
	order []string

	volumes map[int64]*index.RemoteVolume
	open    map[string]*openVolume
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
		dir:     dir,
		max:     maxOpenBlockVolumes,
		volumes: make(map[int64]*index.RemoteVolume),
		open:    make(map[string]*openVolume),
	}
}

// close 关闭全部已打开的卷。可重复调用。
func (s *blockStore) close() {
	for name, volume := range s.open {
		_ = volume.file.Close()
		delete(s.open, name)
	}
	s.order = nil
}

// readBlock 读取一个块：按 block.volume_id 定位 dblock，取出同名 zip 条目，
// 重新计算 SHA256 与索引记录比对。任何不一致都返回中文错误，调用方把该
// 文件标记为失败。
func (s *blockStore) readBlock(ctx context.Context, db *index.DB, block *index.Block) ([]byte, error) {
	if block == nil {
		return nil, errors.New("块记录为空")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	volume, err := s.volumeRecord(ctx, db, block.VolumeID)
	if err != nil {
		return nil, err
	}
	opened, err := s.openVolume(volume.Name)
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
	return data, nil
}

// volumeRecord 读取并缓存块所属的卷记录。
func (s *blockStore) volumeRecord(ctx context.Context, db *index.DB, id int64) (*index.RemoteVolume, error) {
	if volume, ok := s.volumes[id]; ok {
		return volume, nil
	}
	volume, err := db.GetVolume(ctx, id)
	if err != nil {
		if errors.Is(err, index.ErrNotFound) {
			return nil, fmt.Errorf("块引用的卷 %d 不存在", id)
		}
		return nil, err
	}
	if err := validateVolumeName(volume.Name); err != nil {
		return nil, err
	}
	s.volumes[id] = volume
	return volume, nil
}

// openVolume 打开 dblock 并缓存；超过上限时按最近最少使用淘汰。
func (s *blockStore) openVolume(name string) (*openVolume, error) {
	if volume, ok := s.open[name]; ok {
		s.touch(name)
		return volume, nil
	}

	for len(s.open) >= s.max {
		s.evictOldest()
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

	volume := &openVolume{name: name, file: file, entries: entries}
	s.open[name] = volume
	s.order = append(s.order, name)
	return volume, nil
}

// touch 把卷移到 LRU 末尾。
func (s *blockStore) touch(name string) {
	for i, item := range s.order {
		if item != name {
			continue
		}
		s.order = append(s.order[:i], s.order[i+1:]...)
		s.order = append(s.order, name)
		return
	}
}

// evictOldest 关闭并移除最久未使用的卷。
func (s *blockStore) evictOldest() {
	if len(s.order) == 0 {
		return
	}
	name := s.order[0]
	s.order = s.order[1:]
	if volume, ok := s.open[name]; ok {
		_ = volume.file.Close()
		delete(s.open, name)
	}
}

// validateVolumeName 确认索引库里的卷名是纯文件名，不会逃出备份目标目录。
func validateVolumeName(name string) error {
	if name == "" {
		return errors.New("索引库中的卷名为空")
	}
	if name == "." || name == ".." {
		return fmt.Errorf("索引库中的卷名 %q 非法", name)
	}
	if name != filepath.Base(name) ||
		strings.ContainsAny(name, `/\:`) ||
		strings.ContainsRune(name, 0) {
		return fmt.Errorf("索引库中的卷名 %q 不是合法文件名", name)
	}
	return nil
}
