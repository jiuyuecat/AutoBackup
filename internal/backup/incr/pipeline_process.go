package incr

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
	"autobackup/internal/taskpause"
)

// preloadBlocks 在变化文件处理开始前一次性把索引库中的全部块读入内存，
// 建立到 pendingBlock 的统一缓存：key 为 (hash,size)，value 记录块 ID。
//
// 这是原性能瓶颈的关键优化：旧实现每个唯一块都走一次 db.FindBlock（单
// 连接串行，13 万～22 万次查询）。预加载后 writeBlock 的命中路径完全在
// 内存中完成；首次备份/目标被清空后的重新基线场景下，库里本来就没有块，
// 预加载得到空 map，所有块直接走新块路径，同样不产生任何逐块查询。
//
// 卷可用性判断沿用 checkVolumeState 的结果：存在于不可用卷的块记录其 ID
// 仍被记住，但 writeBlock 命中后会把它们登记到 repointBlocks，封卷时把块
// 迁移到本次新卷，保持“缺卷重传、旧版本仍可读”的语义不变。
//
// 内存量级：每个块约 100 字节（hash 字符串 + 记录），几十万块约几十 MB，
// 对 4GB 备份可接受。这里用 StreamAllBlocks 边查边填 map，避免先把全部块
// 装进 []Block 再建 map 时两者短暂共存造成的瞬时内存翻倍。
func (r *run) preloadBlocks(ctx context.Context) error {
	r.blocks = make(map[blockKey]*pendingBlock)
	count := 0
	if err := r.db.StreamAllBlocks(ctx, func(b *index.Block) error {
		r.blocks[blockKey{hash: b.Hash, size: b.Size}] = &pendingBlock{id: b.ID, volumeID: b.VolumeID}
		count++
		return nil
	}); err != nil {
		return fmt.Errorf("预加载块索引失败: %w", err)
	}
	r.debug("[预加载] 块索引 %d 条", count)
	return nil
}

// processChanges 处理全部新增/变化条目。
//
// 采用「并行切块 + 串行写卷」方案：worker 只做读文件、切块、算哈希并构造
// FileContent（不触碰卷/索引库/计数等共享状态），结果带序号发回；当前
// goroutine 按路径顺序消费结果，写入 dblock、更新去重缓存与计数、暂存 pending
// 文件。这样 dblock 的块顺序、dindex 块顺序与 dlist 块引用完全确定，与串行
// 实现逐字节一致；同时 CPU/磁盘密集的切块阶段可以跑满多个 worker。
//
// 大文件（> chunkFileLimit）与目录/符号链接不走 worker：前者由消费端串行
// 边读边写，避免整份块数据驻留内存；后者不读文件，直接由装配循环暂存。
func (r *run) processChanges(ctx context.Context) error {
	entries := make([]core.Entry, 0, len(r.changes.Added)+len(r.changes.Changed))
	entries = append(entries, r.changes.Added...)
	entries = append(entries, r.changes.Changed...)
	sortEntriesByPath(entries)

	r.procTotal = int64(len(entries))
	r.procBytes = sumFileBytes(entries)
	r.procDone = 0
	r.bytesDone = 0
	r.activeDone = 0
	r.progressLoggedDone = 0
	r.progressLoggedAt = r.p.now()
	if r.procTotal > 0 {
		r.setActive("", true)
	}

	// 只有需要进入并行缓冲的文件才计入 worker 数与内存预算；
	// 目录/符号链接与大文件由消费端直接流式处理，不占 worker。
	fileCount := 0
	for _, entry := range entries {
		if entry.Meta.Type == "file" && entry.Meta.Size <= chunkFileLimit {
			fileCount++
		}
	}
	workerCount := chunkWorkerCount(fileCount)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	budget := newChunkBudget(chunkMemoryBudget)
	jobs := make(chan chunkJob)
	results := make(chan chunkResult)

	var wg sync.WaitGroup
	// 派发 goroutine 按路径顺序预留预算，保证消费端等待的条目一定已拿到
	// 额度，避免「前面的文件等预算、预算被后面已完成结果占住」的死锁。
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(jobs)
		for i := range entries {
			entry := &entries[i]
			if entry.Meta.Type != "file" || entry.Meta.Size > chunkFileLimit {
				continue
			}
			if runCtx.Err() != nil {
				return
			}
			// 派发循环顶部尚未持有预算或 channel 槽位，阻塞在门闸上安全。
			if err := taskpause.Wait(runCtx); err != nil {
				return
			}
			size := entry.Meta.Size
			if size < 0 {
				size = 0
			}
			if err := budget.acquire(runCtx, size); err != nil {
				return
			}
			select {
			case jobs <- chunkJob{index: i, reserved: size}:
			case <-runCtx.Done():
				budget.release(size)
				return
			}
		}
	}()

	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-runCtx.Done():
					return
				case job, ok := <-jobs:
					if !ok {
						return
					}
					// 已从队列取出任务但尚未开始切块；此时不持有下游需要的
					// channel 槽位或输出资源，阻塞到 Resume 后接着切块。错误时
					// 必须归还本次任务占用的预算，避免预算泄漏导致派发端死锁。
					if err := taskpause.Wait(runCtx); err != nil {
						budget.release(job.reserved)
						return
					}
					res := r.chunkFile(runCtx, job.index, entries[job.index], job.reserved)
					select {
					case results <- res:
					case <-runCtx.Done():
						budget.release(job.reserved)
						return
					}
				}
			}
		}()
	}

	// pending 保存乱序先到的大文件结果；消费端始终按 entries 顺序取用。
	pending := make(map[int]chunkResult)
	var lastPath string
	var err error

