package restore

// 本文件把一个增量备份版本重新打包成单个 zip 流，供 Web 下载使用。
//
// 与 Restore 的区别：这里不写目标目录，而是按版本内的相对路径直接写 zip
// 条目，目录条目以 "/" 结尾，符号链接以 os.ModeSymlink 条目保存链接目标，
// 普通文件保留 mode 与 mtime。所有块仍然来自 dblock，并按索引记录校验
// SHA256；文件的 blockset.full_hash 也会在写完后校验。任何块缺失或哈希
// 不一致都返回 error，由调用方中断下载，避免交付损坏的导出文件。
//
// 该流程只读索引库与卷：每次调用打开独立的 DB 与 blockStore，不修改任何
// 记录或卷文件。

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/taskpause"
)

// ExportOptions 是增量版本导出的配置。
//
// TargetDir 是任务的备份目标目录（dblock 所在目录），不是下载目的地。
// VersionID 为 0 表示最新版本。
type ExportOptions struct {
	IndexDir  string // {data-dir}/index
	TaskID    string
	TargetDir string // 备份目标目录
	VersionID int64  // 0=最新
	Log       *logfile.Logger

	// OnProgress 可选：每写出一个条目后回调 (已写文件数, 文件总数, 已写字节数, 字节总数)。
	// 总数在预检阶段按版本全部“file”条目统计（files 只数普通文件，bytes 累加
	// entry.Size），与 ExportResult 的 Files/Bytes 终态口径一致。done 值直接取
	// ExportResult，保证单调不减。nil 时不回调，保持旧调用方行为不变。
	OnProgress func(filesDone, filesTotal, bytesDone, bytesTotal int64)

	// OnWarning 可选：每产生一条警告后回调其原文（含 flushSuppressed 在导出
	// 末尾追加的截断汇总行）。回调与 ExportResult.Warnings 一一对应、顺序一致，
	// 调用方可据此实时展示警告；终态以 result.Warnings 为准。nil 时不回调，
	// 保持旧调用方（如浏览器下载路径）行为不变。
	OnWarning func(msg string)

	// queryHook 由本包测试注入块查询计数，生产路径恒为 nil。
	queryHook func(kind string)
}

// ExportResult 汇总一次导出的结果。
//
// Files/Bytes 只统计成功写入 zip 的普通文件（目录与符号链接不计入）。
// Warnings 记录被跳过的非法/未知条目以及元数据异常。
type ExportResult struct {
	Files    int64
	Bytes    int64
	Warnings []string
}

// ExportZip 把指定版本完整写入 w，返回统计结果。
//
// 预检失败（参数为空、索引库不存在、版本不存在、备份目录不可用）在写入
// 任何 zip 字节之前返回 error；块缺失、块哈希不符、整文件哈希不符等数据
// 错误会导致写出中途返回 error。ctx 取消返回 ctx.Err()。
func ExportZip(ctx context.Context, opts ExportOptions, w io.Writer) (ExportResult, error) {
	if ctx == nil {
		return ExportResult{}, errors.New("context 不能为空")
	}
	if w == nil {
		return ExportResult{}, errors.New("导出目标不能为空")
	}
	if err := ctx.Err(); err != nil {
		return ExportResult{}, err
	}

	run, err := newExportRun(ctx, opts)
	if err != nil {
		return ExportResult{}, err
	}
	defer run.close()

	zw := zip.NewWriter(w)
	writeErr := run.write(ctx, zw)
	// 出错也要 Close，让已经写入的条目带上完整大小/CRC；调用方会丢弃
	// 不完整的下载流。
	closeErr := zw.Close()
	run.flushSuppressed()
	if writeErr != nil {
		return run.result, writeErr
	}
	if closeErr != nil {
		return run.result, fmt.Errorf("关闭导出 zip 失败: %w", closeErr)
	}
	return run.result, nil
}

// exportPrefetchBytes 是按卷分组预取的字节预算：一批内最多暂存 64MiB 解压后
// 的块数据，批写完即释放。导出采用双缓冲流水线：后台生产者读批 N+1 与主
// goroutine 写批 N 重叠，任一批数据在写出后立即释放，稳定驻留最多两批，
// 峰值约 2×64MiB（写批 N 与已读好的批 N+1）。
//
// 单文件超过预算时仍会独占一批，因此峰值略高于 2 倍预算，取决于最大单文件
// 大小。
const exportPrefetchBytes = 64 * 1024 * 1024

// 进度回调节流：一批写完后按时间/文件数决定是否上报，避免几万次回调 ×
// SSE 上报风暴。第一个条目与最后一个条目强制上报，保证进度条从 0 起步并在
// 结束前收敛到终态。
const (
	exportProgressMinInterval = 100 * time.Millisecond
	exportProgressMinFiles    = 32
)

// exportPrefetchBudget 是实际使用的批预算。生产恒为 exportPrefetchBytes；
// 本包测试可改小以覆盖多批场景。
var exportPrefetchBudget int64 = exportPrefetchBytes

// exportPrefetchDisabled 仅供本包测试走旧的逐文件 readBlock 路径，用于对拍
// 新旧实现的导出字节是否完全一致；生产恒为 false。
var exportPrefetchDisabled = false

// exportPhysicalSortDisabled 仅供本包测试关闭“按卷内物理偏移排序读取”，
// 用于对拍物理序与 Hash 序两种读法的导出字节是否完全一致；生产恒为 false。
var exportPhysicalSortDisabled = false

