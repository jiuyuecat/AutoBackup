// Package repair 对增量备份执行校验、影响分析与坏卷修复。
//
// 当前范围：
//   - 校验 dblock/dindex/dlist 是否存在、大小与哈希是否与索引库一致；
//   - 校验 dblock 内每个块的内容哈希，定位坏块；
//   - 列出坏 dblock 影响的文件与版本；
//   - 重建缺失或损坏的 dindex；
//   - 从源目录重新切块，恢复坏 dblock 中仍能从源文件找到的块，写入新卷。
//
// 本包负责任务级修复逻辑，不负责调度器暂停和作业状态；这些由 repairjob 管理。
package repair

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
)

const (
	defaultBlocksize  = 1 << 20
	defaultDblockSize = 50 << 20
	// maxReportItems 限制报告里文件/版本列表的条目数；Count/Truncated 保留完整数量。
	maxReportItems = 500
)

// Mode 是校验/修复模式。
type Mode string

const (
	// ModeVerify 只校验并生成影响报告，不修改任何卷或索引库。
	ModeVerify Mode = "verify"
	// ModeRepair 校验后自动重建 dindex、从源目录补块并写入新 dblock。
	ModeRepair Mode = "repair"
)

// Progress 是修复过程中上报的进度快照。
type Progress struct {
	Phase           string `json:"phase"`
	VolumesTotal    int    `json:"volumes_total"`
	VolumesChecked  int    `json:"volumes_checked"`
	BadVolumes      int    `json:"bad_volumes"`
	BlocksTotal     int    `json:"blocks_total"`
	BlocksChecked   int    `json:"blocks_checked"`
	BlocksRecovered int    `json:"blocks_recovered"`
	CurrentVolume   string `json:"current_volume"`
}

// BadVolume 描述一个检测到问题的卷。
type BadVolume struct {
	Name          string `json:"name"`
	Type          string `json:"type"`
	Problem       string `json:"problem"`
	Blocks        int    `json:"blocks"`
	AffectedFiles int    `json:"affected_files"`
}

// Report 是一次校验/修复的结果。切片字段可能被截断，调用方应同时检查
// Truncated 标志；Counts 保留完整数量。
type Report struct {
	Mode                   Mode        `json:"mode"`
	VolumesChecked         int         `json:"volumes_checked"`
	BadVolumes             []BadVolume `json:"bad_volumes"`
	AffectedFiles          []string    `json:"affected_files"`
	AffectedFilesCount     int         `json:"affected_files_count"`
	AffectedFilesTruncated bool        `json:"affected_files_truncated"`
	AffectedVersions       []string    `json:"affected_versions"`
	RepairedMetadata       []string    `json:"repaired_metadata"`
	// UnrepairableVolumes 记录无法通过现有卷/源目录恢复的问题（目前是
	// manifest 缺失或损坏）；它们不进入 BadVolumes，避免被当作可重复
	// 尝试修复的坏卷。
	UnrepairableVolumes []string `json:"unrepairable_volumes"`
	RecoveredBlocks     int      `json:"recovered_blocks"`
	UnrecoveredBlocks   int      `json:"unrecovered_blocks"`
	UnrecoverableFiles  []string `json:"unrecoverable_files"`
	Warnings            []string `json:"warnings"`
	Errors              []string `json:"errors"`
}

// Options 是 Run 的输入。
type Options struct {
	Task       config.Task
	IndexPath  string          // {data-dir}/index/{taskid}.db
	Log        *logfile.Logger // 可为 nil
	Now        func() time.Time
	VerifyOnly bool
	// ReuseVerifyPlan 表示这是一个“校验后立即修复”的作业：先尝试复用上次
	// verify 落盘的块级修复计划（签名/TTL 校验通过则跳过整轮 inspect）。
	// 不传（false）时保持原有全量扫描行为，API 向后兼容。
	ReuseVerifyPlan bool
	// PlanHook 仅供本包测试观察是否命中计划复用；生产入口恒为 nil。
	PlanHook func(used bool)
	// Progress 由作业管理器设置；回调可能被高频调用，实现方应快速返回。
	Progress func(Progress)
}

