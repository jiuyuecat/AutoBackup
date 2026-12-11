// Package incr 编排一次增量备份：预检、扫描、变化文件切块与去重、封卷、
// 写 dlist、提交 fileset，以及失败/取消时的清理。
//
// 规格见 docs/DEVELOPMENT.md 第 9 节。卷格式由 volume 子包负责、索引库由
// index 子包负责，本包只做编排，不重复实现格式细节。
//
// v1 串行处理变化文件，保证 dblock 写入、索引库写入与 fileset 组装始终是
// 单写者。
package incr

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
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
)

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

	r, err := p.prepare(ctx, task)
	if err != nil {
		return result, err
	}
	defer r.close()

	result, err = r.run(ctx)
	if err != nil && !r.committed {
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

	source string
	target string

	startedAt time.Time

	db   *index.DB
	lock fsutil.Lock

	previous        []scan.PreviousEntry
	previousLookups map[string]index.FileLookup
	previousFileSet *index.FileSet

	// 运行前卷状态核对的结果：usableBlockVolumes 标记磁盘上确实存在的
	// dblock 卷；repointBlocks 记录卷缺失但仍在索引库中的块，封卷时改为
	// 指向新卷。
	usableBlockVolumes map[int64]bool
	repointBlocks      map[blockKey]int64

	current []core.Entry
	changes scan.Changes
	added   map[string]bool
	changed map[string]bool
	chunker *chunk.Chunker

	// 块与当前数据卷
	blocks           map[blockKey]*pendingBlock
	currentListItems map[string][]byte
	writer           *volume.BlockWriter

	// 已完成的变化条目
	staged    map[string]*pendingFile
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

	uploadedBlocks int64
	uploadedBytes  int64
	reusedBlocks   int64

	createdVolumes []createdVolume
	committed      bool
	warnings       []string
}

// run 执行预检之后的一次完整备份。
func (r *run) run(ctx context.Context) (Result, error) {
	var result Result
	// 先迁移旧版 .tmp，保证上一次中断留下的 pending 清单仍能被本次清理/对账
	// 使用。随后所有返回路径（成功、无变化、失败、取消）都尝试删除空的 tmp；
	// 非空目录（例如仍存在 pending 清单或其他任务的临时文件）保留。
	volume.MigrateLegacyTempDir(r.target)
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
	r.warnings = append(r.warnings, warnings...)
	if err != nil {
		return result, err
	}
	r.current = entries

	r.fileCount, r.totalSize = countCurrent(entries)
	result.Files = r.fileCount
	result.Bytes = r.totalSize

	r.changes = scan.Compare(r.previous, entries)
	r.added = make(map[string]bool, len(r.changes.Added))
	for _, entry := range r.changes.Added {
		r.added[entry.Path] = true
	}
	r.changed = make(map[string]bool, len(r.changes.Changed))
	for _, entry := range r.changes.Changed {
		r.changed[entry.Path] = true
	}

	if len(r.changes.Added) == 0 && len(r.changes.Changed) == 0 && len(r.changes.Deleted) == 0 {
		r.info("[%s] 无变化，跳过新版本", r.task.ID)
		r.journal.clear()
		r.removeEmptyTmpDir()
		return result, nil
	}

	if err := r.processChanges(ctx); err != nil {
		return result, err
	}
	if err := r.sealCurrent(ctx); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	records, files, bytes, err := r.buildFileList(ctx)
	if err != nil {
		return result, err
	}
	result.Files = files
	result.Bytes = bytes

	if err := ctx.Err(); err != nil {
		return result, err
	}

	dlist, err := r.writeDList(records, files, bytes)
	if err != nil {
		return result, err
	}
	if err := r.commitFileSet(records, files, bytes, dlist); err != nil {
		return result, err
	}

	r.committed = true
	result.NewVersion = true
	result.Timestamp = r.startedAt.UTC().Format(time.RFC3339)

	// 版本提交成功：pending 清单里不应再有本任务的卷，删除清单文件。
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
	if task.DblockSize == 0 {
		task.DblockSize = defaultDblockSize
	}
	if task.DblockSize < 0 {
		return nil, fmt.Errorf("数据卷大小 %d 无效：不能为负数", task.DblockSize)
	}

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

	r := &run{
		p:                  p,
		task:               task,
		source:             source,
		target:             target,
		startedAt:          p.now(),
		db:                 db,
		previousLookups:    make(map[string]index.FileLookup),
		usableBlockVolumes: make(map[int64]bool),
		repointBlocks:      make(map[blockKey]int64),
		added:              make(map[string]bool),
		changed:            make(map[string]bool),
		chunker:            chunker,
		blocks:             make(map[blockKey]*pendingBlock),
		currentListItems:   make(map[string][]byte),
		staged:             make(map[string]*pendingFile),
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

// warn 记录一条警告并写 WARN 日志。清理阶段的警告也通过它进入 Result。
func (r *run) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.warnings = append(r.warnings, msg)
	if r.p.log != nil {
		r.p.log.Warn("%s", msg)
	}
}

// sortEntriesByPath 按 Path 升序排列，供串行处理与清单生成使用。
func sortEntriesByPath(entries []core.Entry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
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
