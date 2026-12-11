package volume

import (
	"errors"
	"fmt"
	"time"

	"autobackup/internal/backup/incr/core"
)

// BlockWriterOptions 是创建数据卷写入器的参数。
type BlockWriterOptions struct {
	TargetDir  string
	TaskID     string
	Blocksize  int64
	DblockSize int64
	SourceOS   string
	Now        func() time.Time // nil 表示使用 time.Now
}

// BlockWriter 顺序写入一个 dblock 数据卷。
//
// 单写者使用：Add / ShouldSeal / Seal / Abort 不得并发调用。块按
// 调用顺序写入 zip；zip 条目名就是块的 base64url(SHA256)。
type BlockWriter struct {
	opts BlockWriterOptions
	now  func() time.Time
	sink *zipSink

	blocks []core.BlockRef
	seen   map[string]struct{}

	sealed  bool
	aborted bool
	err     error
}

// NewBlockWriter 创建临时数据卷文件。临时文件位于 {target}/tmp/，成功
// Seal 后才原子改名为正式 dblock。
func NewBlockWriter(opts BlockWriterOptions) (*BlockWriter, error) {
	if err := validateCommon(opts.TargetDir, opts.TaskID, opts.Blocksize, opts.SourceOS); err != nil {
		return nil, err
	}
	if opts.DblockSize <= 0 {
		return nil, fmt.Errorf("数据卷大小 %d 无效：必须大于 0", opts.DblockSize)
	}
	// 提前创建 dblock/ 与 dindex/，封卷改名时目标目录必然存在；失败直接报错，
	// 不等到写了几十 MB 临时文件才在原子改名阶段发现。
	if err := EnsureLayout(opts.TargetDir); err != nil {
		return nil, fmt.Errorf("创建卷子目录失败 %s: %w", opts.TargetDir, err)
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}

	// 卷名在 Seal 时随机生成；这里只创建随机临时文件。临时文件名带 task id，
	// 便于启动/预检时只清理本任务的残留，不影响同目标目录的其他任务。
	sink, err := newZipSink(opts.TargetDir, opts.TaskID+"_dblock")
	if err != nil {
		return nil, err
	}
	return &BlockWriter{
		opts:   opts,
		now:    now,
		sink:   sink,
		seen:   make(map[string]struct{}),
		blocks: make([]core.BlockRef, 0),
	}, nil
}

// Add 写入一个块。hash 必须等于块的 base64url(SHA256)，否则立即报错；
// 同一卷内重复写入相同块同样报错，避免 zip 中出现重名条目。
//
// 该入口会重新计算 SHA256，适合 repair/compact 等外部来源的数据。
func (w *BlockWriter) Add(hash string, data []byte) error {
	return w.add(hash, data, true)
}

// AddPrehashed 写入一个调用方已经计算过 SHA256 的块，跳过块哈希重算。
// 只允许 pipeline 在 chunk.Stream 回调中使用，避免对每个上传块重复哈希。
// 空块、超大块与同卷重复块的校验仍然保留。
func (w *BlockWriter) AddPrehashed(hash string, data []byte) error {
	return w.add(hash, data, false)
}

func (w *BlockWriter) add(hash string, data []byte, verifyHash bool) error {
	switch {
	case w.sealed:
		return errors.New("块卷已封卷，不能继续写入块")
	case w.aborted:
		return errors.New("块卷已中止，不能继续写入块")
	case w.err != nil:
		return w.err
	}
	if len(data) == 0 {
		return errors.New("不能写入空块")
	}
	if hash == "" {
		return errors.New("块哈希不能为空")
	}
	if int64(len(data)) > w.opts.Blocksize {
		return fmt.Errorf("块大小 %d 超过配置的块大小 %d", len(data), w.opts.Blocksize)
	}
	if verifyHash {
		if actual := core.HashBase64(data); actual != hash {
			return fmt.Errorf("块哈希不匹配：期望 %s，实际 %s", hash, actual)
		}
	}
	if _, ok := w.seen[hash]; ok {
		return fmt.Errorf("块 %s 在本卷中重复写入", hash)
	}

	if err := w.sink.addEntry(hash, data); err != nil {
		w.err = err
		return err
	}
	w.seen[hash] = struct{}{}
	w.blocks = append(w.blocks, core.BlockRef{Hash: hash, Size: int64(len(data))})
	return nil
}

// Blocks 返回已写入块的副本，顺序与 Add 调用一致。
func (w *BlockWriter) Blocks() []core.BlockRef {
	out := make([]core.BlockRef, len(w.blocks))
	copy(out, w.blocks)
	return out
}

// ShouldSeal 按“已写入的压缩后字节 >= dblock_size - blocksize”判断是否需要
// 封卷。计数来自 sink 的累加 Writer，不刷 deflate 缓冲也不 Stat；少量未刷出
// 的字节只会让封卷稍晚，精确大小在 Seal 时确定。没有块时永远返回 false。
func (w *BlockWriter) ShouldSeal() bool {
	if w.sealed || w.aborted || w.err != nil || len(w.blocks) == 0 {
		return false
	}
	size, err := w.sink.currentSize()
	if err != nil {
		return false
	}
	return size >= w.opts.DblockSize-w.opts.Blocksize
}

// Seal 写入 manifest、关闭 zip、fsync 并原子改名为正式 dblock，返回整个
// 卷文件的 SHA256 与大小。没有块时返回 ErrNoBlocks（此时写入器仍可用）。
func (w *BlockWriter) Seal() (*SealedVolume, error) {
	switch {
	case w.sealed:
		return nil, errors.New("块卷已封卷，不能重复封卷")
	case w.aborted:
		return nil, errors.New("块卷已中止，不能封卷")
	case w.err != nil:
		return nil, w.err
	case len(w.blocks) == 0:
		return nil, ErrNoBlocks
	}

	manifest := newManifest(VolumeTypeBlocks, w.opts.TaskID, w.opts.SourceOS, w.opts.Blocksize, w.now())
	if err := w.sink.addJSON(manifestName, manifest); err != nil {
		w.err = err
		_ = w.sink.abort()
		w.aborted = true
		return nil, err
	}

	name, err := allocateRandomName(w.opts.TargetDir, w.opts.TaskID, "b", dblockSuffix)
	if err != nil {
		w.err = err
		_ = w.sink.abort()
		w.aborted = true
		return nil, err
	}

	vol, err := w.sink.finalize(name)
	if vol != nil {
		w.sealed = true
		return vol, err
	}
	if err != nil {
		w.err = err
		_ = w.sink.abort()
		w.aborted = true
	}
	return nil, err
}

// Abort 关闭并删除临时文件。Seal 成功之后调用是 no-op；重复调用安全。
func (w *BlockWriter) Abort() error {
	if w.sealed || w.aborted {
		return nil
	}
	w.aborted = true
	return w.sink.abort()
}