// ErrIndexUnavailable 表示索引库不可用，无法进行影响分析或修复。
var ErrIndexUnavailable = errors.New("增量索引库不可用")

// 校验并行化的包级测试钩子。生产入口恒为默认状态：
//   - inspectParallel=false 走串行参考路径，供对拍测试逐字段比对；
//   - inspectBlockWorkers=0 表示按 CPU 核数决定 worker 数。
//
// 这两个变量只在测试中被修改，生产代码不写入。
var (
	inspectParallel     = true
	inspectBlockWorkers = 0
)

// maxInspectBlockWorkers 是块级解压+哈希的并发上限。同时在内存的块数约为
// worker 数 × 单块大小（默认块 1MiB），32 上限对应约 32MiB，可控。
const maxInspectBlockWorkers = 32

// inspectWorkerCount 返回块级 worker 数。读不到 CPU 核数时退化为 4。
func inspectWorkerCount() int {
	n := inspectBlockWorkers
	if n == 0 {
		n = runtime.NumCPU()
		if n <= 0 {
			n = 4
		}
	}
	if n < 1 {
		n = 1
	}
	if n > maxInspectBlockWorkers {
		n = maxInspectBlockWorkers
	}
	return n
}

// Run 执行一次校验/修复。err 只表示整体失败（参数、索引库、目标目录不可用等）；
// 单个卷或文件的问题写入 Report。
func Run(ctx context.Context, opts Options) (report Report, err error) {
	return runWith(ctx, opts, nil)
}

