// Package incr 编排一次增量备份：预检、扫描、变化文件切块与去重、封卷、
// 写 dlist、提交 fileset，以及失败/取消时的清理。
//
// 规格见 docs/DEVELOPMENT.md 第 9 节。卷格式由 volume 子包负责、索引库由
// index 子包负责，本包只做编排，不重复实现格式细节。
//
// 变化文件的切块与哈希由有界 worker 池并行完成；dblock 写入、索引库写入、
// dindex/dlist 组装仍由单 goroutine 按路径顺序完成，保证卷内容确定且始终是
// 单写者。worker 之间只通过带序号的 channel 传递切块结果。
package incr

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"

	"autobackup/internal/backup/incr/chunk"
	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/scan"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
	"autobackup/internal/taskpause"
)

// Options 是 Pipeline 的配置。
//
// IndexDir 与 LockDir 由 app 层传入数据目录下的子目录；Log、Bus 可为 nil
// （测试或无人值守场景）；Now 可注入时钟，nil 表示 time.Now。
type Options struct {
	IndexDir string // {data-dir}/index
	LockDir  string // {data-dir}/locks
	Log      *logfile.Logger
	Bus      *state.Bus
	Now      func() time.Time
}

// Pipeline 是增量备份编排器。不持有单次运行的业务状态，可被多个任务复用。
type Pipeline struct {
	indexDir string
	lockDir  string
	log      *logfile.Logger
	bus      *state.Bus
	now      func() time.Time

	// sealAsyncByTask 按任务 ID 保存“下次启动使用的封卷模式”令牌：
	// key=taskID，value=bool。app 每次启动增量任务前调用
	// SetSealAsyncForTask 写入，prepare 用 LoadAndDelete 取出并消费，整个
	// 运行期只读 run.sealAsync 快照。按任务隔离后，多个任务并发启动时
	// 各自的设置不会互相覆盖，也不会被对方读到。
	sealAsyncByTask sync.Map

	// sealMu 保护 sealAsync/sealAsyncSet：它们是未指定任务令牌时的默认值
	// （SetSealAsync 入口，测试与直接调用方使用）。prepare 未取到任务令牌时
	// 回退到该默认值；仍取不到则用包变量 sealCommitAsync。
	sealMu       sync.RWMutex
	sealAsync    bool
	sealAsyncSet bool
}

// SetSealAsync 设置“没有按任务指定令牌时”的默认封卷模式。
// true 走后台 seal worker 双缓冲，false 走同步串行封卷。对已启动的运行无影响。
//
// 生产路径（app 层）应使用 SetSealAsyncForTask 按任务设置，避免并发任务
// 共享同一份默认值而串味；本方法保留给测试与直接调用方。
func (p *Pipeline) SetSealAsync(async bool) {
	p.sealMu.Lock()
	p.sealAsync = async
	p.sealAsyncSet = true
	p.sealMu.Unlock()
}

// SetSealAsyncForTask 设置指定任务下一次启动使用的封卷模式。prepare 会
// LoadAndDelete 消费该值，因此只影响紧接的一次运行；同一任务重复设置时后写
// 覆盖先写。任务若在 Run 之前异常退出，残留条目会在下次启动时被覆盖/消费，
// 条目数上限是任务数，无需额外清理。
func (p *Pipeline) SetSealAsyncForTask(taskID string, async bool) {
	p.sealAsyncByTask.Store(taskID, async)
}

// takeSealAsync 取出并消费任务级封卷模式令牌；不存在时回退到默认值。
func (p *Pipeline) takeSealAsync(taskID string) bool {
	if value, ok := p.sealAsyncByTask.LoadAndDelete(taskID); ok {
		if async, ok := value.(bool); ok {
			return async
		}
	}
	return p.currentSealAsync()
}

// currentSealAsync 返回未按任务指定时的封卷模式：显式设置优先，否则取包变量默认值。
func (p *Pipeline) currentSealAsync() bool {
	p.sealMu.RLock()
	defer p.sealMu.RUnlock()
	if p.sealAsyncSet {
		return p.sealAsync
	}
	return sealCommitAsync
}

// New 创建增量备份编排器。
func New(opts Options) *Pipeline {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Pipeline{
		indexDir: opts.IndexDir,
		lockDir:  opts.LockDir,
		log:      opts.Log,
		bus:      opts.Bus,
		now:      now,
	}
}

