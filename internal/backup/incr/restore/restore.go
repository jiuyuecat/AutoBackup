// Package restore 把一个增量备份版本恢复到目标目录。
//
// 规格见 docs/DEVELOPMENT.md 第 15.2、15.3 节。本包只读取索引库与 dblock
// 卷，不修改索引库；块内容一律重新计算 SHA256 校验。任何情况下都不得把
// 数据写到恢复目标目录之外：清单路径先按清单约定校验，再转换成本机路径用
// filepath.IsLocal 二次确认，并且拒绝经由目标目录中已存在的符号链接写文件。
//
// 备份卷的目录来自 config.Task.TargetPath（任务的备份目标），恢复目的地
// 来自 Options.TargetDir。两者必须区分：恢复到空目录是 P3 的验收条件。
package restore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/restorecommon"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
	"autobackup/internal/taskpause"
)

// 冲突策略取值，与 DEVELOPMENT 15.1/15.2 一致；具体行为与上限由
// restorecommon 统一定义。
const (
	ConflictOverwrite = restorecommon.ConflictOverwrite
	ConflictSkip      = restorecommon.ConflictSkip
	ConflictRename    = restorecommon.ConflictRename
)

// restoreLogInterval 控制逐文件进度日志的节流间隔。
const restoreLogInterval = 3 * time.Second

// maxReportItems 限制报告里警告/错误列表的条目数；超出部分只在日志中汇总，
// 避免坏索引或大量不可写文件把报告和 API 响应撑大。
const maxReportItems = 500

// blockQueryCache 缓存一次恢复/导出运行内读取的块序列与块记录。
//
// 同内容文件共享同一个 blockset，而恢复与导出按文件顺序读取；逐文件重复
// 查询索引库没有意义。缓存生命周期仅限一次运行，不跨请求复用；只缓存成功
// 结果，查询失败仍返回原错误，后续引用会重新查询。
//
// 当前恢复的串行旧路径与导出都是单 goroutine 消费缓存；双缓冲恢复流水线
// 中生产者（只读预取）与消费者（写文件）会并发查询，互斥锁保证缓存本身安全。
type blockQueryCache struct {
	mu        sync.Mutex
	blockSets map[int64]*index.BlockSet
	sequences map[int64][]index.BlockSetEntry
	blocks    map[int64]*index.Block

	// hook 由本包测试注入，生产入口恒为 nil，不常驻包级状态。
	hook func(kind string)
}

// newBlockQueryCache 创建空缓存；hook 仅测试注入，生产传 nil。
func newBlockQueryCache(hook func(kind string)) *blockQueryCache {
	return &blockQueryCache{
		blockSets: make(map[int64]*index.BlockSet),
		sequences: make(map[int64][]index.BlockSetEntry),
		blocks:    make(map[int64]*index.Block),
		hook:      hook,
	}
}

// blockSet 按 ID 返回块序列；首次查询后缓存成功结果。
func (c *blockQueryCache) blockSet(ctx context.Context, db *index.DB, id int64) (*index.BlockSet, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.blockSets[id]; ok {
		return cached, nil
	}
	if c.hook != nil {
		c.hook("blockset")
	}
	blockSet, err := db.GetBlockSet(ctx, id)
	if err != nil {
		return nil, err
	}
	c.blockSets[id] = blockSet
	return blockSet, nil
}

// blockSetEntries 返回块序列的块列表；首次查询后缓存成功结果（包括空列表）。
func (c *blockQueryCache) blockSetEntries(ctx context.Context, db *index.DB, id int64) ([]index.BlockSetEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.sequences[id]; ok {
		return cached, nil
	}
	if c.hook != nil {
		c.hook("blocksetentry")
	}
	entries, err := db.ListBlockSetEntries(ctx, id)
	if err != nil {
		return nil, err
	}
	c.sequences[id] = entries
	return entries, nil
}