// runWith 是 Run 的实现，sourceScanHook 只由本包测试通过 runWith 注入，
// 生产入口 Run 传 nil。
func runWith(ctx context.Context, opts Options, sourceScanHook func()) (report Report, err error) {
	if ctx == nil {
		return Report{}, errors.New("校验/修复上下文不能为空")
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}

	task := opts.Task
	if strings.TrimSpace(task.ID) == "" {
		return Report{}, errors.New("校验/修复任务 ID 不能为空")
	}
	if strings.TrimSpace(task.TargetPath) == "" {
		return Report{}, errors.New("校验/修复任务的目标目录不能为空")
	}
	if strings.TrimSpace(opts.IndexPath) == "" {
		return Report{}, fmt.Errorf("%w: 未指定索引库路径", ErrIndexUnavailable)
	}
	if task.Blocksize <= 0 {
		task.Blocksize = defaultBlocksize
	}
	if task.DblockSize <= 0 {
		task.DblockSize = defaultDblockSize
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}
	mode := ModeRepair
	if opts.VerifyOnly {
		mode = ModeVerify
	}

	// 索引库必须已经存在：index.Open 会创建父目录、空库与 schema。校验/修复
	// 作业不应把“索引丢失”变成“新建空库并报告无问题”，否则后续备份会把空库
	// 当成新任务基线和旧版本失联。
	info, statErr := os.Stat(opts.IndexPath)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return Report{}, fmt.Errorf("%w: 索引库不存在: %s", ErrIndexUnavailable, opts.IndexPath)
		}
		return Report{}, fmt.Errorf("%w: 检查索引库失败: %v", ErrIndexUnavailable, statErr)
	}
	if info.IsDir() {
		return Report{}, fmt.Errorf("%w: 索引库路径是目录: %s", ErrIndexUnavailable, opts.IndexPath)
	}

	// 修复会写新的 dblock/dindex，临时目录可能因此被创建；无论成功、失败
	// 还是取消，结束时都尝试删除空的 tmp。仅校验模式必须保持只读：不删除
	// 目标目录中的任何内容。
	if mode == ModeRepair {
		defer volume.RemoveEmptyTempDir(task.TargetPath)
	}

	db, err := index.Open(opts.IndexPath)
	if err != nil {
		return Report{}, fmt.Errorf("%w: %v", ErrIndexUnavailable, err)
	}
	defer func() { _ = db.Close() }()

	report = Report{Mode: mode}
	r := &runner{
		ctx:             ctx,
		opts:            opts,
		task:            task,
		now:             now,
		db:              db,
		report:          &report,
		blocklistHashes: make(map[string]bool),
		volumeByID:      make(map[int64]index.RemoteVolume),
		sourceScanHook:  sourceScanHook,
	}
	// 无论成功、失败还是提前返回，都把截断计数与提示补进最终报告。
	defer func() {
		r.finalizeReport()
		report = *r.report
	}()
	if err := r.init(ctx); err != nil {
		return Report{}, err
	}
	// repair 作业且调用方声明复用时，先尝试应用上次 verify 落盘的计划；
	// 任何签名/TTL/磁盘一致性不满足都会回退到完整 inspect。
	planApplied := false
	if opts.ReuseVerifyPlan && !opts.VerifyOnly {
		planApplied = r.applyVerifyPlan(ctx)
	}
	if !planApplied {
		if err := r.inspect(ctx); err != nil {
			return *r.report, err
		}
	}
	if opts.PlanHook != nil {
		opts.PlanHook(planApplied)
	}
	if err := r.analyzeImpact(ctx); err != nil {
		return *r.report, err
	}
	if opts.VerifyOnly {
		// verify 结束时把块级明细落盘，供后续“校验后修复”复用。
		r.saveVerifyPlan(ctx)
	} else {
		if err := r.repairVolumeRecords(ctx); err != nil {
			return *r.report, err
		}
		if err := r.repairMetadata(ctx); err != nil {
			return *r.report, err
		}
		if err := r.repairFileLists(ctx); err != nil {
			return *r.report, err
		}
		if err := r.repairBlocks(ctx); err != nil {
			return *r.report, err
		}
		// 修复成功：清除计划，避免后续手动修复误用陈旧结果。
		if planApplied || r.verifyPlanSaved {
			r.clearVerifyPlan(ctx)
		}
	}
	r.reportUnrepairableManifests()
	// 报告里的卷数只统计真正校验过的卷；分母里预留的收尾名额不计入报告。
	r.report.VolumesChecked = r.volumesChecked
	// 收尾阶段完成：补上分母里预留的最后一个名额，进度条到 100%。
	r.volumesChecked = r.volumesTotal
	r.progress("完成", "")
	if opts.VerifyOnly {
		r.reportWarnings = append(r.reportWarnings, "仅校验模式：没有修改任何卷或索引库")
	}
	return *r.report, nil
}

type runner struct {
	ctx  context.Context
	opts Options
	task config.Task
	now  func() time.Time
	db   *index.DB

	report *Report

	volumeByID         map[int64]index.RemoteVolume
	blockVolumes       []*blockVolumeState
	indexVolumes       []*volumeState
	fileVolumes        []*volumeState
	fileSets           []index.FileSet
	blocklistHashes    map[string]bool
	blocksChecked      int
	blocksTotal        int
	volumesTotal       int
	volumesChecked     int
	reportWarnings     []string
	suppressedWarnings int
	suppressedErrors   int

	// quarantineDir 缓存本次运行创建的历史卷归档目录，惰性初始化。
	quarantineDir string

	// sourceScanHook 由本包测试注入，生产入口 Run 恒为 nil，不常驻包级状态。
	sourceScanHook func()

	// verifyPlanSaved/Used 记录块级修复计划的落盘与复用状态，用于控制
	// 清理时机（只在修复成功后删除计划）。
	verifyPlanSaved bool
	verifyPlanUsed  bool

	// warningSink 非 nil 时，warn 只把警告记录到该切片，不写入报告/日志。
	// 卷级并行校验时每个 worker 持有独立的 sink，主 goroutine 按任务顺序
	// 回放，保证警告文案与顺序和串行实现逐条一致。生产入口恒为 nil。
	warningSink *[]inspectWarning
}