assemble:
	for i := range entries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
			break
		}
		// 装配循环每条目写入前检查门闸：暂停时原地冻结，不会写入半个条目，
		// 也不持下游 channel 槽位；取消优先由下面的统一分支处理。
		if waitErr := taskpause.Wait(ctx); waitErr != nil {
			err = waitErr
			break
		}
		entry := &entries[i]

		var (
			pf   *pendingFile
			perr error
		)
		switch entry.Meta.Type {
		case "file":
			if entry.Meta.Size > chunkFileLimit {
				// 大文件：消费端串行读、回调直接写卷，不持有整份数据。
				pf, perr = r.processFile(ctx, *entry)
			} else {
				var res chunkResult
				for {
					if cached, ok := pending[i]; ok {
						res = cached
						delete(pending, i)
						break
					}
					select {
					case got := <-results:
						if got.err != nil && !got.skip {
							// 真正的致命错误（写卷/索引/取消）才中断整个任务。
							// chunkFile 的读取失败会置 skip=true，只记警告并跳过
							// 该文件，不能让单个被占用的文件导致整轮备份失败。
							budget.release(got.reserved)
							err = got.err
							break assemble
						}
						pending[got.index] = got
					case <-runCtx.Done():
						err = runCtx.Err()
						break assemble
					}
					// 结果已收进本地 pending，未占用 channel 槽位，阻塞不会让
					// worker 卡在发送上；取消由 runCtx.Done() 分支优先处理。
					if waitErr := taskpause.Wait(ctx); waitErr != nil {
						err = waitErr
						break assemble
					}
				}
				budget.release(res.reserved)
				if res.skip {
					r.warn("跳过文件 %s: %v", entry.Path, res.err)
				} else {
					pf, perr = r.commitChunks(ctx, *entry, res.content, res.blockData)
				}
			}
		case "dir", "symlink":
			pf = &pendingFile{entry: *entry}
		default:
			r.warn("跳过条目 %s: 未知的文件类型 %q", entry.Path, entry.Meta.Type)
		}
		if perr != nil {
			err = perr
			break
		}

		r.procDone++
		if entry.Meta.Type == "file" {
			// 读取失败也推进字节进度，避免进度条停在 99% 一类的位置。
			r.bytesDone += entry.Meta.Size
		}
		if pf != nil {
			r.processed = append(r.processed, pf)
		}
		lastPath = entry.Path
		r.setActive(entry.Path, false)
		r.maybeLogProgress(false)
	}

	// 无论成功还是失败都先停掉 worker；pending 中未消费的结果不再写入，
	// 预算由下面的归还逻辑统一处理。worker 阻塞在发送时会走取消分支自行归还。
	cancel()
	for idx, res := range pending {
		budget.release(res.reserved)
		delete(pending, idx)
	}
	wg.Wait()

	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	if r.procTotal > 0 {
		r.setActive(lastPath, true)
		// 不满一个节流周期的尾部也要打一条最终汇总；若最后一条记录刚触发
		// 过节流汇总则跳过，避免重复。
		if r.procDone > r.progressLoggedDone {
			r.maybeLogProgress(true)
		}
	}
	return nil
}

// chunkJob 是一个进入并行缓冲的文件任务。reserved 是它占用的内存预算，
// 发送成功后由消费端（或取消路径）归还。
type chunkJob struct {
	index    int
	reserved int64
}