// block 按 ID 返回块记录；首次查询后缓存成功结果。
func (c *blockQueryCache) block(ctx context.Context, db *index.DB, id int64) (*index.Block, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.blocks[id]; ok {
		return cached, nil
	}
	if c.hook != nil {
		c.hook("block")
	}
	block, err := db.GetBlock(ctx, id)
	if err != nil {
		return nil, err
	}
	c.blocks[id] = block
	return block, nil
}

// primeBlocks 用一次（或按 500 分批的几次）IN 查询批量载入块记录并写缓存，
// 之后 block() 对这些 ID 直接命中，不再逐条 GetBlock。
//
// 未命中的 ID 不写入缓存，后续 block() 仍按 GetBlock 的 ErrNotFound 语义返回；
// hook 按“本次载入的块记录条数”逐条调用，与逐条查询时的计数口径一致，方便
// 测试对拍。ids 为空或全部已缓存时直接返回 nil。
func (c *blockQueryCache) primeBlocks(ctx context.Context, db *index.DB, ids []int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// 只查询缓存中还没有的 ID；重复 ID 由 uniquePositiveIDs 去重。
	missing := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if _, ok := c.blocks[id]; ok {
			continue
		}
		missing = append(missing, id)
	}
	if len(missing) == 0 {
		return nil
	}

	fetched, err := db.ListBlocksByIDs(ctx, missing)
	if err != nil {
		return err
	}
	// 按 missing 的顺序写缓存并触发 hook，保持与逐条查询一致的可观测顺序。
	for _, id := range missing {
		if block, ok := fetched[id]; ok {
			c.blocks[id] = block
			if c.hook != nil {
				c.hook("block")
			}
		}
	}
	return nil
}

// Options 是恢复引擎的配置。
//
// IndexDir 是 {data-dir}/index，备份卷目录取 Restore 参数中的
// config.Task.TargetPath；TargetDir 是恢复目的地，不是备份目标。
type Options struct {
	IndexDir  string // {data-dir}/index
	TaskID    string
	TargetDir string
	Conflict  string // overwrite|skip|rename；空=overwrite
	// Kind/JobID 写入 state.Active 供系统状态页区分作业类型；由恢复作业
	// 管理器注入（"restore" + 作业 ID）。直接调用引擎时留空即可。
	Kind  string
	JobID string
	Log   *logfile.Logger
	Bus   *state.Bus

	// OnProgress 可选：每恢复/跳过一个条目后回调 (成功文件数, 跳过数, 成功字节数)。
	// 按字节/时间节流，终态强制上报；done 值直接取报告，保证单调不减。
	// nil 时不回调，保持旧调用方行为不变。
	OnProgress func(restored, skipped, bytes int64)

	// OnWarning 可选：每产生一条告警后回调其原文（含 flushSuppressed 在末尾
	// 追加的截断汇总行），与 Report.Warnings 一一对应、顺序一致。终态以
	// Report.Warnings 为准。nil 时不回调。
	OnWarning func(msg string)
}

// Engine 是增量恢复引擎。只持有配置，不保存单次恢复状态，可被多个任务
// 复用；Restore 可并发调用（每次调用使用独立的 run 状态）。
type Engine struct {
	indexDir   string
	taskID     string
	kind       string
	jobID      string
	targetDir  string
	conflict   string
	log        *logfile.Logger
	bus        *state.Bus
	onProgress func(restored, skipped, bytes int64)
	onWarning  func(msg string)

	// blockQueryHook/blockReadHook 由本包测试通过同包字段注入，生产路径恒为
	// nil；不作为包级状态常驻。
	blockQueryHook func(kind string)
	blockReadHook  func()
}

// New 创建恢复引擎。Conflict 为空时按 overwrite 处理；非法值由 Restore
// 在预检阶段返回错误。
func New(opts Options) *Engine {
	conflict := strings.ToLower(strings.TrimSpace(opts.Conflict))
	if conflict == "" {
		conflict = ConflictOverwrite
	}
	return &Engine{
		indexDir:   opts.IndexDir,
		taskID:     opts.TaskID,
		kind:       opts.Kind,
		jobID:      opts.JobID,
		targetDir:  opts.TargetDir,
		conflict:   conflict,
		log:        opts.Log,
		bus:        opts.Bus,
		onProgress: opts.OnProgress,
		onWarning:  opts.OnWarning,
	}
}