// exportPipelineObserver 仅供本包测试观测双缓冲流水线的批次时序：事件名 +
// 从 0 开始的批序号。生产恒为 nil。prepare-* 事件来自后台生产者 goroutine，
// write-* 事件来自主 goroutine，测试实现必须自行加锁；只在批级调用，开销可忽略。
var exportPipelineObserver func(event string, batch int64)

// exportPipelineEvent 触发测试观察者；生产路径只是空判断。
func exportPipelineEvent(event string, batch int64) {
	if exportPipelineObserver != nil {
		exportPipelineObserver(event, batch)
	}
}

// exportRun 汇总一次导出的可变状态。
//
// 双缓冲导出时由两个 goroutine 共享：主 goroutine 负责写 zip 并独占
// result.Files/Bytes 与进度字段；后台生产者只做读（块查询/读卷），可能经
// warnf 追加警告，警告相关状态由 warnMu 保护。底层 blockStore 与
// blockQueryCache 自带互斥，可并发访问。
type exportRun struct {
	db      *index.DB
	taskID  string
	fileSet *index.FileSet
	log     *logfile.Logger

	entries []index.FileLookup
	blocks  *blockStore
	// cache 缓存本次导出读取的块序列与块记录，生命周期与 run 相同。
	cache     *blockQueryCache
	result    ExportResult
	onWarning func(msg string)

	// 进度上报：onProgress 为 nil 时全程不回调；filesTotal/bytesTotal 在预检
	// 阶段按版本全部 file 条目统计，与 ExportResult 的 Files/Bytes 终态口径
	// 一致。progressAt/progressFiles 记录上次回调的时点与文件数，用于按时间/
	// 条目数节流；emitted 保证最后一个条目必调一次终态。
	onProgress    func(filesDone, filesTotal, bytesDone, bytesTotal int64)
	filesTotal    int64
	bytesTotal    int64
	progressAt    time.Time
	progressFiles int64
	emitted       bool

	// warnMu 保护 result.Warnings 与 suppressedWarnings：双缓冲导出时后台
	// 生产者（planFile 的非法路径等）与写 zip 的主 goroutine 都可能产生警告，
	// 必须串行追加，保证回调与 Warnings 一一对应。
	warnMu             sync.Mutex
	suppressedWarnings int
}

// newExportRun 完成参数校验、索引库打开、版本解析与备份目录检查。
func newExportRun(ctx context.Context, opts ExportOptions) (*exportRun, error) {
	if strings.TrimSpace(opts.IndexDir) == "" {
		return nil, errors.New("索引目录不能为空")
	}
	if strings.TrimSpace(opts.TaskID) == "" {
		return nil, errors.New("任务 ID 不能为空")
	}
	if strings.TrimSpace(opts.TargetDir) == "" {
		return nil, errors.New("备份目标目录不能为空")
	}
	if opts.VersionID < 0 {
		return nil, fmt.Errorf("版本 ID %d 无效：不能为负数", opts.VersionID)
	}

	// 与恢复一致：索引库不存在时直接报错，不通过 index.Open 创建空库。
	dbPath := filepath.Join(opts.IndexDir, opts.TaskID+".db")
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("任务 %s 的索引库不存在: %s", opts.TaskID, dbPath)
		}
		return nil, fmt.Errorf("检查索引库失败 %s: %w", dbPath, err)
	}
	db, err := index.Open(dbPath)
	if err != nil {
		return nil, err
	}
	closeDB := func() { _ = db.Close() }

	fileSet, err := resolveExportFileSet(ctx, db, opts.TaskID, opts.VersionID)
	if err != nil {
		closeDB()
		return nil, err
	}
	entries, err := db.ListFileLookupsByFileSet(ctx, fileSet.ID)
	if err != nil {
		closeDB()
		return nil, err
	}
	volumeDir, err := prepareVolumeDir(opts.TargetDir)
	if err != nil {
		closeDB()
		return nil, err
	}

	// filesTotal 只数普通文件，bytesTotal 累加其 Size，与 ExportResult 的
	// Files/Bytes 终态口径一致，保证进度条不会越界或倒退。
	var filesTotal, bytesTotal int64
	for _, entry := range entries {
		if entry.Type != "file" {
			continue
		}
		filesTotal++
		if entry.Size > 0 {
			bytesTotal += entry.Size
		}
	}

	return &exportRun{
		db:         db,
		taskID:     opts.TaskID,
		fileSet:    fileSet,
		log:        opts.Log,
		entries:    entries,
		blocks:     newBlockStore(volumeDir),
		cache:      newBlockQueryCache(opts.queryHook),
		result:     ExportResult{Warnings: []string{}},
		onProgress: opts.OnProgress,
		onWarning:  opts.OnWarning,
		filesTotal: filesTotal,
		bytesTotal: bytesTotal,
	}, nil
}

// resolveExportFileSet 解析目标版本：0 表示最新版本。
func resolveExportFileSet(ctx context.Context, db *index.DB, taskID string, versionID int64) (*index.FileSet, error) {
	if versionID == 0 {
		fileSet, err := db.LatestFileSet(ctx)
		if errors.Is(err, index.ErrNotFound) {
			return nil, fmt.Errorf("任务 %s 没有可导出的版本", taskID)
		}
		if err != nil {
			return nil, err
		}
		return fileSet, nil
	}

	fileSet, err := db.GetFileSet(ctx, versionID)
	if errors.Is(err, index.ErrNotFound) {
		return nil, fmt.Errorf("版本 %d 不存在", versionID)
	}
	if err != nil {
		return nil, err
	}
	return fileSet, nil
}

