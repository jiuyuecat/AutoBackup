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
	// Progress 由作业管理器设置；回调可能被高频调用，实现方应快速返回。
	Progress func(Progress)
}

// ErrIndexUnavailable 表示索引库不可用，无法进行影响分析或修复。
var ErrIndexUnavailable = errors.New("增量索引库不可用")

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
	if err := r.inspect(ctx); err != nil {
		return *r.report, err
	}
	if err := r.analyzeImpact(ctx); err != nil {
		return *r.report, err
	}
	if !opts.VerifyOnly {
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
	}
	r.reportUnrepairableManifests()
	r.progress("完成", "")
	r.report.VolumesChecked = r.volumesChecked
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
