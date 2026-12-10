package rebuild

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/volume"
)

// blockReaderMaxOpen 限制同时打开的 dblock 数，避免大量版本/卷时耗尽句柄。
const blockReaderMaxOpen = 8

// blockReader 按需打开 dblock 并缓存 zip.Reader，读取块时重新计算 SHA256。
//
// 恢复包也有类似的读取器，但那属于恢复流程；重建需要在一个长循环里读取
// 多块文件的全部数据块，逐块调用 volume.ReadBlock 会反复解析 zip 中央目录，
// 因此这里在 rebuild 包内实现一个只读缓存。
type blockReader struct {
	ctx context.Context
	dir string

	order []string
	open  map[string]*zip.ReadCloser
}

func newBlockReader(ctx context.Context, dir string) *blockReader {
	return &blockReader{
		ctx:  ctx,
		dir:  dir,
		open: make(map[string]*zip.ReadCloser),
	}
}

// close 关闭全部已打开的卷；可重复调用。
func (b *blockReader) close() {
	for name, reader := range b.open {
		_ = reader.Close()
		delete(b.open, name)
	}
	b.order = nil
}

// read 从指定 dblock 读取一个块，校验条目大小与 SHA256。
func (b *blockReader) read(volumeName, hash string, wantSize int64) ([]byte, error) {
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	reader, err := b.volume(volumeName)
	if err != nil {
		return nil, err
	}

	var entry *zip.File
	for _, file := range reader.File {
		if file.Name == hash {
			entry = file
			break
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("数据卷 %s 中缺少块 %s", volumeName, hash)
	}
	if entry.UncompressedSize64 != uint64(wantSize) {
		return nil, fmt.Errorf("数据卷 %s 的块 %s 大小为 %d，期望 %d",
			volumeName, hash, entry.UncompressedSize64, wantSize)
	}

	file, err := entry.Open()
	if err != nil {
		return nil, fmt.Errorf("打开数据卷 %s 的块 %s 失败: %w", volumeName, hash, err)
	}
	data, readErr := io.ReadAll(file)
	closeErr := file.Close()
	if readErr != nil {
		return nil, fmt.Errorf("读取数据卷 %s 的块 %s 失败: %w", volumeName, hash, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("关闭数据卷 %s 的块 %s 失败: %w", volumeName, hash, closeErr)
	}
	if int64(len(data)) != wantSize {
		return nil, fmt.Errorf("数据卷 %s 的块 %s 大小为 %d，期望 %d",
			volumeName, hash, len(data), wantSize)
	}
	if actual := core.HashBase64(data); actual != hash {
		return nil, fmt.Errorf("数据卷 %s 的块 %s 校验失败：实际哈希 %s",
			volumeName, hash, actual)
	}
	return data, nil
}

// volume 返回缓存的 zip.Reader；超过上限时关闭最早打开的卷。
func (b *blockReader) volume(name string) (*zip.ReadCloser, error) {
	if reader, ok := b.open[name]; ok {
		return reader, nil
	}
	for len(b.open) >= blockReaderMaxOpen && len(b.order) > 0 {
		oldest := b.order[0]
		b.order = b.order[1:]
		if reader, ok := b.open[oldest]; ok {
			_ = reader.Close()
			delete(b.open, oldest)
		}
	}

	reader, err := zip.OpenReader(volume.Path(b.dir, name))
	if err != nil {
		return nil, fmt.Errorf("打开数据卷 %s 失败: %w", name, err)
	}
	b.open[name] = reader
	b.order = append(b.order, name)
	return reader, nil
}

// readBlockContent 按候选顺序读取一个块；重复块时跳过不可读的卷。
func (r *runner) readBlockContent(key blockKey) ([]byte, error) {
	candidates := r.scan.candidates[key]
	if len(candidates) == 0 {
		return nil, fmt.Errorf("块 %s（%d 字节）没有可用的数据卷", key.hash, key.size)
	}

	var failures []error
	for _, candidate := range candidates {
		data, err := r.reader.read(candidate.volume, key.hash, key.size)
		if err == nil {
			return data, nil
		}
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		failures = append(failures, err)
	}
	return nil, fmt.Errorf("读取块 %s（%d 字节）失败: %w",
		key.hash, key.size, errors.Join(failures...))
}