// chunkResult 是一个切块结果。skip 为 true 时 err 保存读取失败的 warning；
// 非 skip 的 err 表示致命错误（如 ctx 取消）。
//
// blockData 保存本次文件每个数据块的原始字节（按 content.Blocks 顺序）。
// chunk.Stream 的回调缓冲只在回调期间有效，worker 必须复制出来；装配端按
// 顺序写卷时仅新块需要 data，复用块跳过。blocklist 块的 Data 本身已是独立
// 副本（见 chunk.BuildBlockLists），随 content 一起传递。
type chunkResult struct {
	index     int
	reserved  int64
	content   core.FileContent
	blockData [][]byte
	skip      bool
	err       error
}

// byteBudget 是带唤醒通知的字节预算，语义与全量引擎的压缩预算一致。
type byteBudget struct {
	mu        sync.Mutex
	available int64
	notify    chan struct{}
}

func newChunkBudget(total int64) *byteBudget {
	return &byteBudget{available: total, notify: make(chan struct{})}
}

// acquire 一次性申请 n 字节预算；额度不足时等待 release 或 ctx 取消。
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

// chunkFile 在 worker 中读取并切块单个文件，结果全部保存在内存中；
// 不触碰卷、索引库或 run 的共享计数。
func (r *run) chunkFile(ctx context.Context, index int, entry core.Entry, reserved int64) chunkResult {
	res := chunkResult{index: index, reserved: reserved}
	absPath := filepath.Join(r.source, filepath.FromSlash(entry.Path))
	content, err := r.chunker.Stream(ctx, absPath, func(ref core.BlockRef, data []byte) error {
		// data 是 chunker 复用的缓冲，必须复制后才能跨回调保留。
		res.blockData = append(res.blockData, append([]byte(nil), data...))
		return nil
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			res.err = ctxErr
		} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			res.err = err
		} else {
			// 读取失败只记 warning，不中断其他文件；由装配循环统一记录。
			res.skip = true
			res.err = err
		}
		return res
	}
	res.content = content
	return res
}

// commitChunks 在装配 goroutine 中把切块结果按顺序写入 dblock / dindex / 计数。
// 这是唯一的写卷路径，与串行实现完全等价，保证块顺序确定。
//
// blockData 与 content.Blocks 一一对应；复用块无需写卷（data 忽略），新块用
// AddPrehashed 写入。块哈希切块阶段已算好，这里不重复计算。
func (r *run) commitChunks(ctx context.Context, entry core.Entry, content core.FileContent, blockData [][]byte) (*pendingFile, error) {
	r.debug("[切块] %s", entry.Path)
	beforeNew := r.uploadedBlocks
	beforeReuse := r.reusedBlocks

	for i, ref := range content.Blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 每块写入前检查门闸：此处不持有 channel 槽位或索引事务，暂停时在本块
		// 边界冻结，继续后接着写下一块。无门闸时 Wait 返回 ctx.Err()，语义不变。
		if err := taskpause.Wait(ctx); err != nil {
			return nil, err
		}
		data := []byte(nil)
		if i < len(blockData) {
			data = blockData[i]
		}
		if err := r.writeBlock(ctx, ref, data, false); err != nil {
			return nil, err
		}
	}
	for _, list := range content.BlockLists {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return nil, err
		}
		if err := r.writeBlock(ctx, list.Ref, list.Data, true); err != nil {
			return nil, err
		}
	}

	r.debug("[去重] 新块 %d, 复用 %d",
		r.uploadedBlocks-beforeNew, r.reusedBlocks-beforeReuse)
	return &pendingFile{entry: entry, content: content}, nil
}