// inspectWarning 是并行校验 worker 记录的一条待回放警告。
type inspectWarning struct {
	format string
	args   []any
}

// inspectClone 返回一个共享只读状态、但拥有独立警告收集的 runner 副本，
// 供卷级并行校验的 worker 使用。互斥写入的状态（报告、进度、切片）一律
// 不共享给 worker；worker 只产生 bv 与警告，由主 goroutine 统一汇总。
func (r *runner) inspectClone(sink *[]inspectWarning) *runner {
	return &runner{
		ctx:         r.ctx,
		opts:        r.opts,
		task:        r.task,
		now:         r.now,
		db:          r.db,
		report:      r.report,
		volumeByID:  r.volumeByID,
		warningSink: sink,
	}
}

type volumeState struct {
	vol     index.RemoteVolume
	path    string
	exists  bool
	actual  int64
	bad     bool
	problem string
}

type blockVolumeState struct {
	volumeState
	blocks []index.Block
	// goodKeys 只记录校验通过的块键，不保存块内容：坏卷可能有很多个，
	// 跨卷长期持有内容会随备份总量线性增长。修复时按卷重新读取所需块。
	goodKeys     map[blockKey]bool
	missing      []index.Block
	indexVolumes []index.RemoteVolume
	affected     map[string]bool
	versions     map[string]bool

	// manifestBad 表示 dblock 的 manifest 缺失或关键字段无效；这种损坏
	// 不能通过源目录补块修复，只能整卷重建或重新备份。
	manifestBad bool
	// manifestReported 避免同一卷在一次报告中重复列入 UnrepairableVolumes。
	manifestReported bool
	// oldRemoved 表示旧卷记录/文件已在本次运行中被新卷替换，manifest 问题
	// 随旧卷一起消失。
	oldRemoved bool
}

func (r *runner) init(ctx context.Context) error {
	cfg, err := r.db.GetConfigMap(ctx)
	if err != nil {
		return fmt.Errorf("读取索引库配置失败: %w", err)
	}
	if v := strings.TrimSpace(cfg["blocksize"]); v != "" {
		var n int64
		if _, scanErr := fmt.Sscanf(v, "%d", &n); scanErr == nil && n > 0 {
			r.task.Blocksize = n
		}
	}
	if err := r.loadBlocklistHashes(ctx); err != nil {
		return err
	}
	if err := r.loadFileSets(ctx); err != nil {
		return err
	}
	return nil
}

func (r *runner) loadFileSets(ctx context.Context) error {
	sets, err := r.db.ListFileSets(ctx)
	if err != nil {
		return fmt.Errorf("读取版本列表失败: %w", err)
	}
	r.fileSets = sets
	return nil
}

func (r *runner) loadBlocklistHashes(ctx context.Context) error {
	rows, err := r.db.ListAllBlockListHashes(ctx)
	if err != nil {
		return fmt.Errorf("读取 blocklist 哈希失败: %w", err)
	}
	for _, row := range rows {
		r.blocklistHashes[row.Hash] = true
	}
	return nil
}

func (r *runner) progress(phase, current string) {
	if r.opts.Progress == nil {
		return
	}
	bad := 0
	for _, bv := range r.blockVolumes {
		if bv.bad {
			bad++
		}
	}
	for _, iv := range r.indexVolumes {
		if iv.bad {
			bad++
		}
	}
	for _, fv := range r.fileVolumes {
		if fv.bad {
			bad++
		}
	}
	r.opts.Progress(Progress{
		Phase:           phase,
		VolumesTotal:    r.volumesTotal,
		VolumesChecked:  r.volumesChecked,
		BadVolumes:      bad,
		BlocksTotal:     r.blocksTotal,
		BlocksChecked:   r.blocksChecked,
		BlocksRecovered: r.report.RecoveredBlocks,
		CurrentVolume:   current,
	})
}