// 与 tasks 表默认值一致的兜底常量：直接调用 Pipeline 的调用方可能只构造了
// 部分字段。
const (
	defaultBlocksize  int64 = 1 << 20  // 1 MiB
	defaultDblockSize int64 = 50 << 20 // 50 MiB

	// maxRunWarnings 限制一次运行进入 Result.Warnings 的警告条数，与 state.Bus
	// 的通知上限一致，避免海量跳过文件警告长期驻留运行历史。完整原文仍写入
	// WARN 日志，不受此限制。
	maxRunWarnings = 200
)

// 变化文件切块的并行度。包级变量只在测试中调整，用于覆盖串行/多 worker 路径；
// 生产代码保持默认值，不修改。
var (
	// sealCommitAsync 是封卷模式的最终兜底默认值：既没有按任务设置
	// （SetSealAsyncForTask）也没有默认设置（SetSealAsync）时，prepare 用它
	// 初始化本次运行的快照。生产恒为 true；测试可临时置 false 得到与旧实现
	// 一致的同步串行参考实现，用于对拍。一旦显式设置，以设置值为准，本变量
	// 不再参与。
	sealCommitAsync = true

	// sealRecordHook 仅供测试注入索引事务错误，生产恒为 nil。
	sealRecordHook func(context.Context, *run, *volume.SealedVolume, *volume.SealedVolume, []core.BlockRef, map[blockKey]int64, string) ([]int64, []createdVolume, error)

	// sealWorkerHook 仅供测试在 worker 开始处理一个封卷任务时注入行为（例如
	// 阻塞以观察主 goroutine 是否继续推进），生产恒为 nil。
	sealWorkerHook func(*sealCommitTask)

	// sealHandoffHook 仅供测试在主 goroutine 把一个封卷任务移交给 worker 后
	// 调用，用于观察主流程是否能在 worker 封卷期间推进到下一卷，生产恒为 nil。
	sealHandoffHook func(*sealCommitTask)

	// chunkDefaultWorkers 是读不到可用 CPU 数（chunkWorkerCPU 返回 0 或负数）
	// 时，单个增量任务切块使用的默认 worker 数。
	chunkDefaultWorkers = 4
	// chunkWorkerCPU 返回可用 CPU 数；抽成变量便于测试注入固定值。
	chunkWorkerCPU = runtime.NumCPU
	// chunkMemoryBudget 是并行切块结果在内存中占用的总字节上限（按文件原始
	// 大小保守估算）。超过该值的文件走串行流式路径，避免把整个备份读进内存。
	chunkMemoryBudget = int64(128 << 20)
	// chunkFileLimit 是单个文件进入并行缓冲的大小上限；更大的文件由消费端
	// 边读边写，避免在内存里保留整份块数据。
	chunkFileLimit = int64(64 << 20)
)

// chunkWorkerCount 返回本次处理实际启动的切块 worker 数：能读到 CPU 核数就
// 按核数开启，读不到（<1）时用 chunkDefaultWorkers 兜底；不设固定上限，多核
// 机器按实际核心数全部启用；最后按待处理文件数裁剪（文件很少时不启动多余
// worker）。files<=1 时固定返回 1。
func chunkWorkerCount(files int) int {
	if files <= 1 {
		return 1
	}
	workers := chunkWorkerCPU()
	if workers < 1 {
		workers = chunkDefaultWorkers
	}
	if workers > files {
		workers = files
	}
	return workers
}

// Result 是一次增量备份的结果。
//
// Files/Bytes 是本次生成的新版本中的文件数与总字节数；没有新版本时是当前
// 扫描结果（与上一版本一致）的统计。去重/取消等过程统计由日志、进度和索引
// 库状态体现，不再放入 Result。
type Result struct {
	NewVersion bool
	Timestamp  string // 新版本 UTC RFC3339；无新版本为空
	Files      int64
	Bytes      int64
	Warnings   []string
}