// processFile 串行读取一个大文件：回调直接写卷，不持有整份块数据。
// 读取失败（被占用、无权限等）返回 (nil,nil) 并记录 warning；只有索引库、
// 卷写入与取消错误才向上返回。
func (r *run) processFile(ctx context.Context, entry core.Entry) (*pendingFile, error) {
	absPath := filepath.Join(r.source, filepath.FromSlash(entry.Path))
	r.debug("[切块] %s", entry.Path)

	beforeNew := r.uploadedBlocks
	beforeReuse := r.reusedBlocks

	// chunk.Stream 的回调错误与文件读取错误都从同一个 error 返回；这里单独
	// 记录回调中的卷/索引错误，避免把磁盘写失败误当成“跳过文件”继续备份。
	var callbackErr error
	content, err := r.chunker.Stream(ctx, absPath, func(ref core.BlockRef, data []byte) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			callbackErr = ctxErr
			return ctxErr
		}
		// 大文件流式切块的每块回调在装配 goroutine 执行，不持下游资源；
		// 门闸错误经 callbackErr 向上传递，与取消错误同路径处理。
		if waitErr := taskpause.Wait(ctx); waitErr != nil {
			callbackErr = waitErr
			return waitErr
		}
		if werr := r.writeBlock(ctx, ref, data, false); werr != nil {
			callbackErr = werr
			return werr
		}
		return nil
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if callbackErr != nil {
			return nil, callbackErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		r.warn("跳过文件 %s: %v", entry.Path, err)
		return nil, nil
	}

	// blocklist 块与数据块一样查重/写入 dblock；ListItems 供当前卷的 dindex
	// 写入 list/<hash> 条目。
	for _, list := range content.BlockLists {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return nil, err
		}
		if err := r.writeBlock(ctx, list.Ref, list.Data, true); err != nil {
			return nil, err
		}
	}

	r.debug("[去重] 新块 %d, 复用 %d",
		r.uploadedBlocks-beforeNew, r.reusedBlocks-beforeReuse)

	return &pendingFile{entry: entry, content: content}, nil
}

// writeBlock 处理一个数据块或 blocklist 块：内存命中 → 索引库命中 → 新块。
//
// listItem 为 true 时，如果块最终落在当前未封卷的 dblock 中，同时把原始内容
// 记入 currentListItems，封卷时写入 dindex 的 list/<hash> 条目。
// data 必须与 ref.Size 等长（复用块也不会跳过校验），保证块哈希与字节一致。
func (r *run) writeBlock(ctx context.Context, ref core.BlockRef, data []byte, listItem bool) error {
	if ref.Size != int64(len(data)) {
		return fmt.Errorf("块 %s 的大小 %d 与内容长度 %d 不一致", ref.Hash, ref.Size, len(data))
	}
	key := blockKey{hash: ref.Hash, size: ref.Size}

	if block, ok := r.blocks[key]; ok {
		// 预加载命中的已有块（volumeID != 0），若所在卷已被确认不可用，不能
		// 直接复用：登记为待迁移，下面按新块重新写入，封卷时把该块记录指向
		// 本次新卷。旧 blockset 引用同一个块 ID，迁移后旧版本仍可读取。
		// 本次新写入的块 volumeID 为 0，封卷回填 id 后不得再次触发迁移。
		if block.volumeID != 0 && !r.usableBlockVolumes[block.volumeID] {
			r.repointBlocks[key] = block.id
		} else {
			r.reusedBlocks++
			if listItem && block.newBlock {
				if _, exists := r.currentListItems[ref.Hash]; !exists {
					r.currentListItems[ref.Hash] = append([]byte(nil), data...)
				}
			}
			return nil
		}
	}

	if r.writer == nil {
		writer, werr := volume.NewBlockWriter(volume.BlockWriterOptions{
			TargetDir:  r.target,
			TaskID:     r.task.ID,
			Blocksize:  r.task.Blocksize,
			DblockSize: r.task.DblockSize,
			SourceOS:   fsutil.OSName(),
			Now:        r.p.now,
		})
		if werr != nil {
			return fmt.Errorf("创建数据卷失败: %w", werr)
		}
		r.writer = writer
	}

	// 块哈希已由 chunk.Stream 计算；这里跳过 writer 的重复 SHA256。
	if err := r.writer.AddPrehashed(ref.Hash, data); err != nil {
		return fmt.Errorf("写入块 %s 到数据卷失败: %w", ref.Hash, err)
	}

	block := &pendingBlock{newBlock: true}
	r.blocks[key] = block
	if listItem {
		r.currentListItems[ref.Hash] = append([]byte(nil), data...)
	}
	r.uploadedBlocks++
	r.uploadedBytes += ref.Size

	if r.writer.ShouldSeal() {
		return r.sealCurrent(ctx)
	}
	return nil
}

// sealCommitBuffer 是封卷任务队列的缓冲深度。worker 在后台完成全部封卷 IO
// 与索引事务，缓冲足够深时主流程的移交不会阻塞，从而与下一卷的数据写入
// 重叠。缓冲满时移交会阻塞，作为背压保证不会无限堆积任务；正确性不受影响。
const sealCommitBuffer = 128