// Request 描述一次恢复的范围。
type Request struct {
	VersionID int64    // fileset ID；0=最新
	Paths     []string // 相对路径（'/' 分隔）；空=整版本；目录前缀匹配其下全部条目
}

// Report 汇总一次恢复的结果。
//
// Restored/Bytes 只统计成功恢复的普通文件（目录与符号链接不计入，与进度
// 的“选中文件数”一致）。Skipped 统计因冲突策略、非法路径、大小写冲突而
// 被跳过的条目；符号链接创建失败按规格只记录 Warnings。Errors 记录导致
// 文件恢复失败的问题（块缺失、哈希不符、写入失败）；单个文件失败不会中断
// 其余文件。
type Report struct {
	Restored int64
	Skipped  int64
	Bytes    int64
	Warnings []string
	Errors   []string
}

// Restore 按版本/路径范围恢复。
//
// 预检失败、版本不存在、索引库打不开、目标目录不可写返回 error；ctx 取消
// 返回 ctx.Err()，已恢复的文件保留，当前临时文件被清理。
func (e *Engine) Restore(ctx context.Context, req Request, task config.Task) (Report, error) {
	if ctx == nil {
		return Report{}, errors.New("context 不能为空")
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}

	r, err := e.prepare(ctx, req, task)
	if err != nil {
		return Report{}, err
	}
	defer r.close()

	_, err = r.run(ctx)
	r.flushSuppressed()
	return r.report, err
}

// prepare 完成参数校验、版本解析、目标目录准备与恢复范围筛选。
func (e *Engine) prepare(ctx context.Context, req Request, task config.Task) (*restoreRun, error) {
	if err := e.validate(task); err != nil {
		return nil, err
	}

	dbPath := filepath.Join(e.indexDir, e.taskID+".db")
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("任务 %s 的索引库不存在: %s", e.taskID, dbPath)
		}
		return nil, fmt.Errorf("检查索引库失败 %s: %w", dbPath, err)
	}
	db, err := index.Open(dbPath)
	if err != nil {
		return nil, err
	}
	closeDB := func() { _ = db.Close() }

	fileSet, err := e.resolveFileSet(ctx, db, req.VersionID)
	if err != nil {
		closeDB()
		return nil, err
	}

	all, err := db.ListFileLookupsByFileSet(ctx, fileSet.ID)
	if err != nil {
		closeDB()
		return nil, err
	}

	root, err := prepareTargetDir(e.targetDir)
	if err != nil {
		closeDB()
		return nil, err
	}

	volumeDir, err := prepareVolumeDir(task.TargetPath)
	if err != nil {
		closeDB()
		return nil, err
	}

	selected, warnings := selectFileLookups(all, req.Paths)

	r := &restoreRun{
		db:              db,
		fileSet:         fileSet,
		taskID:          e.taskID,
		kind:            e.kind,
		jobID:           e.jobID,
		root:            root,
		conflict:        e.conflict,
		caseInsensitive: fsutil.CaseInsensitiveFS(root),
		log:             e.log,
		bus:             e.bus,
		onProgress:      e.onProgress,
		onWarning:       e.onWarning,
		started:         time.Now(),
		entries:         selected,
		report:          Report{Warnings: warnings, Errors: []string{}},
		seenFold:        make(map[string]string),
		dirRemap:        make(map[string]string),
		checked:         make(map[string]bool),
		blocks:          newBlockStore(volumeDir),
		cache:           newBlockQueryCache(e.blockQueryHook),
		blockHook:       e.blockReadHook,
	}
	for _, f := range selected {
		if f.Type != "file" {
			continue
		}
		r.filesTotal++
		if f.Size > 0 {
			r.bytesTotal += f.Size
		}
	}
	// 选范围阶段的告警已写入 Report.Warnings，这里补一次回调让流式列表与
	// 终态一一对应（finish 以 Report.Warnings 整体替换，内容不变）。
	for _, w := range warnings {
		if e.onWarning != nil {
			e.onWarning(w)
		}
		if e.log != nil {
			e.log.Warn("%s", w)
		}
	}
	return r, nil
}