// Run 执行一次增量备份。
//
// 预检失败、索引库错误、卷写入失败、版本提交失败返回 error；单个文件读取
// 失败只记入 Warnings 并跳过。ctx 取消时删除本次生成的卷与临时文件，返回
// ctx.Err()；旧版本不受影响。
func (p *Pipeline) Run(ctx context.Context, task config.Task) (Result, error) {
	var result Result
	if ctx == nil {
		return result, errors.New("context 不能为空")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// 暂停门闸：未暂停立即返回；暂停时原地冻结，继续后接着跑；取消优先。
	if err := taskpause.Wait(ctx); err != nil {
		return result, err
	}

	r, err := p.prepare(ctx, task)
	if err != nil {
		return result, err
	}
	defer r.close()

	result, err = r.run(ctx)
	if err != nil && !r.committed {
		// 失败路径：先等待后台 seal worker 全部完成（含 journal 清理）、
		// 应用结果，确保 cleanupFailure 能看到所有已入队封卷（否则会漏掉
		// 正在后台封存的卷，留下孤儿卷/记录）。worker 退出后才调用
		// cleanupFailure，其中的 journal.clear 不会与 worker 的 add/remove 并发。
		r.shutdownSeals()
		r.cleanupFailure()
	}
	result.Warnings = r.warnings
	return result, err
}

// blockKey 是块在本次运行内存索引中的键。(hash,size) 与索引库唯一键一致。
type blockKey struct {
	hash string
	size int64
}

// pendingBlock 是本次运行引用到的一个块。ID 在对应卷封卷并提交后回填；
// newBlock 表示该块仍在当前未封卷的 dblock 中。
type pendingBlock struct {
	id       int64
	volumeID int64 // 仅预加载的已有块：所在卷 ID，用于判断卷是否可用
	newBlock bool
}

// pendingFile 是已处理完成、等待写入最终索引事务的一个变化条目。
type pendingFile struct {
	entry   core.Entry
	content core.FileContent
}

// createdVolume 记录本次运行已提交到索引库的卷，供失败清理使用。
type createdVolume struct {
	dbID    int64
	name    string
	path    string
	kind    string // blocks | index
	indexID int64  // 仅 blocks 卷：配对 dindex 的 remotevolume ID
}

// run 汇总一次运行的可变状态。单 goroutine 使用；active 进度由 Bus 的
// UpdateActive/RemoveActive 按 TaskID 原子更新。
type run struct {
	p    *Pipeline
	task config.Task

	// sealAsync 是本次 run 启动时快照的封卷模式，整个运行期固定不变。
	// 绝不在 run 过程中再读 Pipeline 的字段，保证同一任务不会前后混用
	// 异步/同步编排。
	sealAsync bool

	source string
	target string

	startedAt time.Time

	db   *index.DB
	lock fsutil.Lock

	previous []scan.PreviousEntry
	// unchangedKeys 在 Compare 之后、清空 previous 之前抽取：只包含未变化文件的
	// filelookup 唯一键，供 buildFileList 按需批量回查完整记录。相比旧的
	// previousLookups（全程常驻完整记录），它更小且只在 buildFileList 期间使用。
	unchangedKeys   []index.FileLookupKey
	previousFileSet *index.FileSet

	// 运行前卷状态核对的结果：usableBlockVolumes 标记磁盘上确实存在的
	// dblock 卷；repointBlocks 记录卷缺失但仍在索引库中的块，封卷时改为
	// 指向新卷。
	usableBlockVolumes map[int64]bool
	repointBlocks      map[blockKey]int64

	current []core.Entry
	changes scan.Changes
	chunker *chunk.Chunker

	// warnMu 保护 warnings 切片：切块 worker 遇到文件读取失败时也会调用 warn。
	warnMu sync.Mutex

	// 块与当前数据卷
	blocks           map[blockKey]*pendingBlock
	currentListItems map[string][]byte
	writer           *volume.BlockWriter

	// 已完成的变化条目（按 Path 升序，二分查找）
	processed []*pendingFile

	// 新版本清单
	fileIDs   map[string]int64
	dlistPath string

	// pendingJournal 记录已落盘、尚未记账的卷名，崩溃后由启动对账清理。
	journal *pendingJournal

	// 进度与结果
	fileCount  int64
	totalSize  int64
	procTotal  int64
	procBytes  int64
	procDone   int64
	bytesDone  int64
	activeAt   time.Time
	activeDone int64

	// 进度日志节流：记录上一次汇总时的处理数与时刻。
	progressLoggedDone int64
	progressLoggedAt   time.Time

	uploadedBlocks int64
	uploadedBytes  int64
	reusedBlocks   int64

	createdVolumes []createdVolume
	committed      bool
	warnings       []string

	// sealWorker 把整段封卷（dblock 落盘 + pending 登记 + dindex 落盘 +
	// pending 登记 + 索引事务 + pending 移除）全部从主 goroutine 移入一个
	// 后台单 goroutine。主 goroutine 在 ShouldSeal 时只做快照与移交，立即
	// 返回继续压缩/写入下一卷；机械盘 fsync 不再造成主流程锯齿停顿。
	//
	// worker 是唯一调用 journal.add/remove 的地方，journal.clear 仍在主
	// goroutine，但只在 worker 退出后（flush/shutdown 之后）调用。索引库
	// 单连接只允许一个写事务，因此 worker 也必须串行消费，不能并发。
	//
	// 正确性约束：block ID 回填是硬依赖——buildFileList/ensureBlockSet 在
	// worker 完成前不能读取未回填的 id。主流程在 buildFileList 前显式
	// flushSeals 等待全部任务完成，确保 ID 回填与 createdVolumes/错误
	// 收集对后续步骤可见。
	sealTasks      chan *sealCommitTask
	sealDone       chan struct{}
	sealCtx        context.Context   // worker 事务使用的 ctx（来自 run 的 ctx）
	sealTaskLog    []*sealCommitTask // 主 goroutine 记录入队顺序，供 flush 时按序应用结果
	sealErr        error             // flushShutdown 后由主 goroutine 读取
	sealStarted    bool
	sealsProcessed bool // shutdown 幂等标志
}

// sealCommitTask 是一个完整的封卷任务。主 goroutine 在 ShouldSeal 时把
// writer、块列表快照、blocklist 快照与 repoint 快照一并移交，并在主
// goroutine 内立刻清零这些块对应的 newBlock（writeBlock 依赖它判断跨卷
// 重复引用的 blocklist 块是否要写入当前 dindex）。
//
// worker 串行执行：writer.Seal → journal.add(dblock) → WriteIndexVolume
// → journal.add(dindex) → recordVolumes 索引事务 → journal.remove（成功
// 或失败清理后）。journal 的 add/remove 都在 worker 内；主 goroutine 只在
// 结果应用阶段回填 block ID、追加 createdVolumes、记日志与收集错误。
//
// 结果字段由 worker 写入，主 goroutine 在 close(channel)+wait 后读取
// （happens-before 成立）。
type sealCommitTask struct {
	writer    *volume.BlockWriter // 移交后只由 worker 使用（单 worker 串行）
	listItems map[string][]byte   // currentListItems 深拷贝快照，worker 只读
	sealed    *volume.SealedVolume
	indexVol  *volume.SealedVolume
	blocks    []core.BlockRef    // writer.Blocks() 快照，清零 newBlock 前取得
	repoint   map[blockKey]int64 // 移交时的 repointBlocks 快照
	createdAt string             // 移交时计算的 UTC RFC3339，避免并发调用注入时钟

	// worker 写入：
	blockIDs []int64
	created  []createdVolume
	err      error
}

// run 执行预检之后的一次完整备份。
func (r *run) run(ctx context.Context) (Result, error) {
	var result Result
	// 所有返回路径（成功、无变化、失败、取消）都尝试删除空的 tmp；非空目录
	// （例如仍存在 pending 清单或其他任务的临时文件）保留。
	defer r.removeEmptyTmpDir()

	if warnings, err := r.cleanTmp(); err != nil {
		return result, err
	} else {
		for _, warning := range warnings {
			r.warn("%s", warning)
		}
	}

	// cleanTmp 之后再创建 pending 清单，确保 tmp 目录存在且不清理本次清单。
	r.journal = newPendingJournal(r.target, r.task.ID, r.warn)

	if err := r.loadPrevious(ctx); err != nil {
		return result, err
	}
	if err := r.checkVolumeState(ctx); err != nil {
		return result, err
	}

	entries, warnings, err := scan.Scan(ctx, scan.Options{
		SourcePath: r.source,
		Depth:      r.task.Depth,
		Filters:    r.task.Filters,
		Log:        r.p.log,
		Bus:        r.p.bus,
		TaskID:     r.task.ID,
	})
	r.warnMu.Lock()
	for _, warning := range warnings {
		r.appendWarningLocked(warning)
	}
	r.warnMu.Unlock()
	if err != nil {
		return result, err
	}
	r.current = entries

	r.fileCount, r.totalSize = countCurrent(entries)
	result.Files = r.fileCount
	result.Bytes = r.totalSize

	r.changes = scan.Compare(r.previous, entries)
	// 对比完成后旧清单不再被任何流程使用（checkVolumeState 在对比前、buildFileList
	// 改用批量回查），立即置空让 GC 回收，避免 ~99 万条精简记录常驻到 run 结束。
	r.unchangedKeys = unchangedLookupKeys(r.previous, r.changes)
	r.previous = nil

	if len(r.changes.Added) == 0 && len(r.changes.Changed) == 0 && len(r.changes.Deleted) == 0 {
		r.info("[%s] 无变化，跳过新版本", r.task.ID)
		// 无变化路径在 startSealWorker 之前返回，没有 worker 在跑，clear 安全。
		r.journal.clear()
		r.removeEmptyTmpDir()
		return result, nil
	}

	// 一次性预加载索引库中的全部块，建立内存去重缓存。几十万块约几十 MB，
	// 换来运行期间零次逐块 FindBlock 查询（单连接串行是原性能瓶颈）。
	if err := r.preloadBlocks(ctx); err != nil {
		return result, err
	}

	// 后台 seal worker 在写卷前启动；processChanges 中每次 ShouldSeal 都把
	// 当前 writer 与快照整个移交给 worker，主流程立即开始下一卷。worker
	// 串行完成整段封卷（含 fsync 与索引事务），不再卡住主 goroutine。
	// r.sealAsync=false 时不启动，走与旧实现完全一致的同步串行路径
	// （测试对拍/用户手动关闭双缓冲时用）。
	if r.sealAsync {
		r.startSealWorker(ctx)
	}

	if err := r.processChanges(ctx); err != nil {
		return result, err
	}
	if err := r.sealCurrent(ctx); err != nil {
		return result, err
	}
	// worker 的 block ID 回填是 buildFileList 的硬依赖：显式等待全部封卷
	// 任务完成，之后 createdVolumes/sealErr 都对当前 goroutine 可见。
	if err := r.flushSeals(ctx); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// 封卷全部完成、进入清单阶段前的门闸：此处没有在途 worker 任务或 DB 事务，
	// 暂停只冻结主流程的下一阶段，不会让 flushSeals 等不到 worker。
	if err := taskpause.Wait(ctx); err != nil {
		return result, err
	}

	records, files, bytes, err := r.buildFileList(ctx)
	if err != nil {
		return result, err
	}
	result.Files = files
	result.Bytes = bytes

	// buildFileList 是 current/changes/unchangedKeys 的最后消费者：records 已
	// 生成，后续 dlist 写入与版本提交都不再读取扫描清单。此处释放，避免几十
	// 万条 Entry（及 Added/Changed 的切片）常驻到收尾阶段。只在成功路径清空，
	// 失败路径 r 随 run 返回被整体丢弃，无需处理。
	r.current = nil
	r.changes = scan.Changes{}
	r.unchangedKeys = nil

	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := taskpause.Wait(ctx); err != nil {
		return result, err
	}

	dlist, err := r.writeDList(records, files, bytes)
	if err != nil {
		return result, err
	}
	if err := r.commitFileSet(records, files, bytes, dlist); err != nil {
		return result, err
	}
	// 版本提交完成后块去重缓存不再被任何流程读取（resolveBlockID 只在
	// commitFileSet 内使用），立即释放。
	r.blocks = nil

	r.committed = true
	result.NewVersion = true
	result.Timestamp = r.startedAt.UTC().Format(time.RFC3339)

	// 版本提交成功：pending 清单里不应再有本任务的卷。worker 已在 flushSeals
	// 中退出（journal.add/remove 全部完成），此处 clear 安全。
	r.journal.clear()

	elapsed := r.p.now().Sub(r.startedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	r.info("[%s] 完成 — %d files, 用时 %s, %s", r.task.ID, files, formatElapsed(elapsed), dlist.Name)
	r.removeEmptyTmpDir()
	return result, nil
}

// prepare 完成参数校验、索引库打开与配置校验、任务锁获取。
func (p *Pipeline) prepare(ctx context.Context, task config.Task) (*run, error) {
	if task.Type != config.TaskTypeIncremental {
		return nil, fmt.Errorf("任务 %s 的类型为 %q，增量引擎只支持 incremental", task.ID, task.Type)
	}
	if p.indexDir == "" {
		return nil, errors.New("增量索引目录不能为空")
	}
	if p.lockDir == "" {
		return nil, errors.New("任务锁目录不能为空")
	}
	if !validTaskID(task.ID) {
		return nil, fmt.Errorf("任务 ID %q 无效：只能包含字母、数字、下划线、点和短横线，长度 1-64", task.ID)
	}
	// 与 tasks 表的默认值保持一致：直接调用 pipeline 的调用方（测试、CLI）
	// 可能没有经过 config 层的默认值填充。显式负数仍然视为无效配置。
	if task.Blocksize == 0 {
		task.Blocksize = defaultBlocksize
	}
	if task.Blocksize < 0 {
		return nil, fmt.Errorf("块大小 %d 无效：不能为负数", task.Blocksize)
	}
	if task.Blocksize > config.MaxIncrementalBlocksize {
		return nil, fmt.Errorf("块大小 %d 字节无效：不能超过 %d 字节（64 MiB）",
			task.Blocksize, config.MaxIncrementalBlocksize)
	}
	if task.DblockSize == 0 {
		task.DblockSize = defaultDblockSize
	}
	if task.DblockSize < 0 {
		return nil, fmt.Errorf("数据卷大小 %d 无效：不能为负数", task.DblockSize)
	}
	if task.DblockSize > config.MaxIncrementalDblockSize {
		return nil, fmt.Errorf("数据卷大小 %d 字节无效：不能超过 %d 字节（1 GiB）",
			task.DblockSize, config.MaxIncrementalDblockSize)
	}
	// 注意：dblock_size >= 2*blocksize 的相互约束只在 config.ValidateTask 校验。
	// pipeline 被直接调用（测试/CLI）时允许 dblock_size == blocksize，用于构造
	// “每块封一个卷”的边界测试数据；该场景不会 OOM，只是卷数量多。

	source, target, targetCreated, err := precheckPaths(task)
	if err != nil {
		return nil, err
	}

	chunker, err := chunk.NewChunker(task.Blocksize)
	if err != nil {
		return nil, err
	}

	dbPath := filepath.Join(p.indexDir, task.ID+".db")
	db, err := index.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("打开增量索引库失败: %w", err)
	}

	// 目标目录原本不存在、索引库却有历史版本：最常见原因是备份盘/目录
	// 未挂载（预检刚把挂载点目录建出来）。继续运行会把新卷写进错误位置，
	// 因此清理刚创建的空布局并报错，要求先恢复目录。
	if targetCreated {
		if _, err := db.LatestFileSet(ctx); err == nil {
			_ = db.Close()
			removeCreatedTarget(target)
			return nil, fmt.Errorf(
				"目标目录不存在但索引库有历史版本，可能备份盘未挂载；请恢复目录后重试: %s", target)
		} else if !errors.Is(err, index.ErrNotFound) {
			_ = db.Close()
			return nil, fmt.Errorf("检查索引库版本失败: %w", err)
		}
	}

	// 运行期冻结：构造 run 时一次性快照封卷模式，之后所有判断只读
	// r.sealAsync。任务级令牌在此消费（LoadAndDelete），保证并发任务不会读到
	// 彼此的设置；运行中再改 Pipeline 设置也不影响本次运行。
	r := &run{
		p:                  p,
		task:               task,
		sealAsync:          p.takeSealAsync(task.ID),
		source:             source,
		target:             target,
		startedAt:          p.now(),
		db:                 db,
		usableBlockVolumes: make(map[int64]bool),
		repointBlocks:      make(map[blockKey]int64),
		chunker:            chunker,
		blocks:             make(map[blockKey]*pendingBlock),
		currentListItems:   make(map[string][]byte),
		fileIDs:            make(map[string]int64),
	}

	if err := r.initIndexConfig(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}

	lock, err := fsutil.NewLock(filepath.Join(p.lockDir, task.ID+".lock"))
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("创建任务锁失败: %w", err)
	}
	if err := lock.Lock(); err != nil {
		_ = lock.Close()
		_ = db.Close()
		return nil, fmt.Errorf("任务 %s 获取运行锁失败: %w", task.ID, err)
	}
	r.lock = lock

	return r, nil
}

