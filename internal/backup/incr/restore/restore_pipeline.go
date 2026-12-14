package restore

// 本文件实现增量恢复的双缓冲流水线。
//
// 旧实现逐块串行：读一个块、写一个块，磁盘读取与目标文件写入完全串行，
// 大版本恢复时磁盘经常空转。新实现以“若干完整文件”为一批（块数据总和不超过
// restorePrefetchBudget），后台生产者按 (VolumeID, 卷内物理偏移) 顺序预读下一
// 批的唯一块，主 goroutine 同时把当前批按每个文件 blocksetentry 的原始 idx
// 顺序写进目标文件，使“读批 N+1”与“写批 N”重叠。
//
// 与导出流水线的关键差异：恢复写的是目标目录里的多个文件，每个文件有自己的
// 临时文件、SHA256、fsync、原子改名、元数据与冲突处理。因此批的边界按文件
// 划分，生产者只做只读预取（规划块序列 + 读块），全部会修改目标目录或报告
// 状态的逻辑（冲突策略、大小写冲突、目录改名映射、进度、告警、错误）仍由
// 消费者按原始条目顺序执行，保证输出与串行旧路径逐字节一致。
//
// 有界交接：jobs 与 results 容量均为 1，任一时刻最多“消费者正在写的 1 批 +
// 生产者已读好的 1 批”驻留内存，约 2×restorePrefetchBudget。单文件超过预算
// 时独占一批，峰值略高，取决于最大单文件大小。

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/taskpause"
)

// restorePrefetchBytes 是按文件分批的字节预算：一批内最多暂存这么多解压后
// 的块数据，批写完即释放。生产恒为 64MiB；本包测试可改小以覆盖多批场景。
const restorePrefetchBytes = 64 * 1024 * 1024

var (
	// restorePrefetchBudget 是实际使用的批预算。生产恒为 restorePrefetchBytes。
	restorePrefetchBudget int64 = restorePrefetchBytes

	// restorePrefetchDisabled 仅供本包测试走旧的逐块串行路径，用于对拍新旧
	// 实现的恢复结果是否完全一致；生产恒为 false。
	restorePrefetchDisabled = false

	// restorePhysicalSortDisabled 仅供本包测试关闭“按卷内物理偏移排序读取”，
	// 用于对拍物理序与 Hash 序两种读法的恢复结果是否完全一致；生产恒为 false。
	restorePhysicalSortDisabled = false

	// restorePipelineObserver 仅供本包测试观测双缓冲流水线的批次时序：事件名 +
	// 从 0 开始的批序号。生产恒为 nil。prepare-* 事件来自后台生产者 goroutine，
	// write-* 事件来自主 goroutine，测试实现必须自行加锁。
	restorePipelineObserver func(event string, batch int64)

	// restoreReadObserver 仅供本包测试观测块读取顺序：块所属卷 ID 与卷内物理
	// 数据偏移。生产恒为 nil，由生产者 goroutine 在每次 readBlock 前调用。
	restoreReadObserver func(volumeID, offset int64)
)

// restorePipelineEvent 触发测试观察者；生产路径只是空判断。
func restorePipelineEvent(event string, batch int64) {
	if restorePipelineObserver != nil {
		restorePipelineObserver(event, batch)
	}
}

// restoreSegment 是恢复流水线的一段：连续文件批（r.entries 的半开区间）或
// 单个非文件条目。非文件条目（目录/符号链接）不进预读通道，由消费者按序处理。
type restoreSegment struct {
	filesStart int
	filesEnd   int
	nonFile    bool
	entry      index.FileLookup
	batch      int64 // 文件批序号，从 0 开始；仅用于测试观察时序
}

// restoreBatchJob 是交给后台生产者的一批文件条目。
type restoreBatchJob struct {
	entries []index.FileLookup
	index   int64
}

// restoreBatchResult 是生产者交回的一批已预读数据或致命错误。
type restoreBatchResult struct {
	prepared *preparedRestoreBatch
	err      error
}

// preparedRestoreBatch 是一批已预读、可交给消费者写文件的数据。
// files 顺序 = 批内文件原始顺序。
type preparedRestoreBatch struct {
	files []*preparedRestoreFile
}

// preparedRestoreFile 是一个文件的预读结果。
//
// prefetched 是 blockID->解压后块数据，按批内唯一块去重；err 是该文件在预读
// 阶段遇到的块级错误（原始错误，由消费者按“恢复文件 X 失败”包装）。路径非法的
// 条目不做预读（prefetched/err 均为 nil），由消费者按原顺序跳过并告警。
type preparedRestoreFile struct {
	entry      index.FileLookup
	prefetched map[int64][]byte
	err        error
}