// close 释放索引库与打开的 dblock 句柄。
func (r *exportRun) close() {
	if r.blocks != nil {
		r.blocks.close()
	}
	if r.db != nil {
		if err := r.db.Close(); err != nil && r.log != nil {
			r.log.Warn("关闭索引库失败: %v", err)
		}
	}
}

// write 按 path 顺序把全部条目写入 zip。
//
// 普通文件采用“按卷分组预取 + 双缓冲流水线”：以整文件为边界分批，后台生产者
// 负责把下一批的唯一块按 dblock 卷分组、按卷顺序读进内存，主 goroutine 同时
// 把当前批按原文件顺序写进 zip。这样磁盘读取（生产者）与 zip 压缩/写出
// （主 goroutine）重叠，消除了旧实现“读完一批再写一批”的磁盘空转。zip 条目
// 的顺序、块顺序与每个块内容都不变，输出与逐文件读取逐字节一致。
//
// 有界交接：jobs 与 results 容量均为 1，任一时刻最多“主 goroutine 正在写的
// 1 批 + 生产者已读好的 1 批”驻留内存，约 2×exportPrefetchBudget。
// 目录、符号链接等小条目不能进入预读通道（它们要按序写 zip），仍在主
// goroutine 处理；它们会打断连续文件段，但不会阻塞已经发送的预读批。
func (r *exportRun) write(ctx context.Context, zw *zip.Writer) error {
	started := time.Now()
	r.info("[导出] 版本 %d（%s），共 %d 个条目", r.fileSet.ID, r.fileSet.Timestamp, len(r.entries))
	// 入口先上报一次带真实总数的 0/0，让状态页立刻从“未知总量”切到可见
	// 进度条；此后 done 取 r.result，单调不减。
	r.reportProgress(true)

	if exportPrefetchDisabled {
		for _, entry := range r.entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := taskpause.Wait(ctx); err != nil {
				return err
			}
			if err := r.writeEntry(ctx, zw, entry); err != nil {
				return err
			}
			r.reportProgress(false)
		}
		// 最后一个条目写完强制上报终态。
		r.reportProgress(true)
		return r.finishWrite(started)
	}

	// 先按原逻辑切段：连续文件批 + 单个非文件条目。段只记录 r.entries 的
	// 半开区间，不复制条目。
	segments := r.sliceSegments()

	jobs := make(chan exportBatchJob, 1)
	results := make(chan exportBatchResult, 1)
	pipeCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.runBatchProducer(pipeCtx, jobs, results)
	}()
	// 清理顺序：先取消（唤醒阻塞在 channel 上的生产者），再关 jobs 并等待，
	// 保证主 goroutine 返回前生产者一定已退出，不会在 zip writer 被回收后
	// 继续使用 run 状态。生产者只读块、不写 zip，取消是安全的。
	defer func() {
		cancel()
		close(jobs)
		wg.Wait()
	}()

	next := 0
	// pipeErr 返回对外暴露的取消错误：优先父 ctx.Err()（保持原有“取消返回
	// ctx.Err()”的语义，含 DeadlineExceeded），其次内部管道的取消。
	pipeErr := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return pipeCtx.Err()
	}
	// sendNextFileBatch 发送下一个文件批；非文件段跳过（它们不进预读通道）。
	sendNextFileBatch := func() (bool, error) {
		for next < len(segments) && segments[next].nonFile {
			next++
		}
		if next >= len(segments) {
			return false, nil
		}
		seg := segments[next]
		next++
		select {
		case jobs <- exportBatchJob{entries: r.entries[seg.filesStart:seg.filesEnd], index: seg.batch}:
			return true, nil
		case <-pipeCtx.Done():
			return false, pipeErr()
		}
	}
	// receiveBatch 等待生产者交回一批已读好的数据。
	receiveBatch := func() (*preparedBatch, error) {
		select {
		case res := <-results:
			if res.err != nil {
				return nil, res.err
			}
			return res.prepared, nil
		case <-pipeCtx.Done():
			return nil, pipeErr()
		}
	}

	// 预读第一批；此后每写一批前先发送下一批，实现“写批 N 时读批 N+1”。
	var pending *preparedBatch
	havePending := false
	if ok, err := sendNextFileBatch(); err != nil {
		return err
	} else if ok {
		prepared, err := receiveBatch()
		if err != nil {
			return err
		}
		pending, havePending = prepared, true
	}

	for si := 0; si < len(segments); si++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return err
		}
		seg := segments[si]
		if seg.nonFile {
			// 非文件条目按原位置写出；不增加 files/bytes，但仍按时间节流上报
			// 一次，让仅含目录/符号链接的版本也有可见进度。
			if err := r.writeEntry(ctx, zw, seg.entry); err != nil {
				return err
			}
			r.reportProgress(false)
			continue
		}
		if !havePending {
			// 切段与发送顺序一致，正常不会发生；防御性报错避免静默丢数据。
			return errors.New("导出流水线内部错误：文件批未就绪")
		}
		prepared := pending
		pending, havePending = nil, false

		// 先发送下一批，让生产者在主 goroutine 写当前批时开始读下一批。
		ok, err := sendNextFileBatch()
		if err != nil {
			return err
		}
		exportPipelineEvent("write-start", seg.batch)
		if err := r.writePrepared(ctx, zw, prepared); err != nil {
			return err
		}
		exportPipelineEvent("write-done", seg.batch)
		if ok {
			prepared, err := receiveBatch()
			if err != nil {
				return err
			}
			pending, havePending = prepared, true
		}
	}
	// 最后一个条目写完强制上报终态（空版本也已由入口的 0/0 覆盖）。
	r.reportProgress(true)

	return r.finishWrite(started)
}