// close 释放运行资源。清理已完成（成功或失败）后调用。
func (r *run) close() {
	// 兜底：任何路径退出前都确保 seal worker 退出，避免它仍在写 journal
	// 或访问索引库时被 db.Close() 打断，也避免遗留 goroutine（race/泄漏）。
	r.shutdownSeals()
	r.clearActive()
	if r.lock != nil {
		_ = r.lock.Unlock()
		_ = r.lock.Close()
	}
	if r.db != nil {
		_ = r.db.Close()
	}
}

// countCurrent 统计本次扫描的文件数与文件总字节（目录、符号链接不计）。
func countCurrent(entries []core.Entry) (files, bytes int64) {
	for _, entry := range entries {
		if entry.Meta.Type != "file" {
			continue
		}
		files++
		bytes += entry.Meta.Size
	}
	return files, bytes
}

// sumFileBytes 统计待处理条目中文件的字节数，用作 processing 进度分母。
func sumFileBytes(entries []core.Entry) int64 {
	var bytes int64
	for _, entry := range entries {
		if entry.Meta.Type == "file" {
			bytes += entry.Meta.Size
		}
	}
	return bytes
}

// processing 阶段的进度上报节流，与 scan 阶段保持一致：避免每个文件都触发
// 一次 state.Bus 更新（每次更新都会让 SSE 端重新序列化整个状态快照）。
const (
	activeMinEntries  int64 = 128
	activeMinInterval       = 100 * time.Millisecond
)

