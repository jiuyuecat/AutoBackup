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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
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
	// ModeVerify 只校验并生成影响报告，不修改任何文件。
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
	RecoveredBlocks        int         `json:"recovered_blocks"`
	UnrecoveredBlocks      int         `json:"unrecovered_blocks"`
	UnrecoverableFiles     []string    `json:"unrecoverable_files"`
	Warnings               []string    `json:"warnings"`
	Errors                 []string    `json:"errors"`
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
func Run(ctx context.Context, opts Options) (Report, error) {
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

	db, err := index.Open(opts.IndexPath)
	if err != nil {
		return Report{}, fmt.Errorf("%w: %v", ErrIndexUnavailable, err)
	}
	defer func() { _ = db.Close() }()

	r := &runner{
		ctx:             ctx,
		opts:            opts,
		task:            task,
		now:             now,
		db:              db,
		report:          &Report{Mode: mode},
		blocklistHashes: make(map[string]bool),
		volumeByID:      make(map[int64]index.RemoteVolume),
	}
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
	r.progress("完成", "")
	r.report.VolumesChecked = r.volumesChecked
	if opts.VerifyOnly {
		r.reportWarnings = append(r.reportWarnings, "仅校验模式：没有修改任何卷或索引库")
	}
	r.flushWarnings()
	return *r.report, nil
}

type runner struct {
	ctx  context.Context
	opts Options
	task config.Task
	now  func() time.Time
	db   *index.DB

	report *Report

	volumeByID      map[int64]index.RemoteVolume
	blockVolumes    []*blockVolumeState
	indexVolumes    []*volumeState
	fileVolumes     []*volumeState
	fileSets        []index.FileSet
	blocklistHashes map[string]bool
	blocksChecked   int
	blocksTotal     int
	volumesTotal    int
	volumesChecked  int
	reportWarnings  []string
}

type volumeState struct {
	vol        index.RemoteVolume
	path       string
	exists     bool
	actual     int64
	hash       string
	bad        bool
	problem    string
	referenced bool
}

type blockVolumeState struct {
	volumeState
	blocks       []index.Block
	good         map[blockKey][]byte
	missing      []index.Block
	indexVolumes []index.RemoteVolume
	affected     map[string]bool
	versions     map[string]bool
	repaired     bool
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

func (r *runner) warn(format string, args ...any) {
	r.reportWarnings = append(r.reportWarnings, fmt.Sprintf(format, args...))
}

func (r *runner) flushWarnings() {
	if len(r.reportWarnings) == 0 {
		return
	}
	r.report.Warnings = append(r.report.Warnings, r.reportWarnings...)
	r.reportWarnings = nil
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

func fileExists(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return info, nil
}
