package full

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"runtime"
	"sync"
	"time"
	"unicode/utf8"

	"autobackup/internal/fsutil"
	"autobackup/internal/taskpause"
)

// 并行压缩的固定参数。包级变量只用于测试把预算/阈值调小以覆盖串行与分批
// 路径，生产代码不修改。
var (
	// compressWorkerCPU 返回可用 CPU 数；抽成变量便于测试注入固定值。按核数
	// 开启 worker，不设固定上限，多核机器按实际核心数全部启用。
	compressWorkerCPU = runtime.NumCPU
	// compressDefaultWorkers 是读不到可用 CPU 数（compressWorkerCPU 返回 0 或
	// 负数）时，单次全量任务压缩使用的默认 worker 数。
	compressDefaultWorkers = 4
	// compressBudget 是单个任务内等待写入 zip 的压缩数据总预算（按原始
	// 大小保守估算）。
	compressBudget = int64(128 << 20)
	// compressFileLimit 以上的文件不进入并行缓冲，由 assembler 顺序流式压缩。
	compressFileLimit = int64(64 << 20)
)

// fileEntry 是按遍历顺序待写入 zip 的一个文件：收集阶段只取元数据。
type fileEntry struct {
	absPath string
	relPath string
	info    fs.FileInfo
}

// compressResult 是一个 worker 的压缩结果。reserved 是它占用的预算，
// 由 assembler 在条目写入（或跳过）后归还；skip 表示打开源文件失败。
type compressResult struct {
	index    int
	reserved int64
	data     []byte
	size     int64
	crc      uint32
	skip     bool
	warning  string
	err      error
}

// byteBudget 是带唤醒通知的字节预算。acquire 一次性申请全部额度，
// 避免多个文件各占一部分额度后互相等待。
type byteBudget struct {
	mu        sync.Mutex
	available int64
	notify    chan struct{}
}

func newByteBudget(total int64) *byteBudget {
	return &byteBudget{available: total, notify: make(chan struct{})}
}

// acquire 申请 n 字节预算；额度不足时等待 release 或 ctx 取消。
func (b *byteBudget) acquire(ctx context.Context, n int64) error {
	for {
		b.mu.Lock()
		if b.available >= n {
			b.available -= n
			b.mu.Unlock()
			return nil
		}
		wait := b.notify
		b.mu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
	}
}

// release 归还预算并唤醒所有等待者。
func (b *byteBudget) release(n int64) {
	b.mu.Lock()
	b.available += n
	close(b.notify)
	b.notify = make(chan struct{})
	b.mu.Unlock()
}

// compressionBufferInitialCap 是压缩输出 buffer 的初始容量。
//
// 不再按原始大小预分配：大量可压缩文件的 deflate 输出远小于输入，按原始
// 大小预分配会让每个在途结果都占满预算额度（预留按原始大小计），而实际
// 只用到其中一小部分。改为小初始容量，由 bytes.Buffer 按 deflate 实际输出
// 增长；输出字节完全不变，代价是扩容时多几次分配/拷贝与短暂的旧+新缓冲
// 共存峰值（总量受 compressBudget 约束）。
const compressionBufferInitialCap = 64 << 10

// needsSerialCompression 报告文件是否超过并行缓冲阈值。
func needsSerialCompression(entry *fileEntry) bool {
	return entry.info.Size() > compressFileLimit
}

// compressionWorkerCount 返回单次全量任务启动的压缩 worker 数：能读到 CPU
// 核数就按核数开启，读不到（<1）时用 compressDefaultWorkers 兜底。不设固定
// 上限；多个任务同时运行时各自使用全部槽位（CPU 由操作系统调度分摊）。
func compressionWorkerCount() int {
	workers := compressWorkerCPU()
	if workers < 1 {
		workers = compressDefaultWorkers
	}
	return workers
}