// setActive 更新本任务的 processing 进度；其他任务的条目由 Bus 保证不变。
// force 为 true 时忽略节流，用于阶段开始与结束的终态。
func (r *run) setActive(current string, force bool) {
	if r.p.bus == nil {
		return
	}
	now := time.Now()
	if !force && r.procDone-r.activeDone < activeMinEntries &&
		now.Sub(r.activeAt) < activeMinInterval {
		return
	}
	r.activeAt = now
	r.activeDone = r.procDone
	r.p.bus.UpdateActive(state.Active{
		TaskID:      r.task.ID,
		Phase:       "processing",
		FilesTotal:  r.procTotal,
		FilesDone:   r.procDone,
		BytesTotal:  r.procBytes,
		BytesDone:   r.bytesDone,
		CurrentFile: current,
		OutputPath:  r.target,
		StartedAt:   r.startedAt.UTC().Format(time.RFC3339),
		// 写入目标的是上传到 dblock 的块字节（压缩前）；未变化的块不计入。
		BytesWritten: r.uploadedBytes,
	})
}

// clearActive 只移除本任务的 active 条目。
func (r *run) clearActive() {
	if r.p.bus == nil {
		return
	}
	r.p.bus.RemoveActive(r.task.ID)
}

// info 写 INFO 日志；Log 为 nil 时忽略。
func (r *run) info(format string, args ...any) {
	if r.p.log != nil {
		r.p.log.Info(format, args...)
	}
}