// validate 检查恢复参数与任务身份是否一致。
func (e *Engine) validate(task config.Task) error {
	if strings.TrimSpace(e.indexDir) == "" {
		return errors.New("索引目录不能为空")
	}
	if strings.TrimSpace(e.taskID) == "" {
		return errors.New("任务 ID 不能为空")
	}
	if strings.TrimSpace(e.targetDir) == "" {
		return errors.New("恢复目标目录不能为空")
	}
	if !isConflictPolicy(e.conflict) {
		return fmt.Errorf("冲突策略 %q 无效，必须是 overwrite、skip 或 rename", e.conflict)
	}
	if strings.TrimSpace(task.TargetPath) == "" {
		return errors.New("任务的目标目录不能为空，无法定位备份卷")
	}
	if task.ID != "" && task.ID != e.taskID {
		return fmt.Errorf("任务 ID 不一致：配置为 %q，恢复参数为 %q", task.ID, e.taskID)
	}
	if task.Type != "" && task.Type != config.TaskTypeIncremental {
		return fmt.Errorf("任务 %s 的类型是 %q，增量恢复只支持 %q 任务", e.taskID, task.Type, config.TaskTypeIncremental)
	}
	return nil
}

// resolveFileSet 解析目标版本：0 表示最新版本。
func (e *Engine) resolveFileSet(ctx context.Context, db *index.DB, versionID int64) (*index.FileSet, error) {
	if versionID == 0 {
		fileSet, err := db.LatestFileSet(ctx)
		if errors.Is(err, index.ErrNotFound) {
			return nil, fmt.Errorf("任务 %s 没有可恢复的版本", e.taskID)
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

// prepareTargetDir 创建恢复目标目录并解析其真实路径，后续所有目标路径都
// 以真实路径为根，避免目标目录本身是符号链接时越界。
func prepareTargetDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("解析恢复目标目录 %q 失败: %w", dir, err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", fmt.Errorf("创建恢复目标目录失败 %s: %w", abs, err)
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("解析恢复目标目录真实路径失败 %s: %w", abs, err)
	}
	fi, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("检查恢复目标目录失败 %s: %w", root, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("恢复目标路径不是目录: %s", root)
	}
	// 提前确认目标目录可写，把“目标不可写”作为整体错误返回，而不是每个
	// 文件各记一条错误。
	probe, err := os.CreateTemp(root, ".autobackup-restore-probe-*")
	if err != nil {
		return "", fmt.Errorf("恢复目标目录不可写 %s: %w", root, err)
	}
	probePath := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probePath)
	return root, nil
}

// prepareVolumeDir 确认备份目标目录存在且是目录。
func prepareVolumeDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("解析备份目标目录 %q 失败: %w", dir, err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("备份目标目录不存在: %s", abs)
		}
		return "", fmt.Errorf("检查备份目标目录失败 %s: %w", abs, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("备份目标路径不是目录: %s", abs)
	}
	return abs, nil
}

// selectFileLookups 按请求范围筛选版本条目。范围为空表示整版本；否则按
// 精确匹配或目录前缀匹配。返回选中条目（保持索引库的 path 顺序）与无效
// 范围的告警。
func selectFileLookups(all []index.FileLookup, paths []string) ([]index.FileLookup, []string) {
	if len(paths) == 0 {
		return all, nil
	}

	wanted := make([]string, 0, len(paths))
	warnings := make([]string, 0)
	for _, p := range paths {
		norm, err := normalizeRelPath(p)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("恢复范围 %q 无效，已忽略: %v", p, err))
			continue
		}
		wanted = append(wanted, norm)
	}
	if len(wanted) == 0 {
		return nil, warnings
	}

	selected := make([]index.FileLookup, 0, len(all))
	matched := make([]bool, len(wanted))
	for _, f := range all {
		// 版本里的条目路径同样按平台规范化后再比较：Windows 备份/外部
		// 清单中可能出现 a\b，与用户传入的 a/b 必须视为同一路径。
		entryPath, err := normalizeRelPath(f.Path)
		if err != nil {
			continue
		}
		for i, want := range wanted {
			if entryPath == want || strings.HasPrefix(entryPath, want+"/") {
				selected = append(selected, f)
				matched[i] = true
				break
			}
		}
	}
	for i, want := range wanted {
		if !matched[i] {
			warnings = append(warnings, fmt.Sprintf("恢复范围 %q 在版本中不存在", want))
		}
	}
	return selected, warnings
}