// startSealWorker 启动后台封卷 worker（单一 goroutine）。必须在任何
// writeBlock/sealCurrent 之前调用；worker 生命周期由 flushSeals/shutdownSeals
// 管理。ctx 是本次运行的 ctx：取消后 recordVolumes 事务随 ctx 回滚（与串行
// 实现一致），worker 仍会把已接收的任务串行处理完并清理文件/journal，由
// flush/shutdown 统一收集错误。
func (r *run) startSealWorker(ctx context.Context) {
	if r.sealStarted {
		return
	}
	r.sealStarted = true
	r.sealCtx = ctx
	r.sealTasks = make(chan *sealCommitTask, sealCommitBuffer)
	r.sealDone = make(chan struct{})
	r.sealTaskLog = make([]*sealCommitTask, 0, sealCommitBuffer)
	go func() {
		defer close(r.sealDone)
		for task := range r.sealTasks {
			r.doSealTask(task)
		}
	}()
}

// doSealTask 在 worker goroutine 中串行完成一整段封卷，顺序固定为：
//
//	writer.Seal → journal.add(dblock) → WriteIndexVolume → journal.add(dindex)
//	→ recordVolumes 索引事务 → journal.remove（成功/失败都要移除已添加的卷名）
//
// journal 的 add 与 remove 都收敛在这里，主 goroutine 完全不碰；索引库单连接
// 只允许一个写事务，worker 也必须串行，不能并发消费。worker 只写任务自己的
// 结果字段，不触碰 r.blocks/r.createdVolumes 等主 goroutine 独占的状态。
func (r *run) doSealTask(task *sealCommitTask) {
	// writer/listItems 只在 worker 内使用，任务完成后立即释放，避免随
	// sealTaskLog 常驻到 flush；blocks/repoint 留给主 goroutine 的
	// applySealResult 使用（回填 block ID），在那里统一清空。
	defer func() {
		task.listItems = nil
		task.writer = nil
	}()

	ctx := r.sealCtx
	writer := task.writer

	if sealWorkerHook != nil {
		sealWorkerHook(task)
	}

	// 取消可能在移交后、worker 取到任务前发生：此时卷还没落盘，直接 Abort
	// 删除临时文件，与串行实现在 Seal 前检查 ctx 的行为一致。
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = writer.Abort()
		task.err = ctxErr
		return
	}

	// 1. dblock：manifest + Close + fsync + 原子改名 + SyncDir（重 IO）。
	sealed, err := writer.Seal()
	task.sealed = sealed
	if err != nil {
		if sealed != nil {
			r.removeVolumeFile(sealed.Path)
		}
		_ = writer.Abort()
		if errors.Is(err, volume.ErrNoBlocks) {
			// 空卷：与串行实现一致视为成功，无文件也无 journal 记录。
			return
		}
		task.err = err
		return
	}

	// dblock 已原子改名，writer 进入 sealed 状态：此后各失败分支统一用
	// Abort 兜底（sealed 时是 no-op），保证成功/失败路径的清理语义对称；
	// 卷文件与 journal 仍由各分支精确清理，不依赖 Abort。
	defer func() { _ = writer.Abort() }()

	// dblock 已原子改名但尚未记账：先登记 pending，随后才写 dindex，保证
	// 崩溃对账能精确清理“已落盘未记账”的卷。
	r.journal.add(sealed.Name)
	if ctxErr := ctx.Err(); ctxErr != nil {
		r.removeVolumeFile(sealed.Path)
		r.journal.remove(sealed.Name)
		task.err = ctxErr
		return
	}

	// 2. dindex：完整压缩 + fsync + 原子改名（另一段重 IO）。
	indexVol, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
		TargetDir:   r.target,
		TaskID:      r.task.ID,
		Blocksize:   r.task.Blocksize,
		SourceOS:    fsutil.OSName(),
		Now:         r.p.now,
		BlockVolume: *sealed,
		Blocks:      task.blocks,
		ListItems:   task.listItems,
	})
	task.indexVol = indexVol
	if err != nil {
		if indexVol != nil {
			r.removeVolumeFile(indexVol.Path)
		}
		r.removeVolumeFile(sealed.Path)
		r.journal.remove(sealed.Name)
		task.err = err
		return
	}
	r.journal.add(indexVol.Name)
	if ctxErr := ctx.Err(); ctxErr != nil {
		r.removeVolumeFile(indexVol.Path)
		r.removeVolumeFile(sealed.Path)
		r.journal.remove(sealed.Name, indexVol.Name)
		task.err = ctxErr
		return
	}

	// 3. 索引事务：取消时随 ctx 回滚，与串行实现一致。
	var ids []int64
	var created []createdVolume
	if sealRecordHook != nil {
		ids, created, err = sealRecordHook(ctx, r, sealed, indexVol, task.blocks, task.repoint, task.createdAt)
	} else {
		ids, created, err = r.recordVolumesSnapshot(ctx, sealed, indexVol, task.blocks, task.repoint, task.createdAt)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		// 事务未提交：删除本次写出的两个卷文件，旧卷不动；pending 记录
		// 一并移除，不留孤儿卷、也不留错误的 journal 项。
		r.removeVolumeFile(indexVol.Path)
		r.removeVolumeFile(sealed.Path)
		r.journal.remove(sealed.Name, indexVol.Name)
		task.err = err
		return
	}

	// 索引库已提交：两个卷都已记账，pending 记录可以移除。
	r.journal.remove(sealed.Name, indexVol.Name)
	task.blockIDs = ids
	task.created = created
}

