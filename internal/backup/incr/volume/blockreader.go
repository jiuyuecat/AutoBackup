package volume

import (
	"archive/zip"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"autobackup/internal/backup/incr/core"
)

// defaultBlockReaderMaxOpen 是块读取器默认同时缓存的卷数。verify/compact 的
// 块读取通常集中在少数卷上，8 个足以覆盖一个版本的块分布，又不会耗尽句柄。
const defaultBlockReaderMaxOpen = 8

// BlockReader 按卷缓存已打开的 dblock，供长循环逐块读取时复用。
//
// 逐块调用 ReadBlock 会为每个块重新 zip.OpenReader 并解析中央目录，单卷 K 个
// 块时退化为 O(K²) 的打开/解析开销。BlockReader 只在首次访问某个卷时打开
// zip，之后按条目名查表，同时保留 *os.File 生命周期。
//
// 零值不可用，用 NewBlockReader 创建。ReadBlock 线程安全，可被多个 goroutine
// 并发调用；缓存超过上限时按 LRU 淘汰最早打开的卷。Close 关闭全部句柄，
// 可重复调用；之后 ReadBlock 返回错误。
type BlockReader struct {
	dir     string
	maxOpen int

	mu     sync.Mutex
	vols   map[string]*blockVolume
	order  []string // 打开顺序：最早打开的卷在前
	closed bool

	// openCount 记录实际打开卷的次数，仅测试用于确认同一卷只打开一次。
	openCount int
}

// blockVolume 是一个已经打开并解析过中央目录的 dblock。
type blockVolume struct {
	path    string
	file    *os.File
	zr      *zip.Reader
	entries map[string]*zip.File

	refs    int  // 正在读取该卷的调用数
	evicted bool // 已从缓存移除：refs 归零后关闭
	closed  bool
}

// NewBlockReader 创建块读取器。targetDir 是卷布局的根目录，与 volume.Path
// 的基准一致；创建时不打开任何文件，目标目录为空时返回错误。
func NewBlockReader(targetDir string) (*BlockReader, error) {
	if strings.TrimSpace(targetDir) == "" {
		return nil, errors.New("块读取器缺少目标目录")
	}
	return &BlockReader{
		dir:     targetDir,
		maxOpen: defaultBlockReaderMaxOpen,
		vols:    make(map[string]*blockVolume),
	}, nil
}

// ReadBlock 从指定 dblock 读取一个块，并重新计算 SHA256 校验内容。
//
// volumeName 是卷文件名（不是路径），实际路径由 volume.Path(dir, name) 决定。
// 条目缺失、zip 损坏或哈希不一致都返回中文错误，语义与包级 ReadBlock 一致；
// Close 之后调用返回错误。
func (b *BlockReader) ReadBlock(volumeName, hash string) ([]byte, error) {
	if b == nil {
		return nil, errors.New("块读取器为空")
	}
	if hash == "" {
		return nil, errors.New("块哈希不能为空")
	}

	vol, err := b.acquire(volumeName)
	if err != nil {
		return nil, err
	}
	defer b.release(vol)

	entry, ok := vol.entries[hash]
	if !ok {
		return nil, fmt.Errorf("数据卷 %s 中缺少块 %s", vol.path, hash)
	}
	data, err := readZipEntry(entry)
	if err != nil {
		return nil, err
	}
	if actual := core.HashBase64(data); actual != hash {
		return nil, fmt.Errorf("数据卷 %s 的块 %s 校验失败：实际哈希 %s", vol.path, hash, actual)
	}
	return data, nil
}