// exportSegment 是导出流水线的一段：连续文件批（r.entries 的半开区间）或单个
// 非文件条目。非文件条目不进预读通道，由主 goroutine 按序写出。
type exportSegment struct {
	filesStart int
	filesEnd   int
	nonFile    bool
	entry      index.FileLookup
	batch      int64 // 文件批序号，从 0 开始；仅用于测试观察时序
}

// exportBatchJob 是交给后台生产者的一批文件条目。
type exportBatchJob struct {
	entries []index.FileLookup
	index   int64
}

// exportBatchResult 是生产者交回的一批已读好的数据或错误。
type exportBatchResult struct {
	prepared *preparedBatch
	err      error
}

// sliceSegments 按原“整文件为边界 + 字节预算”的规则把 r.entries 切成流水线
// 段：连续文件归入同一批，非文件条目单独成段。单文件超过预算时独占一批，
// 不拆文件（一个文件的所有块必须同批）。
func (r *exportRun) sliceSegments() []exportSegment {
	segments := make([]exportSegment, 0, len(r.entries))
	var (
		batchStart int
		batchBytes int64
		batch      int64
		inBatch    bool
	)
	flush := func(end int) {
		if !inBatch {
			return
		}
		segments = append(segments, exportSegment{
			filesStart: batchStart, filesEnd: end, batch: batch,
		})
		batch++
		inBatch = false
		batchBytes = 0
	}

	for i, entry := range r.entries {
		if entry.Type != "file" {
			flush(i)
			segments = append(segments, exportSegment{nonFile: true, entry: entry})
			continue
		}
		size := entry.Size
		if size < 0 {
			size = 0
		}
		if inBatch && batchBytes+size > exportPrefetchBudget {
			flush(i)
		}
		if !inBatch {
			batchStart = i
			inBatch = true
		}
		batchBytes += size
	}
	flush(len(r.entries))
	return segments
}

// runBatchProducer 是双缓冲流水线的后台生产者：从 jobs 取文件批，只做读
// （planFile → 批量块记录 → 物理序排序 → readBlock），不碰 zip writer。
// ctx 取消、jobs 关闭或任一批准备失败时退出；失败时把错误交给消费者后退出，
// 由消费者 cancel 唤醒。
func (r *exportRun) runBatchProducer(ctx context.Context, jobs <-chan exportBatchJob, results chan<- exportBatchResult) {
	for {
		var job exportBatchJob
		select {
		case <-ctx.Done():
			return
		case next, ok := <-jobs:
			if !ok {
				return
			}
			job = next
		}

		exportPipelineEvent("prepare-start", job.index)
		prepared, err := r.prepareBatch(ctx, job.entries)
		if err != nil {
			select {
			case results <- exportBatchResult{err: err}:
			case <-ctx.Done():
			}
			return
		}
		exportPipelineEvent("prepare-done", job.index)
		select {
		case results <- exportBatchResult{prepared: prepared}:
		case <-ctx.Done():
			return
		}
	}
}

// preparedBatch 是一批已读入内存、可直接写 zip 的数据。
// plans 顺序 = batch 内文件原始顺序；prefetched 是 blockID->解压后块数据。
type preparedBatch struct {
	plans      []*plannedFile
	prefetched map[int64][]byte
}

