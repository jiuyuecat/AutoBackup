package volume

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"

	"autobackup/internal/fsutil"
)

// zipSink 把一个 zip 卷写到 {target}/tmp/ 下的随机临时文件，并在写 zip
// 字节流的同时计算整个卷文件的 SHA256。
//
// 不能等封卷后再读一遍文件算哈希：dblock 可达数十 MB，重复 IO 没有必要。
type zipSink struct {
	targetDir string
	tmpPath   string
	file      *os.File
	hash      hash.Hash
	zw        *zip.Writer
	// counter 累加真正写入临时文件的压缩后字节。每块 Flush+Stat 会把
	// deflate 缓冲反复刷盘并做系统调用，封卷判断只需量级，计数即可。
	counter *writeCounter

	closed bool
	size   int64
}

// writeCounter 统计写入底层 writer 的字节数。
type writeCounter struct {
	w io.Writer
	n int64
}

func (c *writeCounter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// newZipSink 创建临时目录与临时文件。临时文件名由 os.CreateTemp 追加随机
// 后缀，多个卷并发写入时不会冲突。
func newZipSink(targetDir, finalName string) (*zipSink, error) {
	tmpDir := TempDir(targetDir)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建临时卷目录失败 %s: %w", tmpDir, err)
	}

	file, err := os.CreateTemp(tmpDir, finalName+".tmp-*")
	if err != nil {
		return nil, fmt.Errorf("创建临时卷文件失败 %s: %w", tmpDir, err)
	}
	// CreateTemp 默认 0600；备份卷按普通文件权限保存，跨用户恢复时更省事。
	_ = file.Chmod(0o644)

	h := sha256.New()
	counter := &writeCounter{w: file}
	return &zipSink{
		targetDir: targetDir,
		tmpPath:   file.Name(),
		file:      file,
		hash:      h,
		counter:   counter,
		zw:        zip.NewWriter(io.MultiWriter(counter, h)),
	}, nil
}

// addEntry 写入一个 deflate 条目。
func (s *zipSink) addEntry(name string, data []byte) error {
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	writer, err := s.zw.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("创建 zip 条目 %s 失败: %w", name, err)
	}
	if _, err := writer.Write(data); err != nil {
		return fmt.Errorf("写入 zip 条目 %s 失败: %w", name, err)
	}
	return nil
}

// addJSON 按结构体字段顺序编码 JSON（无多余空白）并写入 zip。
func (s *zipSink) addJSON(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("编码 %s 失败: %w", name, err)
	}
	return s.addEntry(name, data)
}

// currentSize 返回已写入临时文件的压缩后字节数，供封卷判断使用。
//
// 计数器不包含 deflate 尚未刷出的少量缓冲字节，是实际大小的下界；精确
// 大小只在 finalize 时 Stat 一次。计数路径没有 Flush/Stat 系统调用。
func (s *zipSink) currentSize() (int64, error) {
	return s.counter.n, nil
}

// finalize 依次执行 Close zip、fsync、Close 文件、原子改名、SyncDir，
// 返回正式文件的大小与整体哈希。
//
// 改名成功但目录 sync 失败时同时返回卷信息与错误：卷已可用，调用方按
// 持久化失败处理即可。
func (s *zipSink) finalize(finalName string) (*SealedVolume, error) {
	if s.closed {
		return nil, fmt.Errorf("卷已关闭，不能重复封卷")
	}
	if err := s.zw.Close(); err != nil {
		_ = s.abort()
		return nil, fmt.Errorf("关闭 zip 失败: %w", err)
	}
	if err := s.file.Sync(); err != nil {
		_ = s.abort()
		return nil, fmt.Errorf("同步临时卷文件失败 %s: %w", s.tmpPath, err)
	}
	info, err := s.file.Stat()
	if err != nil {
		_ = s.abort()
		return nil, fmt.Errorf("读取临时卷大小失败 %s: %w", s.tmpPath, err)
	}
	if err := s.file.Close(); err != nil {
		s.closed = true
		_ = os.Remove(s.tmpPath)
		return nil, fmt.Errorf("关闭临时卷文件失败 %s: %w", s.tmpPath, err)
	}
	s.closed = true
	s.size = info.Size()

	// 正式路径由卷类型决定：dblock/dindex 落在子目录，dlist 落在根目录。
	finalPath := Path(s.targetDir, finalName)
	finalDir := filepath.Dir(finalPath)
	if err := os.MkdirAll(finalDir, 0o755); err != nil {
		_ = os.Remove(s.tmpPath)
		return nil, fmt.Errorf("创建卷目录失败 %s: %w", finalDir, err)
	}
	absPath, err := filepath.Abs(finalPath)
	if err != nil {
		absPath = finalPath
	}
	if err := fsutil.AtomicRename(s.tmpPath, finalPath); err != nil {
		_ = os.Remove(s.tmpPath)
		return nil, fmt.Errorf("卷原子改名失败: %w", err)
	}

	vol := &SealedVolume{
		Name: finalName,
		Path: absPath,
		Size: s.size,
		Hash: base64.RawURLEncoding.EncodeToString(s.hash.Sum(nil)),
	}
	if err := fsutil.SyncDir(finalDir); err != nil {
		return vol, fmt.Errorf("同步卷目录失败 %s: %w", finalDir, err)
	}
	return vol, nil
}

// abort 关闭并删除临时文件；不触碰已改名的正式卷。重复调用安全。
func (s *zipSink) abort() error {
	var firstErr error
	if !s.closed {
		if err := s.zw.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("关闭 zip 失败: %w", err)
		}
		if err := s.file.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("关闭临时卷文件失败: %w", err)
		}
		s.closed = true
	}
	if err := os.Remove(s.tmpPath); err != nil && !os.IsNotExist(err) && firstErr == nil {
		firstErr = fmt.Errorf("删除临时卷文件失败 %s: %w", s.tmpPath, err)
	}
	return firstErr
}

// writeSealedVolume 是 dindex/dlist 的共用写入流程：manifest → 内容条目 →
// 封卷。失败时清理临时文件。
func writeSealedVolume(targetDir, finalName string, manifest Manifest, fill func(*zipSink) error) (*SealedVolume, error) {
	sink, err := newZipSink(targetDir, finalName)
	if err != nil {
		return nil, err
	}
	done := false
	defer func() {
		if !done {
			_ = sink.abort()
		}
	}()

	if err := sink.addJSON(manifestName, manifest); err != nil {
		return nil, err
	}
	if err := fill(sink); err != nil {
		return nil, err
	}

	vol, err := sink.finalize(finalName)
	done = vol != nil
	return vol, err
}