// restoreRun 汇总一次恢复的可变状态。
//
// 双缓冲恢复时由两个 goroutine 共享：主 goroutine（消费者）独占目标目录、
// report/进度字段与竞争策略状态；后台生产者只做只读预取（块序列查询与读卷），
// 不触碰 target 目录与 report。底层 blockStore 与 blockQueryCache 自带互斥，
// 可并发访问。warnMu 保护 report.Warnings 与截断计数，保证告警回调与报告
// 顺序一致（与导出侧一致，为未来可能的生产者告警留出安全边界）。
type restoreRun struct {
	db      *index.DB
	fileSet *index.FileSet
	taskID  string
	kind    string
	jobID   string

	root     string
	conflict string
	// caseInsensitive 在 prepare 时探测一次，避免每个条目创建探测文件。
	caseInsensitive bool
	log             *logfile.Logger
	bus             *state.Bus

	entries []index.FileLookup

	report Report

	started    time.Time
	onProgress func(restored, skipped, bytes int64)
	onWarning  func(msg string)

	filesTotal int64
	bytesTotal int64
	filesDone  int64
	bytesDone  int64
	curBytes   int64

	// seenFold 记录已处理的路径（小写折叠），仅大小写不敏感的目标使用。
	seenFold map[string]string
	// dirRemap 记录 rename 策略下被改名的目录：原相对路径 -> 实际相对路径。
	dirRemap map[string]string
	// checked 缓存已确认存在且不是符号链接的目录。
	checked map[string]bool

	dirMetas []dirMeta

	blocks *blockStore
	// cache 缓存本次运行读取的块序列与块记录，生命周期与 run 相同。
	cache *blockQueryCache
	// blockHook 由本包测试注入（块读取前调用），生产路径恒为 nil。
	blockHook func()

	lastLog time.Time

	// activeAt/activeBytes 记录上次进度上报的时间与字节数，用于逐块节流。
	activeAt    time.Time
	activeBytes int64

	// progressAt/progressBytes 记录上次回调的时点与字节数，用于回调节流；
	// progressSent 保证终态强制上报一次。
	progressAt    time.Time
	progressBytes int64
	progressSent  bool

	// warnMu 保护 report.Warnings、suppressedWarnings 与 onWarning 回调的串行
	// 追加。双缓冲恢复的生产者只做只读预取，目前不产生告警；加锁与导出侧保持
	// 一致，保证将来生产者告警时回调与报告仍一一对应、顺序一致。
	warnMu             sync.Mutex
	suppressedWarnings int
	suppressedErrors   int
}

// dirMeta 是待恢复的目录元数据。文件写完后按深度从深到浅应用，避免写文件
// 改变目录的 mtime。
type dirMeta struct {
	path string
	meta fsutil.Meta
}