// prepareBatch 只做读：planFile → 批量 primeBlocks → 取 block 记录 → 按
// (VolumeID, 物理偏移, Hash) 排序 → 逐个 readBlock 填 prefetched。返回
// preparedBatch，不碰 zip writer；由后台生产者调用。
func (r *exportRun) prepareBatch(ctx context.Context, batch []index.FileLookup) (*preparedBatch, error) {
	plans := make([]*plannedFile, 0, len(batch))
	// 按 block ID 去重；同一块可能被多个文件引用（相同内容）。
	// blockIDs 收集本批所有唯一 block ID，规划完成后一次批量查询，
	// 避免逐块 GetBlock（64MB/1MiB 约 64 次点查）。
	unique := make(map[int64]*exportPrefetchBlock)
	blockIDs := make([]int64, 0, len(batch)*2)
	for _, entry := range batch {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return nil, err
		}
		plan, err := r.planFile(ctx, entry)
		if err != nil {
			return nil, err
		}
		if plan == nil {
			continue // 非法路径等已跳过并告警
		}
		plans = append(plans, plan)
		for _, ref := range plan.blocks {
			if _, exists := unique[ref.BlockID]; exists {
				continue
			}
			// 占位：block 记录稍后由 primeBlocks 批量填入。
			unique[ref.BlockID] = &exportPrefetchBlock{path: entry.Path}
			blockIDs = append(blockIDs, ref.BlockID)
		}
	}

	// 批量载入块记录；缺失的 ID 不进缓存，后续 block() 仍按原 ErrNotFound
	// 语义报错（见下方读取循环）。
	if len(blockIDs) > 0 {
		if err := r.cache.primeBlocks(ctx, r.db, blockIDs); err != nil {
			return nil, err
		}
		// 逐块取记录（命中缓存，不再访问 DB），保持与逐条 GetBlock 相同的
		// 错误文案与触发条件。
		for id, task := range unique {
			block, err := r.cache.block(ctx, r.db, id)
			if err != nil {
				return nil, fmt.Errorf("读取文件 %s 的块记录 %d 失败: %w", task.path, id, err)
			}
			task.block = block
		}
	}

	// 按 (VolumeID, 物理偏移) 排序，让同卷块按卷内物理顺序连续读取，
	// 减少机械盘在同一卷内来回 seek。物理偏移取不到时该块按 0 处理，
	// 最终排序仍按 (VolumeID, Hash) 稳定退化（见 fallback 判断）。
	//
	// 写回仍按文件原始块顺序（见下面的 commitFile），卷内读取顺序不影响
	// zip 输出字节。
	tasks := make([]*exportPrefetchBlock, 0, len(unique))
	physicalSort := !exportPhysicalSortDisabled
	for _, task := range unique {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return nil, err
		}
		// 物理偏移只用于排序，获取失败不影响读取；缺卷/缺块的错误仍由
		// 后面的 readBlock 按原语义报出。
		if physicalSort {
			task.offset, _ = r.blockDataOffset(ctx, task.block)
		} else {
			task.offset = 0
		}
		tasks = append(tasks, task)
	}
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].block.VolumeID != tasks[j].block.VolumeID {
			return tasks[i].block.VolumeID < tasks[j].block.VolumeID
		}
		if tasks[i].offset != tasks[j].offset {
			return tasks[i].offset < tasks[j].offset
		}
		return tasks[i].block.Hash < tasks[j].block.Hash
	})

	prefetched := make(map[int64][]byte, len(tasks))
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return nil, err
		}
		data, err := r.blocks.readBlock(ctx, r.db, task.block)
		if err != nil {
			return nil, fmt.Errorf("导出文件 %s 失败: %w", task.path, err)
		}
		prefetched[task.block.ID] = data
	}

	return &preparedBatch{plans: plans, prefetched: prefetched}, nil
}

// writePrepared 只做写：遍历 prepared.plans，按原文件顺序调用 commitFile 并
// 按节流上报进度，最后释放暂存数据。由主 goroutine 调用，独占 zip writer。
func (r *exportRun) writePrepared(ctx context.Context, zw *zip.Writer, prepared *preparedBatch) error {
	for _, plan := range prepared.plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return err
		}
		if err := r.commitFile(ctx, zw, plan, prepared.prefetched); err != nil {
			return err
		}
		// 每个文件写出后按节流上报，避免单批包含全部文件时进度条一直 0、
		// 结束时才突然拉满。
		r.reportProgress(false)
	}

	// 批结束即释放暂存数据，不跨批持有。
	prepared.prefetched = nil
	return nil
}

// reportProgress 在写完一个条目后按需回调进度。force=true 用于第一个条目与
// 最后一个条目；其余按 exportProgressMinFiles 文件或 exportProgressMinInterval
// 时间节流。done 值取 r.result，天然单调不减。
func (r *exportRun) reportProgress(force bool) {
	if r.onProgress == nil {
		return
	}
	now := time.Now()
	if !force && r.emitted &&
		r.result.Files-r.progressFiles < exportProgressMinFiles &&
		now.Sub(r.progressAt) < exportProgressMinInterval {
		return
	}
	r.progressAt = now
	r.progressFiles = r.result.Files
	r.emitted = true
	r.onProgress(r.result.Files, r.filesTotal, r.result.Bytes, r.bytesTotal)
}

// finishWrite 收尾：写完成日志。
func (r *exportRun) finishWrite(started time.Time) error {
	elapsed := time.Since(started)
	if elapsed < 0 {
		elapsed = 0
	}
	r.info("[%s] 导出完成 — %d files, 用时 %s", r.taskID, r.result.Files, formatElapsed(elapsed))
	return nil
}

// plannedFile 是一个待写文件的“计划”：已经解析好路径/元数据/块序列，块
// 数据稍后由预取阶段填充。batch 内按 r.entries 的原始顺序保存。
type plannedFile struct {
	entry    index.FileLookup
	rel      string
	meta     fsutil.Meta
	blockSet *index.BlockSet
	blocks   []index.BlockSetEntry
}

// exportPrefetchBlock 是批内一个唯一块的预取任务。按 (VolumeID, 物理偏移)
// 排序后依次读取，使同一卷的块按卷内物理顺序命中 blockStore 的卷句柄 LRU；
// 拿不到物理偏移时回退到 Hash 排序。
type exportPrefetchBlock struct {
	block  *index.Block
	path   string // 首个引用它的文件路径，用于保持错误文案与旧实现一致
	offset int64  // 块在 dblock zip 内的物理数据偏移，仅排序用
}

