// Package verifytest 是增量卷/索引一致性的只读参考实现，仅供测试使用。
//
// 生产校验走 internal/backup/incr/repair（mode=verify/repair）；本包不再被
// 非测试代码引用，保留它是为了在 rebuild/repair 测试中独立复核结果，避免
// 用被测实现验证自己。
//
// 校验范围按 docs/DEVELOPMENT.md 第 6、7.2、12 节：
//   - remotevolume 记录对应的 dblock/dindex/dlist 文件是否存在，大小与整体
//     SHA256 是否与索引库一致；
//   - dblock 的 manifest 与 zip 条目（条目名、内容哈希、大小）是否与 block 表
//     一致，dindex 的 vol/ 映射与 list/ 条目是否与 dblock/block 表一致；
//   - dlist 的 manifest、fileset 计数与 filelist 路径是否与索引库版本一致；
//   - 选中版本的 blockset/block/blocklist 引用是否完整、块大小是否合理；
//   - 孤儿块、temporary/missing 状态卷与目标目录中索引库未记录的卷文件。
//
// 本包只读：不修改索引库，不删除、不修复任何卷。可修复的问题写入 Report，
// 由调用方决定后续动作。IndexPath 与 IndexDir 二选一：IndexPath 非空时优先；
// 否则使用 IndexDir/{taskid}.db。
package verifytest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
)

// Options 是单次校验的参数。
//
// Task 至少需要 ID 与 TargetPath；IndexPath 与 IndexDir 至少提供一个。
type Options struct {
	Task      config.Task
	IndexPath string          // {data-dir}/index/{taskid}.db；非空时优先
	IndexDir  string          // 与 IndexPath 二选一
	Log       *logfile.Logger // 可为 nil
	VersionID int64           // 0 表示最新版本
}

// Report 是一次校验的结果。
//
// Errors 中的问题会导致该版本无法完整恢复或索引不可信；Warnings 是可疑但
// 不一定影响恢复的情况（孤儿块、状态异常、目标目录多余卷等）。
type Report struct {
	VolumesChecked int      // 已检查的引用卷数量（dlist/dblock/dindex 去重）
	BlocksChecked  int      // 已逐条验证内容哈希的 dblock 块数量（去重后的卷内块）
	FilesChecked   int      // 选中版本内处理的 filelookup 数量
	Warnings       []string // 警告
	Errors         []string // 错误
}

// verifier 保存一次校验的上下文与累计状态。
type verifier struct {
	ctx  context.Context
	opts Options
	db   *index.DB
	cfg  map[string]string

	target    string
	blocksize int64 // 0 表示索引库未提供有效块大小，跳过相关校验
	report    *Report

	volumes      []index.RemoteVolume
	volumeByID   map[int64]*index.RemoteVolume
	volumeByName map[string]*index.RemoteVolume

	actualVolume map[int64]verifyVolumeFile
	dindexCache  map[int64]*verifyDIndexResult
	manifest     verifyManifestState

	blockMap       map[string]index.Block
	blockMapLoaded bool

	// 以下缓存生命周期仅本次校验 run，只保存成功结果。校验目前单 goroutine
	// 执行；互斥锁保证将来并发调用时缓存本身仍然安全。
	cacheMu sync.Mutex

	// volumeBlocks 按卷 ID 缓存 ListBlocksByVolume 的结果：同一数据卷的块
	// 列表会被 checkDBlock 与每个关联 dindex 各查询一次。
	volumeBlocks map[int64][]index.Block

	// blockListHashes 是本次 run 中 checkBlockListContents 需要复核内容的
	// blocklist 块哈希集合；blockListCache 保存 checkDBlock 已读取并校验通过
	// 的块内容，避免内容复核阶段再次打开 zip。
	blockListHashes map[string]bool
	blockListCache  map[verifyBlockKey][]byte

	// 以下两个 hook 由本包测试通过 runWith 注入，生产入口 Run 恒为 nil，
	// 不常驻包级状态。
	// blockListContentHook 在取得 blocklist 块内容后调用，source 为 "cache"
	// （复用 checkDBlock 已读取的内容）或 "disk"（BlockReader 回退读取）。
	blockListContentHook func(source, hash string)
	// volumeBlocksQueryHook 在真正执行 ListBlocksByVolume 前调用，用于统计
	// 每个卷的块列表查询次数。
	volumeBlocksQueryHook func(volumeID int64)
}

// Run 校验一个增量任务的卷与索引库。
//
// 索引库或目标目录整体不可用时返回 error；单个卷/表项的问题写入 Report 并
// 继续检查。索引库没有任何版本时返回空 Report 和 nil。ctx 取消时返回包装
// 过的 context.Canceled。
func Run(ctx context.Context, opts Options) (Report, error) {
	return runWith(ctx, opts, nil, nil)
}