// sliceRestoreSegments 按“整文件为边界 + 字节预算”把 r.entries 切成流水线段：
// 连续文件归入同一批，非文件条目单独成段。单文件超过预算时独占一批，不拆文件
// （一个文件的所有块必须同批，才能一次预读完整文件）。
func (r *restoreRun) sliceRestoreSegments() []restoreSegment {
	segments := make([]restoreSegment, 0, len(r.entries))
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
		segments = append(segments, restoreSegment{
			filesStart: batchStart, filesEnd: end, batch: batch,
		})
		batch++
		inBatch = false
		batchBytes = 0
	}

	for i, entry := range r.entries {
		if entry.Type != "file" {
			flush(i)
			segments = append(segments, restoreSegment{nonFile: true, entry: entry})
			continue
		}
		size := entry.Size
		if size < 0 {
			size = 0
		}
		if inBatch && batchBytes+size > restorePrefetchBudget {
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

// runRestoreBatchProducer 是双缓冲流水线的后台生产者：从 jobs 取文件批，只做
// 读（规划块序列 → 批量块记录 → 物理序排序 → readBlock），不碰目标目录。
// ctx 取消、jobs 关闭或任一批准备出现致命错误时退出；致命错误交给消费者后
// 退出，由消费者的 cancel 唤醒。
func (r *restoreRun) runRestoreBatchProducer(ctx context.Context, jobs <-chan restoreBatchJob, results chan<- restoreBatchResult) {
	for {
		var job restoreBatchJob
		select {
		case <-ctx.Done():
			return
		case next, ok := <-jobs:
			if !ok {
				return
			}
			job = next
		}

		restorePipelineEvent("prepare-start", job.index)
		prepared, err := r.prepareRestoreBatch(ctx, job.entries)
		if err != nil {
			select {
			case results <- restoreBatchResult{err: err}:
			case <-ctx.Done():
			}
			return
		}
		restorePipelineEvent("prepare-done", job.index)
		select {
		case results <- restoreBatchResult{prepared: prepared}:
		case <-ctx.Done():
			return
		}
	}
}

// restorePrefetchBlock 是批内一个唯一块的预读任务。按 (VolumeID, 物理偏移)
// 排序后依次读取，使同一卷的块按卷内物理顺序命中 blockStore 的卷句柄 LRU。
type restorePrefetchBlock struct {
	block  *index.Block
	offset int64 // 块在 dblock zip 内的物理数据偏移，仅排序用
}

// prepareRestoreBatch 只做读：逐文件规划块序列，收集本批唯一块，批量载入块
// 记录，按 (VolumeID, 物理偏移, Hash) 排序后逐个 readBlock 填 prefetched。
//
// 块级错误（块记录缺失、块损坏、哈希不符）不终止整批，而是记录到对应文件，
// 让消费者按“单个文件失败、其余继续”的既有语义处理；只有 ctx 取消、暂停取消
// 与索引库级错误才作为致命错误返回。
func (r *restoreRun) prepareRestoreBatch(ctx context.Context, batch []index.FileLookup) (*preparedRestoreBatch, error) {
	prepared := &preparedRestoreBatch{files: make([]*preparedRestoreFile, 0, len(batch))}
	unique := make(map[int64]*restorePrefetchBlock, len(batch)*2)
	blockIDs := make([]int64, 0, len(batch)*2)
	// fileBlocks[i] 是 batch[i] 的块 ID 顺序；filePlanned[i] 表示该文件已完成
	// 规划、需要填充预读数据。
	fileBlocks := make([][]int64, len(batch))
	filePlanned := make([]bool, len(batch))

	for i, entry := range batch {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return nil, err
		}
		// 每个条目都追加一个 preparedRestoreFile，保证 files[i] 与 batch[i] 对齐。
		prepared.files = append(prepared.files, &preparedRestoreFile{entry: entry})
		if entry.Type != "file" {
			continue
		}
		if _, err := normalizeRelPath(entry.Path); err != nil {
			// 路径非法：生产者不告警，交给消费者按原顺序跳过并告警，避免重复。
			continue
		}
		blockSet, entries, err := r.planFileContent(ctx, entry, false)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			prepared.files[i].err = err
			continue
		}
		if blockSet == nil || blockSet.Length == 0 {
			// 空文件/空 blockset：消费者负责最终哈希校验，这里给空 map 表示
			// 该文件已走流水线（无需现场读块）。
			prepared.files[i].prefetched = map[int64][]byte{}
			continue
		}
		ids := make([]int64, 0, len(entries))
		for _, blockSetEntry := range entries {
			ids = append(ids, blockSetEntry.BlockID)
			if _, exists := unique[blockSetEntry.BlockID]; exists {
				continue
			}
			// 占位：block 记录稍后由 primeBlocks 批量填入。
			unique[blockSetEntry.BlockID] = &restorePrefetchBlock{}
			blockIDs = append(blockIDs, blockSetEntry.BlockID)
		}
		fileBlocks[i] = ids
		filePlanned[i] = true
	}

	// 批量载入块记录；缺失的 ID 不进缓存，这里按原 GetBlock 语义记为块级错误。
	blockErr := make(map[int64]error)
	if len(blockIDs) > 0 {
		if err := r.cache.primeBlocks(ctx, r.db, blockIDs); err != nil {
			return nil, err
		}
		for id, task := range unique {
			block, err := r.cache.block(ctx, r.db, id)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				blockErr[id] = fmt.Errorf("读取块记录 %d 失败: %w", id, err)
				continue
			}
			task.block = block
		}
	}

	// 按 (VolumeID, 物理偏移) 排序，让同卷块按卷内物理顺序连续读取。物理偏移
	// 取不到时该块按 0 处理，最终退化为 (VolumeID, Hash) 排序。写回仍按文件
	// 原始块顺序，读取顺序不影响目标文件字节。
	tasks := make([]*restorePrefetchBlock, 0, len(unique))
	physicalSort := !restorePhysicalSortDisabled
	for _, task := range unique {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return nil, err
		}
		if task.block == nil {
			continue // 块记录缺失，已在 blockErr 中记录
		}
		if physicalSort {
			task.offset, _ = r.blockDataOffset(ctx, task.block)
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
		// blockHook 是测试注入的“块读取前”钩子；生产为 nil。预读是真正的块
		// 读取，取消测试依赖它在这里触发。它只在生产者 goroutine 调用。
		if r.blockHook != nil {
			r.blockHook()
		}
		if restoreReadObserver != nil {
			restoreReadObserver(task.block.VolumeID, task.offset)
		}
		data, err := r.blocks.readBlock(ctx, r.db, task.block)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			blockErr[task.block.ID] = err
			continue
		}
		prefetched[task.block.ID] = data
	}

	// 把预读结果按文件块顺序装配。同一块被多个文件引用时复用同一份数据。
	for i := range batch {
		if !filePlanned[i] {
			continue
		}
		pf := prepared.files[i]
		pf.prefetched = make(map[int64][]byte, len(fileBlocks[i]))
		var firstErr error
		for _, id := range fileBlocks[i] {
			if data, ok := prefetched[id]; ok {
				pf.prefetched[id] = data
				continue
			}
			if firstErr != nil {
				continue
			}
			if err := blockErr[id]; err != nil {
				firstErr = err
				continue
			}
			// 防御：既没有数据也没有记录错误，说明预读遗漏，不能静默写残缺文件。
			firstErr = fmt.Errorf("读取块记录 %d 失败: 块数据未预取", id)
		}
		pf.err = firstErr
	}

	return prepared, nil
}