// blockDataOffset 返回块在 dblock zip 内的物理数据偏移，用于按卷内物理顺序
// 读取。导出包与 blockstore 同属 restore 包，这里直接复用它的卷记录缓存与
// openVolumeLocked，不修改 blockstore.go：卷打开后从 entries 取 *zip.File 的
// DataOffset（archive/zip 会在 File 上缓存结果，重复取很便宜）。
//
// 卷打不开、条目缺失或 DataOffset 报错时返回 (0, false)，调用方据此整体回退
// 到 Hash 排序；缺卷/缺块的真实错误仍由后续 readBlock 按原语义报出，不改变
// 错误文案与触发条件。
func (r *exportRun) blockDataOffset(ctx context.Context, block *index.Block) (int64, bool) {
	if block == nil || block.VolumeID <= 0 {
		return 0, false
	}
	s := r.blocks
	s.mu.Lock()
	defer s.mu.Unlock()

	volume, err := s.volumeRecordLocked(ctx, r.db, block.VolumeID)
	if err != nil {
		return 0, false
	}
	opened, err := s.openVolumeLocked(volume.Name)
	if err != nil {
		return 0, false
	}
	entry, ok := opened.entries[block.Hash]
	if !ok {
		return 0, false
	}
	offset, err := entry.DataOffset()
	if err != nil {
		return 0, false
	}
	return offset, true
}

// planFile 解析一个文件条目并读取其块序列，但不读取块数据。返回 nil 表示该
// 条目被跳过（非法路径），错误语义与 writeFile 前置检查一致。
func (r *exportRun) planFile(ctx context.Context, entry index.FileLookup) (*plannedFile, error) {
	rel, err := normalizeExportPath(entry.Path)
	if err != nil {
		r.warnf("导出路径 %q 非法，已跳过: %v", entry.Path, err)
		return nil, nil
	}
	meta, metaErr := parseMeta(entry.MetaJSON)
	if metaErr != nil {
		r.warnf("解析 %q 的元数据失败，使用默认元数据: %v", entry.Path, metaErr)
	}

	plan := &plannedFile{entry: entry, rel: rel, meta: meta}
	if entry.BlocksetID == 0 {
		return plan, nil
	}
	blockSet, err := r.cache.blockSet(ctx, r.db, entry.BlocksetID)
	if err != nil {
		return nil, fmt.Errorf("读取文件 %s 的块序列 %d 失败: %w", entry.Path, entry.BlocksetID, err)
	}
	if entry.Size != blockSet.Length {
		r.warnf("文件 %s 的索引大小 %d 与块序列长度 %d 不一致", entry.Path, entry.Size, blockSet.Length)
	}
	plan.blockSet = blockSet
	if blockSet.Length == 0 {
		return plan, nil
	}
	entries, err := r.cache.blockSetEntries(ctx, r.db, blockSet.ID)
	if err != nil {
		return nil, fmt.Errorf("读取块序列 %d 的块列表失败: %w", blockSet.ID, err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("块序列 %d 的长度为 %d，但没有任何块记录", blockSet.ID, blockSet.Length)
	}
	plan.blocks = entries
	return plan, nil
}

// commitFile 用预取数据写出一个文件：zip.CreateHeader、hasher、长度与全哈希
// 校验等逻辑与旧 writeFile 完全一致，只是块数据来自 prefetched map。
func (r *exportRun) commitFile(ctx context.Context, zw *zip.Writer, plan *plannedFile, prefetched map[int64][]byte) error {
	entry := plan.entry
	header := &zip.FileHeader{Name: plan.rel, Method: zip.Deflate}
	header.SetMode(exportPerm(plan.meta, 0o644))
	exportSetMtime(header, plan.meta, entry)
	writer, err := zw.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("写入文件条目 %s 失败: %w", entry.Path, err)
	}

	if entry.BlocksetID == 0 {
		if entry.Size > 0 {
			return fmt.Errorf("文件 %s 的大小为 %d 但缺少块序列，无法导出", entry.Path, entry.Size)
		}
		r.result.Files++
		return nil
	}

	blockSet := plan.blockSet
	if blockSet.Length == 0 {
		if blockSet.FullHash != "" {
			emptySum := sha256.Sum256(nil)
			actual := base64.RawURLEncoding.EncodeToString(emptySum[:])
			if actual != blockSet.FullHash {
				return fmt.Errorf("文件 %s 内容校验失败：期望 %s，实际 %s", entry.Path, blockSet.FullHash, actual)
			}
		}
		r.result.Files++
		return nil
	}

	hasher := sha256.New()
	out := io.MultiWriter(writer, hasher)
	var written int64
	for _, blockSetEntry := range plan.blocks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return err
		}
		data, ok := prefetched[blockSetEntry.BlockID]
		if !ok {
			// 边界回退：预取阶段没有该块时按旧路径补读（兼容未来扩展）。
			block, err := r.cache.block(ctx, r.db, blockSetEntry.BlockID)
			if err != nil {
				return fmt.Errorf("读取文件 %s 的块记录 %d 失败: %w", entry.Path, blockSetEntry.BlockID, err)
			}
			data, err = r.blocks.readBlock(ctx, r.db, block)
			if err != nil {
				return fmt.Errorf("导出文件 %s 失败: %w", entry.Path, err)
			}
		}
		if _, err := out.Write(data); err != nil {
			return fmt.Errorf("写入文件 %s 失败: %w", entry.Path, err)
		}
		written += int64(len(data))
	}

	if written != blockSet.Length {
		return fmt.Errorf("文件 %s 的块序列 %d 长度 %d 与实际块总大小 %d 不一致",
			entry.Path, blockSet.ID, blockSet.Length, written)
	}
	if actual := base64.RawURLEncoding.EncodeToString(hasher.Sum(nil)); actual != blockSet.FullHash {
		return fmt.Errorf("文件 %s 内容校验失败：期望 %s，实际 %s", entry.Path, blockSet.FullHash, actual)
	}

	r.result.Files++
	r.result.Bytes += written
	return nil
}