// runWith 是 Run 的实现，两个 hook 只由本包测试通过 runWith 注入，生产入口
// Run 传 nil。
func runWith(ctx context.Context, opts Options, blockListContentHook func(source, hash string), volumeBlocksQueryHook func(volumeID int64)) (Report, error) {
	var report Report
	if err := ctx.Err(); err != nil {
		return report, verifyCancelError(err)
	}

	indexPath, err := resolveIndexPath(opts)
	if err != nil {
		return report, err
	}
	info, err := os.Stat(indexPath)
	if err != nil {
		return report, fmt.Errorf("索引数据库 %s 不可用: %w", indexPath, err)
	}
	if info.IsDir() {
		return report, fmt.Errorf("索引数据库路径 %s 是目录", indexPath)
	}

	db, err := index.Open(indexPath)
	if err != nil {
		return report, fmt.Errorf("打开索引数据库 %s 失败: %w", indexPath, err)
	}
	defer func() { _ = db.Close() }()

	if err := ctx.Err(); err != nil {
		return report, verifyCancelError(err)
	}

	cfg, err := db.GetConfigMap(ctx)
	if err != nil {
		return report, err
	}

	var fileset *index.FileSet
	if opts.VersionID > 0 {
		fileset, err = db.GetFileSet(ctx, opts.VersionID)
		if errors.Is(err, index.ErrNotFound) {
			return report, fmt.Errorf("版本 %d 不存在", opts.VersionID)
		}
	} else {
		fileset, err = db.LatestFileSet(ctx)
		if errors.Is(err, index.ErrNotFound) {
			if opts.Log != nil {
				opts.Log.Info("任务 %s 没有可校验的版本", opts.Task.ID)
			}
			return report, nil
		}
	}
	if err != nil {
		return report, err
	}

	target := strings.TrimSpace(opts.Task.TargetPath)
	if target == "" {
		return report, errors.New("任务目标目录为空")
	}
	info, err = os.Stat(target)
	if err != nil {
		return report, fmt.Errorf("任务目标目录 %s 不可用: %w", target, err)
	}
	if !info.IsDir() {
		return report, fmt.Errorf("任务目标目录 %s 不是目录", target)
	}

	v := &verifier{
		ctx:          ctx,
		opts:         opts,
		db:           db,
		cfg:          cfg,
		target:       target,
		report:       &report,
		volumeByID:   make(map[int64]*index.RemoteVolume),
		volumeByName: make(map[string]*index.RemoteVolume),
		actualVolume: make(map[int64]verifyVolumeFile),
		dindexCache:  make(map[int64]*verifyDIndexResult),

		volumeBlocks:          make(map[int64][]index.Block),
		blockListHashes:       make(map[string]bool),
		blockListCache:        make(map[verifyBlockKey][]byte),
		blockListContentHook:  blockListContentHook,
		volumeBlocksQueryHook: volumeBlocksQueryHook,
	}
	v.checkConfig()

	lookups, err := db.ListFileLookupsByFileSet(ctx, fileset.ID)
	if err != nil {
		return report, err
	}
	report.FilesChecked = len(lookups)

	if err := v.loadVolumes(); err != nil {
		return report, err
	}
	v.warnVolumeStates()

	refs := &verifyVersionRefs{
		volumeIDs:      make(map[int64]bool),
		blockVolumeIDs: make(map[int64]bool),
	}
	refs.addVolume(fileset.VolumeID)

	infos, err := v.checkFileLookups(lookups, refs)
	if err != nil {
		return report, err
	}
	// checkDBlock 稍后读取全部块内容；先登记 blocklist 块，读到这些块时
	// 顺带缓存内容，checkBlockListContents 无需二次读 zip。
	v.collectBlockListHashes(infos)

	indexesByBlock, err := v.loadIndexLinks()
	if err != nil {
		return report, err
	}
	for blockVolumeID := range refs.blockVolumeIDs {
		refs.addVolume(blockVolumeID)
		if vol := v.volumeByID[blockVolumeID]; vol == nil || vol.Type != "blocks" {
			continue
		}
		for i := range indexesByBlock[blockVolumeID] {
			refs.addVolume(indexesByBlock[blockVolumeID][i].ID)
		}
	}

	if err := v.checkReferencedVolumeFiles(refs); err != nil {
		return report, err
	}
	if err := v.checkDList(fileset, lookups); err != nil {
		return report, err
	}

	for _, blockVolumeID := range refs.sortedBlockVolumeIDs() {
		vol := v.volumeByID[blockVolumeID]
		if vol == nil || vol.Type != "blocks" {
			continue
		}
		if err := v.checkDBlock(vol); err != nil {
			return report, err
		}
		for i := range indexesByBlock[blockVolumeID] {
			if err := v.checkDIndex(indexesByBlock[blockVolumeID][i], vol); err != nil {
				return report, err
			}
		}
		// 该卷的块列表不会再被查询，及时释放以限制峰值内存。
		v.forgetVolumeBlocks(blockVolumeID)
	}

	if err := v.checkBlockListContents(infos); err != nil {
		return report, err
	}
	if err := v.checkOrphanBlocks(); err != nil {
		return report, err
	}
	if err := v.checkDiskExtras(); err != nil {
		return report, err
	}

	v.logSummary(fileset)
	return report, nil
}