// compressEntry 读取并压缩单个文件，结果保存在内存中。打开失败返回 skip
// （由 assembler 记 warning）；读取、压缩或关闭失败返回 err。readBuf 由
// worker 复用，避免每个文件都分配一次读取缓冲。
func compressEntry(ctx context.Context, index int, entry fileEntry, level int, readBuf []byte) compressResult {
	res := compressResult{index: index}

	file, err := os.Open(entry.absPath)
	if err != nil {
		res.skip = true
		res.warning = fmt.Sprintf("跳过文件 %s: %v", entry.relPath, err)
		return res
	}
	defer func() { _ = file.Close() }()

	buf := bytes.NewBuffer(make([]byte, 0, compressionBufferInitialCap))
	fw, err := flate.NewWriter(buf, level)
	if err != nil {
		res.err = fmt.Errorf("压缩文件 %s 失败: %w", entry.relPath, err)
		return res
	}

	crc := crc32.NewIEEE()
	n, err := io.CopyBuffer(fw, io.TeeReader(&ctxReader{ctx: ctx, r: file}, crc), readBuf)
	if err != nil {
		_ = fw.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			res.err = ctxErr
			return res
		}
		// Windows 上 os.Open 可以成功，但其他进程独占锁住文件时读取会报
		// ERROR_SHARING_VIOLATION / ERROR_LOCK_VIOLATION。这类文件与打开失败
		// 一样跳过，避免单个被占用文件导致整个备份任务失败。
		if fsutil.IsFileBusy(err) {
			res.skip = true
			res.warning = fmt.Sprintf("跳过文件 %s: %v", entry.relPath, err)
			return res
		}
		res.err = fmt.Errorf("读取文件 %s 失败: %w", entry.relPath, err)
		return res
	}
	if err := fw.Close(); err != nil {
		res.err = fmt.Errorf("压缩文件 %s 失败: %w", entry.relPath, err)
		return res
	}
	if err := file.Close(); err != nil {
		res.err = fmt.Errorf("关闭源文件 %s 失败: %w", entry.relPath, err)
		return res
	}

	res.data = buf.Bytes()
	res.size = n
	res.crc = crc.Sum32()
	return res
}

// collectEntries 遍历源目录，只收集待写文件的元数据；顺序即 zip 条目顺序，
// 且保持不写目录条目。[遍历] 日志与顺序实现一致，按 1 秒节流。
func (e *Engine) collectEntries(ctx context.Context, source string, maxDepth int, filters *filterSet, rs *runState) ([]fileEntry, error) {
	entries, _, err := e.collectEntriesWithStats(ctx, source, maxDepth, filters, rs)
	return entries, err
}

// collectEntriesWithStats 在一次遍历里同时产出待写文件条目与统计（文件数、
// 总字节数）。原来独立的 scan 统计遍被合入这里：onFile 每接受一个文件就
// append 条目并累加 stats，保证静态源下 zip 字节、进度分母、warning 与日志
// 文本都与原来两遍扫描一致。
func (e *Engine) collectEntriesWithStats(ctx context.Context, source string, maxDepth int, filters *filterSet, rs *runState) ([]fileEntry, scanStats, error) {
	var entries []fileEntry
	var stats scanStats
	lastLog := e.now()

	err := e.walk(ctx, source, maxDepth, filters, rs, walkHooks{
		onDir: func(absDir string) error {
			now := e.now()
			if now.Sub(lastLog) >= time.Second {
				e.info("[遍历] %s", absDir)
				lastLog = now
			}
			return nil
		},
		onFile: func(absPath, relPath string, info fs.FileInfo) error {
			entries = append(entries, fileEntry{absPath: absPath, relPath: relPath, info: info})
			stats.files++
			stats.bytes += info.Size()
			return nil
		},
	})
	return entries, stats, err
}