// writeEntry 分派一个版本条目。非法/未知条目跳过并告警；块或哈希错误返回
// error 中断导出。
func (r *exportRun) writeEntry(ctx context.Context, zw *zip.Writer, entry index.FileLookup) error {
	rel, err := normalizeExportPath(entry.Path)
	if err != nil {
		r.warnf("导出路径 %q 非法，已跳过: %v", entry.Path, err)
		return nil
	}

	meta, metaErr := parseMeta(entry.MetaJSON)
	if metaErr != nil {
		r.warnf("解析 %q 的元数据失败，使用默认元数据: %v", entry.Path, metaErr)
	}

	switch entry.Type {
	case "dir":
		return r.writeDir(zw, rel, entry, meta)
	case "symlink":
		return r.writeSymlink(zw, rel, entry, meta)
	case "file":
		return r.writeFile(ctx, zw, rel, entry, meta)
	default:
		r.warnf("条目 %q 的类型 %q 未知，已跳过", entry.Path, entry.Type)
		return nil
	}
}

// writeDir 写入目录条目（名称以 "/" 结尾）。
func (r *exportRun) writeDir(zw *zip.Writer, rel string, entry index.FileLookup, meta fsutil.Meta) error {
	header := &zip.FileHeader{Name: rel + "/", Method: zip.Store}
	header.SetMode(os.ModeDir | exportPerm(meta, 0o755))
	exportSetMtime(header, meta, entry)
	if _, err := zw.CreateHeader(header); err != nil {
		return fmt.Errorf("写入目录条目 %s 失败: %w", entry.Path, err)
	}
	return nil
}

// writeSymlink 写入符号链接条目：条目内容就是链接目标，mode 带 ModeSymlink。
func (r *exportRun) writeSymlink(zw *zip.Writer, rel string, entry index.FileLookup, meta fsutil.Meta) error {
	if entry.LinkTarget == "" {
		r.warnf("符号链接 %s 缺少目标，已跳过", entry.Path)
		return nil
	}
	header := &zip.FileHeader{Name: rel, Method: zip.Store}
	header.SetMode(os.ModeSymlink | exportPerm(meta, 0o777))
	exportSetMtime(header, meta, entry)
	writer, err := zw.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("写入符号链接条目 %s 失败: %w", entry.Path, err)
	}
	if _, err := io.WriteString(writer, entry.LinkTarget); err != nil {
		return fmt.Errorf("写入符号链接 %s 的目标失败: %w", entry.Path, err)
	}
	return nil
}

// writeFile 写入普通文件：按 blockset 顺序读取并校验每个块，再校验整文件
// SHA256。空文件写空条目；大小非 0 但没有 blockset 的异常记录写入空条目
// 并告警。
func (r *exportRun) writeFile(ctx context.Context, zw *zip.Writer, rel string, entry index.FileLookup, meta fsutil.Meta) error {
	header := &zip.FileHeader{Name: rel, Method: zip.Deflate}
	header.SetMode(exportPerm(meta, 0o644))
	exportSetMtime(header, meta, entry)
	writer, err := zw.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("写入文件条目 %s 失败: %w", entry.Path, err)
	}

	if entry.BlocksetID == 0 {
		if entry.Size > 0 {
			// 与恢复一致：非空文件缺少块序列属于索引损坏，不能静默导出空文件。
			return fmt.Errorf("文件 %s 的大小为 %d 但缺少块序列，无法导出", entry.Path, entry.Size)
		}
		r.result.Files++
		return nil
	}

	blockSet, err := r.cache.blockSet(ctx, r.db, entry.BlocksetID)
	if err != nil {
		return fmt.Errorf("读取文件 %s 的块序列 %d 失败: %w", entry.Path, entry.BlocksetID, err)
	}
	if entry.Size != blockSet.Length {
		r.warnf("文件 %s 的索引大小 %d 与块序列长度 %d 不一致", entry.Path, entry.Size, blockSet.Length)
	}
	if blockSet.Length == 0 {
		if blockSet.FullHash != "" {
			emptySum := sha256.Sum256(nil)
			actual := base64.RawURLEncoding.EncodeToString(emptySum[:])
			if actual != blockSet.FullHash {
				return fmt.Errorf("文件 %s 内容校验失败：期望 %s，实际 %s", entry.Path, blockSet.FullHash, actual)
			}
		}
		r.result.Files++
		return nil
	}

	entries, err := r.cache.blockSetEntries(ctx, r.db, blockSet.ID)
	if err != nil {
		return fmt.Errorf("读取块序列 %d 的块列表失败: %w", blockSet.ID, err)
	}
	if len(entries) == 0 {
		return fmt.Errorf("块序列 %d 的长度为 %d，但没有任何块记录", blockSet.ID, blockSet.Length)
	}

	hasher := sha256.New()
	out := io.MultiWriter(writer, hasher)

	var written int64
	for _, blockSetEntry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return err
		}
		block, err := r.cache.block(ctx, r.db, blockSetEntry.BlockID)
		if err != nil {
			return fmt.Errorf("读取文件 %s 的块记录 %d 失败: %w", entry.Path, blockSetEntry.BlockID, err)
		}
		data, err := r.blocks.readBlock(ctx, r.db, block)
		if err != nil {
			return fmt.Errorf("导出文件 %s 失败: %w", entry.Path, err)
		}
		if _, err := out.Write(data); err != nil {
			return fmt.Errorf("写入文件 %s 失败: %w", entry.Path, err)
		}
		written += int64(len(data))
	}

	if written != blockSet.Length {
		return fmt.Errorf("文件 %s 的块序列 %d 长度 %d 与实际块总大小 %d 不一致",
			entry.Path, blockSet.ID, blockSet.Length, written)
	}
	if actual := base64.RawURLEncoding.EncodeToString(hasher.Sum(nil)); actual != blockSet.FullHash {
		return fmt.Errorf("文件 %s 内容校验失败：期望 %s，实际 %s", entry.Path, blockSet.FullHash, actual)
	}

	r.result.Files++
	r.result.Bytes += written
	return nil
}