// run 执行恢复：按 path 顺序处理条目（父目录先于子项），最后统一恢复目录
// 元数据。
//
// 普通文件走双缓冲流水线：后台生产者预读下一批块，主 goroutine 同时写当前
// 批，磁盘读取与目标文件写入重叠。restorePrefetchDisabled（仅测试）时退回
// 逐块串行旧路径，用于对拍。
func (r *restoreRun) run(ctx context.Context) (Report, error) {
	// started 在 prepare 中赋值，进度上报用它写 Active.StartedAt 供前端计算 ETA。
	started := r.started
	r.info("[恢复] 版本 %d（%s），选中 %d 个文件，目标 %s",
		r.fileSet.ID, r.fileSet.Timestamp, r.filesTotal, r.root)
	r.updateActive("", true)
	defer r.clearActive()
	// 终态强制上报一次，保证被节流的计数收敛到最终报告（含成功/取消/出错路径）。
	defer r.emitProgress(true)

	if restorePrefetchDisabled {
		for _, entry := range r.entries {
			if err := ctx.Err(); err != nil {
				return r.report, err
			}
			if err := taskpause.Wait(ctx); err != nil {
				return r.report, err
			}
			if err := r.restoreEntry(ctx, entry); err != nil {
				return r.report, err
			}
		}
		r.applyDirMetas()
		r.logFinished(started)
		return r.report, nil
	}

	if err := r.runPipelined(ctx); err != nil {
		return r.report, err
	}

	r.applyDirMetas()
	r.logFinished(started)
	return r.report, nil
}

// runPipelined 执行双缓冲恢复主循环。
//
// 段划分把连续文件批与单个非文件条目分开；文件批进入 jobs 通道由生产者预读，
// 非文件条目由主 goroutine 按原位置处理。任一时刻最多“正在写的 1 批 + 已读
// 好的 1 批”驻留内存。所有会修改目标目录/报告状态的逻辑都在主 goroutine。
func (r *restoreRun) runPipelined(ctx context.Context) error {
	segments := r.sliceRestoreSegments()

	jobs := make(chan restoreBatchJob, 1)
	results := make(chan restoreBatchResult, 1)
	pipeCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.runRestoreBatchProducer(pipeCtx, jobs, results)
	}()
	// 清理顺序：先取消（唤醒阻塞在 channel 上的生产者），再关 jobs 并等待，
	// 保证主 goroutine 返回前生产者一定已退出，不会在 run 状态被回收后继续
	// 读取。生产者只读块、不写目标目录，取消是安全的。
	defer func() {
		cancel()
		close(jobs)
		wg.Wait()
	}()

	next := 0
	// pipeErr 优先父 ctx.Err()（保持“取消返回 ctx.Err()”语义，含 DeadlineExceeded），
	// 其次内部管道的取消。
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
		case jobs <- restoreBatchJob{entries: r.entries[seg.filesStart:seg.filesEnd], index: seg.batch}:
			return true, nil
		case <-pipeCtx.Done():
			return false, pipeErr()
		}
	}
	// receiveBatch 等待生产者交回一批已预读的数据。
	receiveBatch := func() (*preparedRestoreBatch, error) {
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
	var pending *preparedRestoreBatch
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
			// 非文件条目按原位置处理；不增加 files/bytes。
			if err := r.restoreEntry(ctx, seg.entry); err != nil {
				return err
			}
			continue
		}
		if !havePending {
			// 切段与发送顺序一致，正常不会发生；防御性报错避免静默丢数据。
			return errRestorePipelineInternal
		}
		prepared := pending
		pending, havePending = nil, false

		// 先发送下一批，让生产者在主 goroutine 写当前批时开始读下一批。
		ok, err := sendNextFileBatch()
		if err != nil {
			return err
		}
		restorePipelineEvent("write-start", seg.batch)
		if err := r.writePrepared(ctx, prepared); err != nil {
			return err
		}
		restorePipelineEvent("write-done", seg.batch)
		if ok {
			prepared, err := receiveBatch()
			if err != nil {
				return err
			}
			pending, havePending = prepared, true
		}
	}
	return nil
}

// logFinished 写恢复完成日志。
func (r *restoreRun) logFinished(started time.Time) {
	elapsed := time.Since(started)
	if elapsed < 0 {
		elapsed = 0
	}
	r.info("[%s] 恢复完成 — %d files, 用时 %s, %s",
		r.taskID, r.report.Restored, formatElapsed(elapsed), r.root)
}