// debug 写 DEBUG 日志；Log 为 nil 时忽略。逐文件/逐块的明细用它记录，避免
// 默认 INFO 级别下穿透到带锁的全局状态总线与 SSE。
func (r *run) debug(format string, args ...any) {
	if r.p.log != nil {
		r.p.log.Debug(format, args...)
	}
}

// 进度日志节流阈值：每处理 progressLogMinFiles 个文件或每
// progressLogMinInterval（取先到者）打一条汇总 INFO。
const (
	progressLogMinFiles    int64 = 1000
	progressLogMinInterval       = 10 * time.Second
)

// maybeLogProgress 在处理文件循环中按数量/时间双阈值打汇总 INFO；force 为
// true 时忽略阈值，用于任务结束的终态汇总（即使不足 1000 个文件也要记录）。
func (r *run) maybeLogProgress(force bool) {
	since := r.procDone - r.progressLoggedDone
	if !force && since < progressLogMinFiles &&
		r.p.now().Sub(r.progressLoggedAt) < progressLogMinInterval {
		return
	}
	r.info("[进度] 已处理 %d/%d 文件，新增 %d 块，复用 %d 块",
		r.procDone, r.procTotal, r.uploadedBlocks, r.reusedBlocks)
	r.progressLoggedDone = r.procDone
	r.progressLoggedAt = r.p.now()
}