// flushSeals 关闭 worker 队列并等待全部任务完成，然后按入队顺序应用结果：
// block ID 回填、createdVolumes 追加、日志与错误收集。journal.add/remove 与
// 卷文件清理都由 worker 在后台完成，apply 阶段不再触碰 journal。
// 必须在 buildFileList 之前调用——block ID 回填是后续 blockset 装配的硬依赖。
// 幂等：重复调用只返回首次收集到的错误。
func (r *run) flushSeals(ctx context.Context) error {
	if !r.sealStarted || r.sealsProcessed {
		return r.sealErr
	}
	r.sealsProcessed = true
	close(r.sealTasks)
	<-r.sealDone

	for _, task := range r.sealTaskLog {
		r.applySealResult(task)
	}
	// 结果已逐条应用：释放任务日志持有的全部引用，失败/取消路径经
	// shutdownSeals -> flushSeals 也会走到这里。
	r.sealTaskLog = nil
	return r.sealErr
}

// shutdownSeals 是失败/关闭路径上的兜底：确保 worker 退出、journal 清理
// 完成，并应用已入队任务的结果（使 createdVolumes 完整，供 cleanupFailure
// 清理）。幂等。cleanupFailure 中的 journal.clear 只在本函数返回后调用，
// 因此不会与 worker 的 add/remove 并发。
func (r *run) shutdownSeals() {
	if r == nil || !r.sealStarted || r.sealsProcessed {
		return
	}
	_ = r.flushSeals(context.Background())
}

// applySealResult 在主 goroutine 中应用一个封卷任务的结果：block ID 回填、
// createdVolumes 追加、日志与错误收集。journal 与卷文件已由 worker 处理。
func (r *run) applySealResult(task *sealCommitTask) {
	// 结果已应用（含失败路径）：释放移交快照持有的引用，避免多卷运行期间
	// 全部封卷数据一直挂在 sealTaskLog 上直到 run 结束。所需信息已吸收到
	// journal/createdVolumes/blocks，此处清空安全。
	defer func() {
		task.blocks = nil
		task.repoint = nil
		task.listItems = nil
		task.writer = nil
	}()

	if task.sealed == nil {
		// 空卷（ErrNoBlocks）或取消时 worker 已中止 writer：没有可应用结果，
		// 但错误仍需收集。
		if task.err != nil && r.sealErr == nil {
			r.sealErr = task.err
		}
		return
	}
	if task.err != nil {
		// 卷文件与 journal 已由 worker 清理；这里只收集错误。
		if r.sealErr == nil {
			r.sealErr = task.err
		}
		return
	}

	r.createdVolumes = append(r.createdVolumes, task.created...)
	for i, ref := range task.blocks {
		block, ok := r.blocks[blockKey{hash: ref.Hash, size: ref.Size}]
		if !ok {
			continue
		}
		block.id = task.blockIDs[i]
	}

	r.info("[写卷] %s (%d 块, %d 字节)", task.sealed.Name, len(task.blocks), task.sealed.Size)
}