// Close 关闭全部已打开的卷；可重复调用。正在读取的调用仍可读完手上的块，
// 句柄会在最后一个读取者释放后关闭，因此 Close 不等待读取结束。
func (b *BlockReader) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true

	var errs []error
	for name, vol := range b.vols {
		delete(b.vols, name)
		vol.evicted = true
		if vol.refs == 0 {
			if err := vol.close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	b.order = nil
	return errors.Join(errs...)
}

// Evict 从缓存移除一个卷并在没有进行中的读取时关闭句柄。返回的文件关闭
// 错误只用于日志。调用方准备删除/替换卷文件时应先调用它：Windows 上删除
// 仍被占用的文件会失败。
//
// 卷不在缓存中时返回 nil；之后再次读取同一卷会重新打开。
func (b *BlockReader) Evict(volumeName string) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	vol, ok := b.vols[volumeName]
	if !ok {
		return nil
	}
	delete(b.vols, volumeName)
	b.removeOrderLocked(volumeName)
	vol.evicted = true
	if vol.refs == 0 {
		return vol.close()
	}
	return nil
}

// acquire 返回卷的缓存句柄并增加引用计数；未命中时打开 zip，必要时按 LRU
// 淘汰旧卷。持有引用期间该卷不会被 Close。
func (b *BlockReader) acquire(name string) (*blockVolume, error) {
	if !validVolumeName(name) {
		return nil, fmt.Errorf("卷名 %q 不是安全的文件名", name)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("块读取器已关闭")
	}
	if vol, ok := b.vols[name]; ok {
		vol.refs++
		b.touchLocked(name)
		return vol, nil
	}

	for len(b.vols) >= b.maxOpen {
		b.evictOldestLocked()
	}
	vol, err := b.openLocked(name)
	if err != nil {
		return nil, err
	}
	vol.refs = 1
	b.vols[name] = vol
	b.order = append(b.order, name)
	return vol, nil
}

// release 减少引用计数；被淘汰的卷在最后一个读取者退出后关闭。
func (b *BlockReader) release(vol *blockVolume) {
	b.mu.Lock()
	defer b.mu.Unlock()
	vol.refs--
	if vol.refs <= 0 && vol.evicted {
		_ = vol.close()
	}
}

// openLocked 打开并解析一个卷；调用方必须持有 b.mu。
func (b *BlockReader) openLocked(name string) (*blockVolume, error) {
	path := Path(b.dir, name)
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开数据卷失败 %s: %w", path, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("打开数据卷失败 %s: %w", path, err)
	}
	zr, err := zip.NewReader(file, info.Size())
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("打开数据卷失败 %s: %w", path, err)
	}

	entries := make(map[string]*zip.File, len(zr.File))
	for _, entry := range zr.File {
		// 与顺序扫描一致：重名条目只承认第一个。
		if _, exists := entries[entry.Name]; !exists {
			entries[entry.Name] = entry
		}
	}
	b.openCount++
	return &blockVolume{path: path, file: file, zr: zr, entries: entries}, nil
}

// evictOldestLocked 淘汰最早打开的卷；调用方必须持有 b.mu。
func (b *BlockReader) evictOldestLocked() {
	for len(b.order) > 0 {
		name := b.order[0]
		b.order = b.order[1:]
		vol, ok := b.vols[name]
		if !ok {
			continue
		}
		delete(b.vols, name)
		vol.evicted = true
		if vol.refs == 0 {
			_ = vol.close()
		}
		return
	}
}

// touchLocked 把卷移到 LRU 队尾；调用方必须持有 b.mu。
func (b *BlockReader) touchLocked(name string) {
	for i, item := range b.order {
		if item != name {
			continue
		}
		copy(b.order[i:], b.order[i+1:])
		b.order[len(b.order)-1] = name
		return
	}
}

// removeOrderLocked 从 LRU 队列移除一个卷；调用方必须持有 b.mu。
func (b *BlockReader) removeOrderLocked(name string) {
	for i, item := range b.order {
		if item != name {
			continue
		}
		b.order = append(b.order[:i], b.order[i+1:]...)
		return
	}
}

// close 关闭底层文件；只能由持有 b.mu 的调用方触发，保证只关闭一次。
func (v *blockVolume) close() error {
	if v.closed {
		return nil
	}
	v.closed = true
	return v.file.Close()
}

// validVolumeName 拒绝空名、路径分隔符与越界名，保证读取不会逃出目标目录。
func validVolumeName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		filepath.Base(name) == name && !strings.ContainsAny(name, `/\`)
}