// appendWarningLocked 在写锁内追加一条警告：达到上限时丢弃最旧的一条，保留
// 最新 maxRunWarnings 条，与 state.Bus 的环形淘汰行为一致。调用方持有 warnMu。
func (r *run) appendWarningLocked(msg string) {
	if len(r.warnings) < maxRunWarnings {
		r.warnings = append(r.warnings, msg)
		return
	}
	copy(r.warnings, r.warnings[1:])
	r.warnings[len(r.warnings)-1] = msg
}

// warn 记录一条警告并写 WARN 日志。清理阶段的警告也通过它进入 Result。
// 切块 worker 与装配 goroutine 都可能调用，warnings 的写入需加锁；logfile
// 自身已有锁，日志与切片顺序不要求一致。Result.Warnings 最多保留最新
// maxRunWarnings 条，但完整原文始终写 WARN 日志。
func (r *run) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.warnMu.Lock()
	r.appendWarningLocked(msg)
	r.warnMu.Unlock()
	if r.p.log != nil {
		r.p.log.Warn("%s", msg)
	}
	// 警告产生时即时推送到通知面板，不必等任务结束；文案简化为简短中文，
	// 完整原始错误仍保留在 r.warnings（运行历史）与 WARN 日志中。结尾
	// publishOutcome 会按相同文案调用 AddWarning，由 Bus 去重避免重复通知。
	if r.p.bus != nil {
		r.p.bus.AddWarning(SimplifySkipWarningText(r.task.ID, msg))
	}
}