// sealCurrent 在主 goroutine 只做“移交”：把当前 writer 与相关快照交给后台
// seal worker，随后立刻清空自己的 writer/currentListItems/repointBlocks，返回
// 继续压缩/写入下一卷。重 IO（两个卷的 fsync）与索引事务全在 worker 中完成。
//
// 移交前必须在主 goroutine 同步清零 block.newBlock：writeBlock 依赖它判断
// “跨卷重复引用的 blocklist 块是否需要再写入当前卷的 currentListItems”。若
// 延迟到 worker，下一卷遇到上一卷已封存的 blocklist 块时会误把它再加进当前
// dindex，破坏与串行实现逐字节一致。ID 回填才是硬依赖，留到 flush 完成。
//
// r.sealAsync=false 时走与旧实现完全一致的同步串行路径（对拍/手动关闭双缓冲）。
func (r *run) sealCurrent(ctx context.Context) error {
	if r.writer == nil {
		return nil
	}
	writer := r.writer
	r.writer = nil

	if err := ctx.Err(); err != nil {
		_ = writer.Abort()
		return err
	}
	// 封卷移交/同步封存前检查门闸：此时 writer 已从 r 摘下但尚未落盘，暂停时
	// 原地冻结，继续后再封存；不在 worker 内部等待，避免 flushSeals 等不到。
	if err := taskpause.Wait(ctx); err != nil {
		_ = writer.Abort()
		return err
	}

	// ---- 同步串行实现（r.sealAsync=false，对拍/用户关闭双缓冲）----
	// 顺序与旧实现一致：dblock 落盘 → journal.add → dindex 落盘 →
	// journal.add → 索引事务 → journal.remove。
	if !r.sealAsync {
		sealed, err := writer.Seal()
		if err != nil {
			if sealed != nil {
				r.removeVolumeFile(sealed.Path)
			}
			_ = writer.Abort()
			if errors.Is(err, volume.ErrNoBlocks) {
				return nil
			}
			return fmt.Errorf("封存数据卷失败: %w", err)
		}
		r.journal.add(sealed.Name)
		blocks := writer.Blocks()
		indexVol, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
			TargetDir:   r.target,
			TaskID:      r.task.ID,
			Blocksize:   r.task.Blocksize,
			SourceOS:    fsutil.OSName(),
			Now:         r.p.now,
			BlockVolume: *sealed,
			Blocks:      blocks,
			ListItems:   r.currentListItems,
		})
		if err != nil {
			if indexVol != nil {
				r.removeVolumeFile(indexVol.Path)
			}
			r.removeVolumeFile(sealed.Path)
			return fmt.Errorf("写索引卷失败: %w", err)
		}
		r.journal.add(indexVol.Name)
		blockIDs, err := r.recordVolumes(ctx, sealed, indexVol, blocks)
		if err != nil {
			r.removeVolumeFile(indexVol.Path)
			r.removeVolumeFile(sealed.Path)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		r.journal.remove(sealed.Name, indexVol.Name)
		for i, ref := range blocks {
			if block, ok := r.blocks[blockKey{hash: ref.Hash, size: ref.Size}]; ok {
				block.id = blockIDs[i]
				block.newBlock = false
			}
		}
		r.info("[写卷] %s (%d 块, %d 字节)", sealed.Name, len(blocks), sealed.Size)
		r.currentListItems = make(map[string][]byte)
		return nil
	}

	// ---- 异步 worker 路径 ----
	// 快照必须在主 goroutine 完成：blocks 来自 writer，清零 newBlock 之前取；
	// currentListItems 的 byte slice 与 repointBlocks 都要深拷贝，之后主
	// goroutine 重置自己的 map，worker 只读快照。
	blocks := writer.Blocks()
	listItems := make(map[string][]byte, len(r.currentListItems))
	for hash, data := range r.currentListItems {
		listItems[hash] = append([]byte(nil), data...)
	}
	repoint := make(map[blockKey]int64, len(r.repointBlocks))
	for key, id := range r.repointBlocks {
		repoint[key] = id
	}
	task := &sealCommitTask{
		writer:    writer,
		blocks:    blocks,
		listItems: listItems,
		repoint:   repoint,
		createdAt: r.p.now().UTC().Format(time.RFC3339),
	}

	// 立刻清零 newBlock，让写下一卷时 blocklist 跨卷引用判断正确。
	for _, ref := range blocks {
		if block, ok := r.blocks[blockKey{hash: ref.Hash, size: ref.Size}]; ok {
			block.newBlock = false
		}
	}
	// 下一卷使用干净的 blocklist 集合；快照已交给 worker，不必再持有。
	r.currentListItems = make(map[string][]byte)

	select {
	case r.sealTasks <- task:
		// 只在入队成功后登记：若因取消未入队，worker 不会处理该任务，
		// 记入日志会导致 applySealResult 读到未填充的结果字段。
		r.sealTaskLog = append(r.sealTaskLog, task)
		if sealHandoffHook != nil {
			sealHandoffHook(task)
		}
	case <-ctx.Done():
		// 入队时已取消（缓冲满且 ctx 同时结束）：卷尚未落盘。这里直接在
		// 主 goroutine 中止 writer（删除临时文件），不登记任务，保证不留
		// 临时卷；没有 journal 记录，也不依赖 cleanupFailure。
		_ = writer.Abort()
		return ctx.Err()
	}
	return nil
}