// close 释放索引库与打开的 dblock 句柄。
func (r *restoreRun) close() {
	if r.blocks != nil {
		r.blocks.close()
	}
	if r.db != nil {
		if err := r.db.Close(); err != nil && r.log != nil {
			r.log.Warn("关闭索引库失败: %v", err)
		}
	}
}

// info 写 INFO 日志；Log 为 nil 时忽略。
func (r *restoreRun) info(format string, args ...any) {
	if r.log != nil {
		r.log.Info(format, args...)
	}
}

// warnf 记录一条警告并写 WARN 日志；超过上限后只累计计数，由
// flushSuppressed 统一输出汇总，避免日志与报告无限增长。warnMu 保证与未来的
// 生产者告警串行追加，回调与 Warnings 一一对应。
func (r *restoreRun) warnf(format string, args ...any) {
	r.warnMu.Lock()
	defer r.warnMu.Unlock()
	if len(r.report.Warnings) >= maxReportItems {
		r.suppressedWarnings++
		return
	}
	msg := fmt.Sprintf(format, args...)
	r.report.Warnings = append(r.report.Warnings, msg)
	if r.onWarning != nil {
		r.onWarning(msg)
	}
	if r.log != nil {
		r.log.Warn("%s", msg)
	}
}

// errorf 记录一条文件级错误并写 ERROR 日志；超过上限后只累计计数。
func (r *restoreRun) errorf(format string, args ...any) {
	if len(r.report.Errors) >= maxReportItems {
		r.suppressedErrors++
		return
	}
	msg := fmt.Sprintf(format, args...)
	r.report.Errors = append(r.report.Errors, msg)
	if r.log != nil {
		r.log.Error("%s", msg)
	}
}

// flushSuppressed 把被截断的警告/错误以一条提示追加到报告，并写汇总日志。
func (r *restoreRun) flushSuppressed() {
	r.warnMu.Lock()
	if r.suppressedWarnings > 0 {
		msg := fmt.Sprintf("另有 %d 条警告未显示（仅保留前 %d 条，详见日志）",
			r.suppressedWarnings, maxReportItems)
		r.report.Warnings = append(r.report.Warnings, msg)
		// 截断汇总行也是终态 Warnings 的一条，必须回调保证流式列表一致。
		if r.onWarning != nil {
			r.onWarning(msg)
		}
		if r.log != nil {
			r.log.Warn("恢复警告过多：%d 条未进入报告（仅保留前 %d 条）",
				r.suppressedWarnings, maxReportItems)
		}
	}
	r.warnMu.Unlock()
	if r.suppressedErrors > 0 {
		r.report.Errors = append(r.report.Errors,
			fmt.Sprintf("另有 %d 条错误未显示（仅保留前 %d 条，详见日志）",
				r.suppressedErrors, maxReportItems))
		if r.log != nil {
			r.log.Error("恢复错误过多：%d 条未进入报告（仅保留前 %d 条）",
				r.suppressedErrors, maxReportItems)
		}
	}
}

// skipWarn 计入跳过并记录警告（非法路径、大小写冲突等）。
func (r *restoreRun) skipWarn(format string, args ...any) {
	r.report.Skipped++
	r.emitProgress(false)
	r.warnf(format, args...)
}

// skipQuiet 计入跳过但只写 INFO 日志（用户选择的冲突策略，不是异常）。
// 静默跳过仍要递增 Skipped 并回调，保证“已跳过”卡片实时更新。
func (r *restoreRun) skipQuiet(format string, args ...any) {
	r.report.Skipped++
	r.emitProgress(false)
	if r.log != nil {
		r.log.Info(format, args...)
	}
}

// logEntry 节流记录逐文件进度日志。
func (r *restoreRun) logEntry(path string) {
	if r.log == nil {
		return
	}
	now := time.Now()
	if !r.lastLog.IsZero() && now.Sub(r.lastLog) < restoreLogInterval {
		return
	}
	r.lastLog = now
	r.log.Info("[恢复] %s", path)
}

// formatElapsed 与全量引擎一致：>=1h 用 h、>=1m 用 m，否则用 s，两位小数。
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