// writePrepared 只做写：遍历 prepared.files，按原条目顺序复现 entry.go 的完整
// 恢复逻辑（路径校验、大小写冲突、冲突策略、临时文件、校验、fsync、原子改名、
// 元数据），块数据来自预读 map。由主 goroutine 调用，独占目标目录与报告状态。
func (r *restoreRun) writePrepared(ctx context.Context, prepared *preparedRestoreBatch) error {
	for _, pf := range prepared.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return err
		}
		rel, err := normalizeRelPath(pf.entry.Path)
		if err != nil {
			r.skipWarn("恢复路径 %q 非法，已跳过: %v", pf.entry.Path, err)
			continue
		}
		if err := r.restoreEntryRel(ctx, pf.entry, rel, pf.prefetched, pf.err); err != nil {
			return err
		}
	}

	// 批结束即释放暂存数据，不跨批持有。
	prepared.files = nil
	return nil
}

// blockDataOffset 返回块在 dblock zip 内的物理数据偏移，用于按卷内物理顺序
// 读取。与导出侧同名方法逻辑一致：卷打开后从 entries 取 *zip.File 的
// DataOffset（archive/zip 会在 File 上缓存结果，重复取很便宜）。
//
// 卷打不开、条目缺失或 DataOffset 报错时返回 (0, false)，调用方据此退化到
// Hash 排序；缺卷/缺块的真实错误仍由后续 readBlock 按原语义报出。
func (r *restoreRun) blockDataOffset(ctx context.Context, block *index.Block) (int64, bool) {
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

// errRestorePipelineInternal 是流水线状态自检失败（正常不可达）的错误。
var errRestorePipelineInternal = errors.New("恢复流水线内部错误：文件批未就绪")