// writeEntries 用 worker pool 并行压缩，再由当前 goroutine 按遍历顺序写入 zip。
//
// 所有 zip.Writer 写操作都发生在调用者 goroutine；worker 只读源文件并把
// 压缩结果放进内存。大文件由本 goroutine 顺序流式压缩，不占并行预算。
// 返回成功写入 zip 的文件数与未压缩字节数；取消或任意致命错误时返回 error，
// 调用方负责关闭 writer 并清理 .tmp。
func (e *Engine) writeEntries(ctx context.Context, zw *zip.Writer, entries []fileEntry, level int, rs *runState) (filesDone, bytesDone int64, err error) {
	if len(entries) == 0 {
		return 0, 0, nil
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	budget := newByteBudget(compressBudget)

	type compressJob struct {
		index    int
		reserved int64
	}
	jobs := make(chan compressJob)
	results := make(chan compressResult)

	var wg sync.WaitGroup

	// 派发 goroutine 按遍历顺序预留预算，保证 assembler 等待的条目一定已经
	// 拿到额度，避免“前面的文件等额度、额度被后面已完成的结果占住”的死锁。
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(jobs)

		for i := range entries {
			if runCtx.Err() != nil {
				return
			}
			// 派发循环顶部尚未持有预算或 channel 槽位，阻塞在门闸上安全。
			if err := taskpause.Wait(runCtx); err != nil {
				return
			}
			if needsSerialCompression(&entries[i]) {
				continue
			}
			reserved := entries[i].info.Size()
			if reserved < 0 {
				reserved = 0
			}
			if err := budget.acquire(runCtx, reserved); err != nil {
				return
			}
			select {
			case jobs <- compressJob{index: i, reserved: reserved}:
			case <-runCtx.Done():
				budget.release(reserved)
				return
			}
		}
	}()

	for i := 0; i < compressionWorkerCount(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			readBuf := make([]byte, copyBufferSize)
			for {
				select {
				case <-runCtx.Done():
					return
				case job, ok := <-jobs:
					if !ok {
						return
					}
					// 已取出任务但尚未开始压缩；此时不持有任何下游需要的
					// channel 槽位或输出资源，阻塞到 Resume 后接着压缩。
					// 压缩读取循环里还会经 ctxReader 逐块检查门闸。
					if err := taskpause.Wait(runCtx); err != nil {
						budget.release(job.reserved)
						return
					}
					res := compressEntry(runCtx, job.index, entries[job.index], level, readBuf)
					res.reserved = job.reserved
					select {
					case results <- res:
						// 预算所有权转移给 assembler，写完条目后归还。
					case <-runCtx.Done():
						budget.release(job.reserved)
						return
					}
				}
			}
		}()
	}

	pending := make(map[int]compressResult)
	progress := &compressProgress{lastLog: e.now()}
	serialBuf := make([]byte, copyBufferSize)