// exportPerm 返回条目的权限位；元数据缺失或为 0 时使用默认值。
func exportPerm(meta fsutil.Meta, fallback os.FileMode) os.FileMode {
	if meta.Mode != 0 {
		return os.FileMode(meta.Mode).Perm()
	}
	return fallback
}

// exportSetMtime 写入修改时间。优先使用 meta.mtime_ns，缺失时退回清单的
// mtime_ns；zip 的扩展时间戳会保留秒级精度的绝对时间。
func exportSetMtime(header *zip.FileHeader, meta fsutil.Meta, entry index.FileLookup) {
	mtimeNS := meta.MtimeNS
	if mtimeNS == 0 {
		mtimeNS = entry.MtimeNS
	}
	if mtimeNS > 0 {
		header.Modified = time.Unix(0, mtimeNS)
	}
}

// normalizeExportPath 校验 zip 条目名：先按平台规范化反斜杠（Windows 视为
// 分隔符、Linux 保留为文件名字符），再要求 "/" 分隔的相对路径，拒绝
// 空段、"."/".."、绝对路径与盘符。zip 是跨平台归档，这里不套用当前平台的
// 保留名规则，避免导出其他系统备份时丢失合法条目。
func normalizeExportPath(path string) (string, error) {
	if path == "" {
		return "", errors.New("路径不能为空")
	}
	if strings.ContainsRune(path, 0) {
		return "", errors.New("路径包含 NUL 字符")
	}
	path = fsutil.NormalizeArchiveName(path)
	if strings.HasPrefix(path, "/") {
		return "", errors.New("路径不能是绝对路径")
	}
	if fsutil.HasDriveLetter(path) {
		return "", errors.New("路径不能包含盘符")
	}

	segments := strings.Split(path, "/")
	for _, segment := range segments {
		switch segment {
		case "":
			return "", errors.New("路径包含空段")
		case ".":
			return "", errors.New("路径包含 \".\" 段")
		case "..":
			return "", errors.New("路径包含 \"..\" 段")
		}
	}
	return strings.Join(segments, "/"), nil
}

// warnf 记录一条警告并写 WARN 日志；超过上限后只累计计数，由
// flushSuppressed 输出一条汇总提示。生产者与主 goroutine 并发调用，用 warnMu
// 保证 result.Warnings 与回调顺序一致。
func (r *exportRun) warnf(format string, args ...any) {
	r.warnMu.Lock()
	defer r.warnMu.Unlock()
	if len(r.result.Warnings) >= maxReportItems {
		r.suppressedWarnings++
		return
	}
	r.emitWarningLocked(fmt.Sprintf(format, args...))
}

// emitWarning 把一条警告写入结果并同步回调；回调与 Warnings 一一对应。
func (r *exportRun) emitWarning(msg string) {
	r.warnMu.Lock()
	defer r.warnMu.Unlock()
	r.emitWarningLocked(msg)
}

// emitWarningLocked 是 emitWarning 的实现；调用方持有 warnMu。
func (r *exportRun) emitWarningLocked(msg string) {
	r.result.Warnings = append(r.result.Warnings, msg)
	if r.onWarning != nil {
		r.onWarning(msg)
	}
	if r.log != nil {
		r.log.Warn("%s", msg)
	}
}

// flushSuppressed 追加截断提示并写汇总日志。
func (r *exportRun) flushSuppressed() {
	r.warnMu.Lock()
	suppressed := r.suppressedWarnings
	if suppressed == 0 {
		r.warnMu.Unlock()
		return
	}
	r.emitWarningLocked(fmt.Sprintf("另有 %d 条警告未显示（仅保留前 %d 条，详见日志）",
		suppressed, maxReportItems))
	r.warnMu.Unlock()
	if r.log != nil {
		r.log.Warn("导出警告过多：%d 条未进入报告（仅保留前 %d 条）",
			suppressed, maxReportItems)
	}
}

// info 写 INFO 日志；Log 为 nil 时忽略。
func (r *exportRun) info(format string, args ...any) {
	if r.log != nil {
		r.log.Info(format, args...)
	}
}