// warn 记录一条警告；超过报告上限后只累计计数，由 finalizeReport 输出
// 一条汇总提示。
//
// 完整原始警告（含绝对路径与英文 IO 错误）只写入 WARN 日志，供排障使用；
// 进入 Report.Warnings 的字符串先经 fsutil.WarningText 简化，IO 类警告被
// 改写为“跳过 <文件名>：<中文短因>”，业务类警告保持原文。这样 RepairDialog
// 读取报告时不会显示重复路径，前端显示层无需再解析英文原文。
func (r *runner) warn(format string, args ...any) {
	if r.warningSink != nil {
		*r.warningSink = append(*r.warningSink, inspectWarning{format: format, args: args})
		return
	}
	msg := fmt.Sprintf(format, args...)
	if r.opts.Log != nil {
		r.opts.Log.Warn("%s", msg)
	}
	if len(r.reportWarnings) >= maxReportItems {
		r.suppressedWarnings++
		return
	}
	r.reportWarnings = append(r.reportWarnings, fsutil.WarningText("", msg))
}

// addError 记录一条错误；超过报告上限后只累计计数。
func (r *runner) addError(format string, args ...any) {
	if len(r.report.Errors) >= maxReportItems {
		r.suppressedErrors++
		return
	}
	r.report.Errors = append(r.report.Errors, fmt.Sprintf(format, args...))
}

// finalizeReport 把累积的警告与截断计数并入报告；可重复调用（第二次为空操作）。
func (r *runner) finalizeReport() {
	if len(r.reportWarnings) > 0 {
		r.report.Warnings = append(r.report.Warnings, r.reportWarnings...)
		r.reportWarnings = nil
	}
	if r.suppressedWarnings > 0 {
		r.report.Warnings = append(r.report.Warnings,
			fmt.Sprintf("另有 %d 条警告未显示（仅保留前 %d 条，详见日志）",
				r.suppressedWarnings, maxReportItems))
		if r.opts.Log != nil {
			r.opts.Log.Warn("修复警告过多：%d 条未进入报告（仅保留前 %d 条）",
				r.suppressedWarnings, maxReportItems)
		}
		r.suppressedWarnings = 0
	}
	if r.suppressedErrors > 0 {
		r.report.Errors = append(r.report.Errors,
			fmt.Sprintf("另有 %d 条错误未显示（仅保留前 %d 条，详见日志）",
				r.suppressedErrors, maxReportItems))
		if r.opts.Log != nil {
			r.opts.Log.Error("修复错误过多：%d 条未进入报告（仅保留前 %d 条）",
				r.suppressedErrors, maxReportItems)
		}
		r.suppressedErrors = 0
	}
}

func (r *runner) addAffected(files map[string]bool, versions map[string]bool, refs []index.BlockFileRef) {
	for _, ref := range refs {
		if ref.Path != "" {
			files[ref.Path] = true
		}
		if ref.Timestamp != "" {
			versions[ref.Timestamp] = true
		}
	}
}

func (r *runner) finalizeAffected(files, versions map[string]bool) {
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	r.report.AffectedFilesCount = len(paths)
	if len(paths) > maxReportItems {
		paths = paths[:maxReportItems]
		r.report.AffectedFilesTruncated = true
	}
	r.report.AffectedFiles = append([]string(nil), paths...)

	times := make([]string, 0, len(versions))
	for ts := range versions {
		times = append(times, ts)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(times)))
	if len(times) > maxReportItems {
		times = times[:maxReportItems]
	}
	r.report.AffectedVersions = times
}

func volumePath(target, name string) (string, error) {
	if name == "" || filepath.Base(name) != name || !filepath.IsLocal(name) {
		return "", fmt.Errorf("卷名 %q 不是安全的文件名", name)
	}
	return volume.Path(target, name), nil
}