assemble:
	for i := range entries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
			break
		}
		// assembler 主循环每条目写入前检查：暂停时原地冻结，不会写入半个
		// 条目，也不会破坏“卷写完→记账→清理”的顺序。此处只持有本条目的
		// 局部变量、不占用下游 channel 槽位，阻塞安全。
		if waitErr := taskpause.Wait(ctx); waitErr != nil {
			err = waitErr
			break
		}
		entry := &entries[i]

		if needsSerialCompression(entry) {
			n, serr := addFileToZip(zw, entry.absPath, entry.relPath, entry.info, serialBuf, ctx)
			if serr != nil {
				var openErr *openFileError
				if errors.As(serr, &openErr) {
					rs.addWarning(fmt.Sprintf("跳过文件 %s: %v", entry.relPath, openErr.err))
					continue
				}
				err = serr
				break
			}
			filesDone++
			bytesDone += n
			rs.bytesWritten += n
			e.reportCompressProgress(rs, filesDone, bytesDone, entry.relPath, progress, false)
			continue
		}

		// 后面的文件可能先压完，但必须等前面的条目都写完，保持 zip 顺序。
		var res compressResult
		for {
			if r, ok := pending[i]; ok {
				res = r
				delete(pending, i)
				break
			}
			select {
			case r := <-results:
				if r.err != nil {
					budget.release(r.reserved)
					err = r.err
					break assemble
				}
				pending[r.index] = r
			case <-runCtx.Done():
				err = runCtx.Err()
				break assemble
			}
			// 收到结果后、进入下一轮接收（或写条目）前检查门闸。此时结果已
			// 收进本地 pending，未占用 channel 槽位，阻塞不会让 worker 卡在
			// 发送上；取消由 runCtx.Done() 分支优先处理。
			if waitErr := taskpause.Wait(ctx); waitErr != nil {
				err = waitErr
				break assemble
			}
		}

		if res.skip {
			budget.release(res.reserved)
			rs.addWarning(res.warning)
			continue
		}
		if werr := writeRawZipEntry(zw, entry, &res); werr != nil {
			budget.release(res.reserved)
			err = werr
			break
		}
		budget.release(res.reserved)
		filesDone++
		bytesDone += res.size
		rs.bytesWritten += int64(len(res.data))
		e.reportCompressProgress(rs, filesDone, bytesDone, entry.relPath, progress, false)
	}

	// 无论成功还是失败都先停掉 worker；pending 里的结果不会被写入，必须
	// 在这里归还预算。worker 阻塞在发送结果时会走取消分支自行归还。
	cancel()
	for idx, r := range pending {
		budget.release(r.reserved)
		delete(pending, idx)
	}
	wg.Wait()

	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return filesDone, bytesDone, ctxErr
		}
		return filesDone, bytesDone, err
	}
	// 成功结束时强制上报终态，避免节流吞掉最后若干文件的进度，保证前端看到
	// 的 compressing 进度与真实写入数一致。
	e.reportCompressProgress(rs, filesDone, bytesDone, "", progress, true)
	return filesDone, bytesDone, nil
}

// compressing 阶段的进度上报节流阈值，与增量 pipeline 的 processing 阶段
// 保持一致（activeMinEntries/activeMinInterval）：每个文件都推送一次会让
// state.Bus 更新并把整个状态快照重新序列化给所有 SSE 连接，文件多时开销
// 远大于备份本身。文件数增量不足阈值且距上次上报不足间隔时跳过。
const (
	compressMinEntries  int64 = 128
	compressMinInterval       = 100 * time.Millisecond
)

// compressProgress 保存一次 writeEntries 的进度节流状态。由 assembler
// goroutine 独占访问，无需加锁。
type compressProgress struct {
	// reportedFiles 是上次成功上报时的 filesDone，用于条目数阈值判断。
	reportedFiles int64
	// lastAt 是上次上报时刻；零值表示尚未上报过，首次必然上报。
	lastAt time.Time
	// lastLog 是上次输出 [压缩] 日志的时刻，日志仍按 3 秒独立节流。
	lastLog time.Time
	// lastPath 是最近处理成功的条目，终态上报用它填 CurrentFile。
	lastPath string
}

// reportCompressProgress 按条目/时间双阈值节流更新 compressing 进度，并保持
// [压缩] 日志的 3 秒节流。force 为 true 时忽略节流，用于阶段结束的终态上报。
func (e *Engine) reportCompressProgress(rs *runState, filesDone, bytesDone int64, relPath string, p *compressProgress, force bool) {
	if relPath != "" {
		p.lastPath = relPath
	}
	now := e.now()

	if force || filesDone-p.reportedFiles >= compressMinEntries ||
		p.lastAt.IsZero() || now.Sub(p.lastAt) >= compressMinInterval {
		rs.update("compressing", filesDone, bytesDone, p.lastPath)
		p.reportedFiles = filesDone
		p.lastAt = now
	}

	if now.Sub(p.lastLog) >= 3*time.Second {
		pct := 0.0
		if rs.bytesTotal > 0 {
			pct = float64(bytesDone) / float64(rs.bytesTotal) * 100
		}
		e.info("[压缩] %d/%d 文件, %.1f%%, %s", filesDone, rs.filesTotal, pct, p.lastPath)
		p.lastLog = now
	}
}