// recordVolumes 在单个索引事务中记录 dblock、dindex、块与 indexblocklink。
// 返回与 blocks 顺序一致的块记录 ID。它使用当前 r.repointBlocks 的快照，
// 并在成功时把 createdVolumes 追加到 r——供同步串行路径/测试使用。
func (r *run) recordVolumes(ctx context.Context, sealed, indexVol *volume.SealedVolume, blocks []core.BlockRef) ([]int64, error) {
	repoint := make(map[blockKey]int64, len(r.repointBlocks))
	for key, id := range r.repointBlocks {
		repoint[key] = id
	}
	ids, created, err := r.recordVolumesSnapshot(ctx, sealed, indexVol, blocks, repoint, r.p.now().UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	r.createdVolumes = append(r.createdVolumes, created...)
	return ids, nil
}

// recordVolumesSnapshot 在单个索引事务中记录 dblock、dindex、块与
// indexblocklink。repoint 是移交时的 repointBlocks 快照，避免 worker 读取
// 主 goroutine 仍在写入的 map。返回的 createdVolumes 由主 goroutine 在
// applySealResult 中追加，不在 worker 内触碰共享状态。
func (r *run) recordVolumesSnapshot(ctx context.Context, sealed, indexVol *volume.SealedVolume, blocks []core.BlockRef, repoint map[blockKey]int64, createdAt string) ([]int64, []createdVolume, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("开始卷记录事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	blockVolume := &index.RemoteVolume{
		Name:      sealed.Name,
		Type:      "blocks",
		Size:      sealed.Size,
		Hash:      sealed.Hash,
		State:     "uploaded",
		CreatedAt: createdAt,
	}
	if err := tx.InsertVolume(ctx, blockVolume); err != nil {
		return nil, nil, err
	}

	indexVolume := &index.RemoteVolume{
		Name:      indexVol.Name,
		Type:      "index",
		Size:      indexVol.Size,
		Hash:      indexVol.Hash,
		State:     "uploaded",
		CreatedAt: createdAt,
	}
	if err := tx.InsertVolume(ctx, indexVolume); err != nil {
		return nil, nil, err
	}

	// 先按输入顺序把“需要新插入的块”收集成一批，用单条多值 INSERT 写库，
	// 再把返回的 ID 按原位置回填。块 ID 是 dlist/blocksetentry 的硬依赖，
	// 顺序必须与逐条 InsertBlock 完全一致：批量插入按原顺序执行，AUTOINCREMENT
	// 单调递增，因此第 j 个新块的 ID 与逐条版第 j 次插入相同。
	// repoint 块只迁移 volume_id，不占新 ID，也不参与批插入。
	blockIDs := make([]int64, len(blocks))
	insertAt := make([]int, 0, len(blocks))
	toInsert := make([]index.Block, 0, len(blocks))
	for i, ref := range blocks {
		// 卷缺失但块记录仍在：复用原块 ID，只把 volume_id 迁到本次新卷，
		// 避免 (hash,size) 唯一约束冲突，同时修正旧 blockset 的块位置。
		if existingID, ok := repoint[blockKey{hash: ref.Hash, size: ref.Size}]; ok {
			if err := tx.UpdateBlockVolume(ctx, existingID, blockVolume.ID); err != nil {
				return nil, nil, err
			}
			blockIDs[i] = existingID
			continue
		}
		insertAt = append(insertAt, i)
		toInsert = append(toInsert, index.Block{Hash: ref.Hash, Size: ref.Size, VolumeID: blockVolume.ID})
	}
	newIDs, err := tx.InsertBlocks(ctx, toInsert)
	if err != nil {
		return nil, nil, err
	}
	for j, pos := range insertAt {
		blockIDs[pos] = newIDs[j]
	}

	if err := tx.InsertIndexBlockLink(ctx, indexVolume.ID, blockVolume.ID); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("提交卷记录失败: %w", err)
	}
	committed = true

	created := []createdVolume{
		{
			dbID:    blockVolume.ID,
			name:    blockVolume.Name,
			path:    sealed.Path,
			kind:    "blocks",
			indexID: indexVolume.ID,
		},
		{
			dbID: indexVolume.ID,
			name: indexVolume.Name,
			path: indexVol.Path,
			kind: "index",
		},
	}
	return blockIDs, created, nil
}

// removeVolumeFile 删除本次写出的卷文件；不存在视为成功，其他错误记 warning。
// 仍被旧版本引用的卷由 cleanupBlocksVolume 判定后跳过，不会走到这里。
func (r *run) removeVolumeFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		r.warn("删除卷文件失败 %s: %v", path, err)
	}
}