// resolveIndexPath 实现 IndexPath/IndexDir 的取舍：IndexPath 优先。
func resolveIndexPath(opts Options) (string, error) {
	if path := strings.TrimSpace(opts.IndexPath); path != "" {
		return path, nil
	}

	dir := strings.TrimSpace(opts.IndexDir)
	if dir == "" {
		return "", errors.New("未指定索引库路径：IndexPath 与 IndexDir 均为空")
	}
	taskID := strings.TrimSpace(opts.Task.ID)
	if taskID == "" {
		return "", errors.New("未指定索引库路径：IndexPath 为空且 Task.ID 为空")
	}
	if taskID != filepath.Base(taskID) || strings.ContainsAny(taskID, `/\`) ||
		taskID == "." || taskID == ".." {
		return "", fmt.Errorf("任务 ID %q 不能用作索引库文件名", taskID)
	}
	return filepath.Join(dir, taskID+".db"), nil
}

// checkConfig 校验索引库 config 表的关键配置，并提取块大小。
func (v *verifier) checkConfig() {
	if format, ok := v.cfg["format_version"]; !ok {
		v.warnf("索引库缺少配置项 format_version")
	} else if format != "1" {
		v.warnf("索引库 format_version 为 %q，期望 1", format)
	}

	if v.opts.Task.ID != "" {
		if taskID, ok := v.cfg["task_id"]; !ok {
			v.warnf("索引库缺少配置项 task_id")
		} else if taskID != v.opts.Task.ID {
			v.warnf("索引库 task_id 为 %q，与任务 %q 不一致", taskID, v.opts.Task.ID)
		}
	}

	if raw, ok := v.cfg["blocksize"]; !ok {
		v.warnf("索引库缺少配置项 blocksize，将跳过块大小相关校验")
	} else {
		size, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || size <= 0 {
			v.warnf("索引库 blocksize %q 无效，将跳过块大小相关校验", raw)
		} else {
			v.blocksize = size
		}
	}

	if hash, ok := v.cfg["hash_algorithm"]; !ok {
		v.warnf("索引库缺少配置项 hash_algorithm")
	} else if hash != core.HashAlgorithm {
		v.errorf("索引库 hash_algorithm 为 %q，期望 %s", hash, core.HashAlgorithm)
	}

	if compression, ok := v.cfg["compression"]; !ok {
		v.warnf("索引库缺少配置项 compression")
	} else if compression != core.Compression {
		v.warnf("索引库 compression 为 %q，期望 %s", compression, core.Compression)
	}
}

// loadVolumes 一次性载入 remotevolume，后续按 ID/name 查找。
func (v *verifier) loadVolumes() error {
	volumes, err := v.db.ListVolumes(v.ctx, "")
	if err != nil {
		return err
	}
	v.volumes = volumes
	for i := range v.volumes {
		vol := &v.volumes[i]
		v.volumeByID[vol.ID] = vol
		v.volumeByName[vol.Name] = vol
	}
	return nil
}

// warnVolumeStates 对全部卷记录报告异常状态；对应文件的问题在引用卷检查中处理。
func (v *verifier) warnVolumeStates() {
	for i := range v.volumes {
		vol := &v.volumes[i]
		switch vol.State {
		case "temporary":
			v.warnf("卷 %s（类型 %s）状态为 temporary，可能是中断运行的残留", vol.Name, vol.Type)
		case "missing":
			v.warnf("卷 %s（类型 %s）状态为 missing，索引库记录与磁盘不一致", vol.Name, vol.Type)
		}
	}
}

// errorf 记录一个错误。
func (v *verifier) errorf(format string, args ...any) {
	v.report.Errors = append(v.report.Errors, fmt.Sprintf(format, args...))
}

// warnf 记录一个警告。
func (v *verifier) warnf(format string, args ...any) {
	v.report.Warnings = append(v.report.Warnings, fmt.Sprintf(format, args...))
}

// checkCtx 在长循环中响应取消。
func (v *verifier) checkCtx() error {
	if err := v.ctx.Err(); err != nil {
		return verifyCancelError(err)
	}
	return nil
}

// verifyCancelError 保留 errors.Is(err, context.Canceled) 语义。
func verifyCancelError(err error) error {
	return fmt.Errorf("校验已取消: %w", err)
}

// logSummary 输出中文摘要；不逐条打印 Errors/Warnings，避免日志膨胀。
func (v *verifier) logSummary(fileset *index.FileSet) {
	if v.opts.Log == nil {
		return
	}
	v.opts.Log.Info("增量校验完成：任务 %s 版本 %d，检查卷 %d、块 %d、文件 %d，错误 %d，警告 %d",
		v.opts.Task.ID, fileset.ID, v.report.VolumesChecked, v.report.BlocksChecked,
		v.report.FilesChecked, len(v.report.Errors), len(v.report.Warnings))
	if len(v.report.Errors) > 0 {
		v.opts.Log.Warn("增量校验发现错误，首个：%s", v.report.Errors[0])
	}
}

// sortedVolumeIDs 返回排序后的卷 ID，保证报告顺序稳定。
func sortedVolumeIDs(ids map[int64]bool) []int64 {
	out := make([]int64, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