const (
	zipRawVersion20 = 20     // 与标准库 CreateHeader 写入的 version needed 一致
	zipRawUTF8Flag  = 0x800  // 文件名需要 UTF-8 解释时置位
	zipRawUnixTime  = 0x5455 // Info-ZIP 扩展时间戳
)

// writeRawZipEntry 用 CreateRaw 写入一个预压缩条目。
func writeRawZipEntry(zw *zip.Writer, entry *fileEntry, res *compressResult) error {
	writer, err := zw.CreateRaw(newRawHeader(entry, res))
	if err != nil {
		return fmt.Errorf("写入 zip 条目 %s 失败: %w", entry.relPath, err)
	}
	if _, err := writer.Write(res.data); err != nil {
		return fmt.Errorf("写入 zip 条目 %s 失败: %w", entry.relPath, err)
	}
	return nil
}

// newRawHeader 组装 CreateRaw 所需的完整头字段。
//
// CreateRaw 不会像 CreateHeader 那样补 UTF-8 标志、DOS 时间、扩展时间戳和
// version 字段；这里逐项补齐，保证条目 mtime/权限位/名称编码与顺序压缩一致。
func newRawHeader(entry *fileEntry, res *compressResult) *zip.FileHeader {
	modified := entry.info.ModTime()
	header := &zip.FileHeader{
		Name:               entry.relPath,
		Method:             zip.Deflate,
		Modified:           modified,
		CRC32:              res.crc,
		CompressedSize64:   uint64(len(res.data)),
		UncompressedSize64: uint64(res.size),
	}
	// Modified 不会被 CreateRaw 转换成 DOS 字段，必须自己按本地时间写。
	header.ModifiedDate, header.ModifiedTime = zipDOSTime(modified)
	header.SetMode(entry.info.Mode())

	// 保留 SetMode 写入的 creator 高字节（Unix），低字节写 version 2.0。
	header.CreatorVersion = header.CreatorVersion&0xff00 | zipRawVersion20
	header.ReaderVersion = zipRawVersion20

	if valid, require := detectUTF8(header.Name); valid && require {
		header.Flags |= zipRawUTF8Flag
	}
	header.Extra = appendUnixTimeExtra(header.Extra, modified)
	return header
}

// zipDOSTime 把本地墙钟编码为 DOS 日期/时间；不经过 UTC 转换。
func zipDOSTime(t time.Time) (date, clock uint16) {
	date = uint16(t.Day() + int(t.Month())<<5 + (t.Year()-1980)<<9)
	clock = uint16(t.Second()/2 + t.Minute()<<5 + t.Hour()<<11)
	return date, clock
}

// appendUnixTimeExtra 追加 Info-ZIP 的 UT 扩展字段（只有 mtime），与标准库
// CreateHeader 的输出保持一致；Go 的 zip reader 优先使用它还原精确 mtime。
func appendUnixTimeExtra(extra []byte, modified time.Time) []byte {
	var buf [9]byte
	binary.LittleEndian.PutUint16(buf[0:2], zipRawUnixTime)
	binary.LittleEndian.PutUint16(buf[2:4], 5) // 数据长度：flags + uint32
	buf[4] = 1                                 // flags: 仅修改时间
	binary.LittleEndian.PutUint32(buf[5:9], uint32(modified.Unix()))
	return append(extra, buf[:]...)
}

// detectUTF8 判断名称是否是合法 UTF-8，以及是否必须按 UTF-8 解释。
// 规则与 archive/zip 内部 detectUTF8 一致：只有能安全按本地代码页解释的
// ASCII 子集不置 UTF-8 标志；名称在遍历阶段已保证是合法 UTF-8。
func detectUTF8(s string) (valid, require bool) {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		// 0x7e 与 0x5c 在 EUC-KR/Shift-JIS 中会被替换，必须按 UTF-8 处理。
		if r < 0x20 || r > 0x7d || r == 0x5c {
			if !utf8.ValidRune(r) || (r == utf8.RuneError && size == 1) {
				return false, false
			}
			require = true
		}
	}
	return true, require
}