// sortEntriesByPath 按 Path 升序排列，供串行处理与清单生成使用。
func sortEntriesByPath(entries []core.Entry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
}

// unchangedLookupKeys 从变更前清单中抽取“未变化文件”的完整 filelookup 键。
//
// 用 Added/Changed/Deleted（变化条目通常远少于总量）建小 Map，再对 previous
// 一次线性过滤，挑出未变化的条目。返回的键按 Path 升序，供 buildFileList 批量
// 回查；只含四个小字段，相比保存完整 FileLookup（含 MetaJSON 等）内存显著降低，
// 且对比后 previous 可立即释放。
func unchangedLookupKeys(previous []scan.PreviousEntry, changes scan.Changes) []index.FileLookupKey {
	addedChanged := make(map[string]struct{}, len(changes.Added)+len(changes.Changed))
	for _, e := range changes.Added {
		addedChanged[e.Path] = struct{}{}
	}
	for _, e := range changes.Changed {
		addedChanged[e.Path] = struct{}{}
	}
	deleted := make(map[string]struct{}, len(changes.Deleted))
	for _, e := range changes.Deleted {
		deleted[e.Path] = struct{}{}
	}
	keys := make([]index.FileLookupKey, 0, len(previous))
	for _, e := range previous {
		if _, ok := addedChanged[e.Path]; ok {
			continue
		}
		if _, ok := deleted[e.Path]; ok {
			continue
		}
		keys = append(keys, index.FileLookupKey{
			Path: e.Path, Type: e.Type, BlocksetID: e.BlocksetID, MetaHash: e.MetaHash,
		})
	}
	return keys
}

// findProcessed 在 r.processed（按 Path 升序）中二分查找路径，返回对应条目；
// 不存在返回 nil。processChanges 只把“变化且处理成功”的条目 append 进来，
// 因此该函数天然排除了读取失败被跳过的文件，语义与旧的 staged map 一致。
func (r *run) findProcessed(path string) *pendingFile {
	i := sort.Search(len(r.processed), func(i int) bool {
		return r.processed[i].entry.Path >= path
	})
	if i < len(r.processed) && r.processed[i].entry.Path == path {
		return r.processed[i]
	}
	return nil
}

// entryPathAtLeast 返回一个断言函数，判断 entries[i].Path >= path，供 sort.Search 使用。
func entryPathAtLeast(entries []core.Entry, path string) func(int) bool {
	return func(i int) bool { return entries[i].Path >= path }
}

// isChangedPath 判断路径是否属于本次的变化条目（Added 或 Changed）。
// 两个切片由 Compare 的归并输出保证按 Path 升序，故可二分查找。
// 语义等价于旧的 r.added[path] || r.changed[path]：标记所有变化文件，
// 包括读取失败被跳过的；调用方据此把“变化但未处理成功”的文件排除在新版本外。
func (r *run) isChangedPath(path string) bool {
	for _, entries := range [][]core.Entry{r.changes.Added, r.changes.Changed} {
		i := sort.Search(len(entries), entryPathAtLeast(entries, path))
		if i < len(entries) && entries[i].Path == path {
			return true
		}
	}
	return false
}

// formatElapsed 与全量引擎一致：>=1h 用 h、>=1m 用 m、否则用 s，两位小数。
func formatElapsed(d time.Duration) string {
	seconds := d.Seconds()
	switch {
	case seconds >= 3600:
		return fmt.Sprintf("%.2fh", seconds/3600)
	case seconds >= 60:
		return fmt.Sprintf("%.2fm", seconds/60)
	default:
		return fmt.Sprintf("%.2fs", seconds)
	}
}
