// Package rebuild 从增量备份目标目录中的 dlist/dindex/dblock 卷重建
// 每个任务的索引数据库。
//
// 规格见 docs/DEVELOPMENT.md 第 6、7.2、9 节。重建只读取卷文件，不修改
// 任何已有的卷或旧索引库；成功后写到一个调用方指定的新索引库路径。
//
// dlist 只记录单块文件的 blockhash 与多块文件的 blocklist 块哈希，不记录
// 文件完整 SHA256。因此重建 blockset 时：
//   - 单块文件的 full_hash 等于它的块哈希（该块就是完整文件内容）；
//   - 多块文件必须按 blocklist 解析出数据块顺序，读取 dblock 中的块内容，
//     按顺序重新计算 SHA256。这是重建中最慢的部分，但能保证 full_hash 与
//     原始索引一致，从而让 blockset 去重继续生效。
package rebuild

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/logfile"
)

// taskIDPattern 与 config.ValidateTask、增量 pipeline 的规则一致。
var taskIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// Options 是单次索引重建的参数。
//
// IndexPath 必须是不存在的路径；重建不会覆盖现有索引库。TargetDir 是任务
// 的备份目标目录（卷所在目录）。Log 可为 nil；Now 可注入时钟，nil 表示
// time.Now。
type Options struct {
	TaskID    string
	TargetDir string // 备份目标（卷所在目录）
	IndexPath string // 重建到的新索引库路径（不能是现有库；若存在返回错误）
	Log       *logfile.Logger
	Now       func() time.Time
}

// Report 是一次重建的结果。
//
// Versions 是重建的版本数；Files 是所有版本中普通文件条目数；Blocks 与
// BlockSets 是新索引库中写入的块 / 块序列行数。Warnings 记录可继续重建但
// 可能导致旧版本不完整的问题（重复块、缺少 dindex、卷哈希不一致等）。
type Report struct {
	Versions  int
	Files     int64
	Blocks    int64
	BlockSets int64
	Warnings  []string
}

// settings 是校验并清理后的参数。
type settings struct {
	taskID    string
	targetDir string
	indexPath string
	log       *logfile.Logger
	now       func() time.Time
}

// runner 保存一次重建的上下文与累计状态；单 goroutine 使用。
type runner struct {
	ctx context.Context
	opt settings

	scan *scanResult
	db   *index.DB

	blockIDs       map[blockKey]int64
	blockSets      map[blockSetKey]int64
	blockVolumeIDs map[string]int64
	// fullHashes 缓存多块文件的 full_hash：同一 blocklist 哈希序列与文件大小
	// 在多个版本中重复出现时复用，避免重复读取全部数据块。
	fullHashes map[fullHashKey]string

	// knownBlockSizes 用于在块大小与清单不一致时给出可诊断的错误。
	knownBlockSizes map[string][]int64

	reader *blockReader

	report Report

	lastFilesetEntries int64

	// fullHashHook 由本包测试注入，生产入口 Run 恒为 nil，不常驻包级状态。
	fullHashHook func()
}

// Run 从卷文件重建索引库。
//
// 预检失败、没有任何 dlist、卷损坏导致某个版本无法重建、ctx 取消时返回
// error；失败时删除未完成的新索引库，旧索引库与卷文件保持不变。
func Run(ctx context.Context, opts Options) (Report, error) {
	return runWith(ctx, opts, nil)
}

// runWith 是 Run 的实现，fullHashHook 只由本包测试通过 runWith 注入，
// 生产入口 Run 传 nil。
func runWith(ctx context.Context, opts Options, fullHashHook func()) (Report, error) {
	var report Report
	if ctx == nil {
		return report, errors.New("context 不能为空")
	}
	if err := ctx.Err(); err != nil {
		return report, cancelError(err)
	}

	opt, err := validateOptions(opts)
	if err != nil {
		return report, err
	}

	scan, err := scanVolumes(ctx, opt)
	if err != nil {
		return report, err
	}
	if len(scan.dlists) == 0 {
		return report, fmt.Errorf("目标目录 %s 中没有任务 %s 的清单卷（dlist），无法重建索引",
			opt.targetDir, opt.taskID)
	}
	if err := ctx.Err(); err != nil {
		return report, cancelError(err)
	}

	r := &runner{
		ctx:             ctx,
		opt:             opt,
		scan:            scan,
		blockIDs:        make(map[blockKey]int64),
		blockSets:       make(map[blockSetKey]int64),
		blockVolumeIDs:  make(map[string]int64),
		fullHashes:      make(map[fullHashKey]string),
		knownBlockSizes: knownBlockSizes(scan.candidates),
		reader:          newBlockReader(ctx, opt.targetDir),
		fullHashHook:    fullHashHook,
	}
	r.report.Warnings = append(r.report.Warnings, scan.warnings...)
	for _, warning := range scan.warnings {
		if opt.log != nil {
			opt.log.Warn("%s", warning)
		}
	}
	defer r.reader.close()

	if opt.log != nil {
		opt.log.Info("开始从卷重建索引：任务 %s，目标目录 %s，共 %d 个版本",
			opt.taskID, opt.targetDir, len(scan.dlists))
	}

	if err := r.open(); err != nil {
		return r.report, err
	}
	if err := r.writeConfig(); err != nil {
		return r.fail(err)
	}
	if err := r.writeVolumeRows(); err != nil {
		return r.fail(err)
	}
	for _, dl := range scan.dlists {
		if err := ctx.Err(); err != nil {
			return r.fail(cancelError(err))
		}
		if err := r.rebuildVersion(dl); err != nil {
			return r.fail(err)
		}
	}
	if err := r.readback(); err != nil {
		return r.fail(err)
	}

	r.report.Blocks = int64(len(r.blockIDs))
	r.report.BlockSets = int64(len(r.blockSets))

	if err := r.closeDB(); err != nil {
		_ = removeIndexFiles(opt.indexPath)
		return r.report, err
	}

	if opt.log != nil {
		opt.log.Info("索引重建完成：任务 %s，版本 %d，文件 %d，块 %d，块序列 %d，警告 %d",
			opt.taskID, r.report.Versions, r.report.Files, r.report.Blocks,
			r.report.BlockSets, len(r.report.Warnings))
	}
	return r.report, nil
}

// validateOptions 校验参数、创建索引库父目录，并拒绝覆盖现有索引库。
func validateOptions(opts Options) (settings, error) {
	var s settings

	if !taskIDPattern.MatchString(opts.TaskID) {
		return s, fmt.Errorf("任务 ID %q 无效：只能包含字母、数字、下划线、点和短横线，长度 1-64", opts.TaskID)
	}
	if strings.TrimSpace(opts.TargetDir) == "" {
		return s, errors.New("备份目标目录不能为空")
	}
	target := filepath.Clean(opts.TargetDir)
	info, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return s, fmt.Errorf("备份目标目录不存在: %s", target)
		}
		return s, fmt.Errorf("检查备份目标目录失败 %s: %w", target, err)
	}
	if !info.IsDir() {
		return s, fmt.Errorf("备份目标路径不是目录: %s", target)
	}

	if strings.TrimSpace(opts.IndexPath) == "" {
		return s, errors.New("重建索引库路径不能为空")
	}
	indexPath := filepath.Clean(opts.IndexPath)
	if _, err := os.Lstat(indexPath); err == nil {
		return s, fmt.Errorf("索引库路径已存在，拒绝覆盖: %s", indexPath)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return s, fmt.Errorf("检查索引库路径失败 %s: %w", indexPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
		return s, fmt.Errorf("创建索引库目录 %q 失败: %w", filepath.Dir(indexPath), err)
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return settings{
		taskID:    opts.TaskID,
		targetDir: target,
		indexPath: indexPath,
		log:       opts.Log,
		now:       now,
	}, nil
}

// open 以 O_EXCL 预留索引库文件并打开 SQLite。
//
// 预检与真正创建之间仍可能被其他进程抢先创建，O_EXCL 保证最终不会覆盖。
func (r *runner) open() error {
	file, err := os.OpenFile(r.opt.indexPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("索引库路径已存在，拒绝覆盖: %s", r.opt.indexPath)
		}
		return fmt.Errorf("创建索引库文件失败 %s: %w", r.opt.indexPath, err)
	}
	if err := file.Close(); err != nil {
		_ = removeIndexFiles(r.opt.indexPath)
		return fmt.Errorf("创建索引库文件失败 %s: %w", r.opt.indexPath, err)
	}

	if err := r.ctx.Err(); err != nil {
		_ = removeIndexFiles(r.opt.indexPath)
		return cancelError(err)
	}
	db, err := index.Open(r.opt.indexPath)
	if err != nil {
		_ = removeIndexFiles(r.opt.indexPath)
		return fmt.Errorf("打开重建索引库失败: %w", err)
	}
	r.db = db
	return nil
}

// writeConfig 写入第 6 节规定的固定配置键。
func (r *runner) writeConfig() error {
	values := []struct {
		key   string
		value string
	}{
		{"format_version", "1"},
		{"task_id", r.opt.taskID},
		{"blocksize", strconv.FormatInt(r.scan.blocksize, 10)},
		{"hash_algorithm", r.scan.hashAlgorithm},
		{"compression", r.scan.compression},
		{"created_at", r.opt.now().UTC().Format(time.RFC3339)},
	}
	for _, item := range values {
		if err := r.ctx.Err(); err != nil {
			return cancelError(err)
		}
		if err := r.db.SetConfig(r.ctx, item.key, item.value); err != nil {
			return err
		}
	}
	return nil
}

// readback 读回新索引库的关键计数，确认提交结果与内存统计一致。
func (r *runner) readback() error {
	filesets, err := r.db.ListFileSets(r.ctx)
	if err != nil {
		return err
	}
	if int64(len(filesets)) != int64(r.report.Versions) {
		return fmt.Errorf("重建校验失败：索引库中有 %d 个版本，预期 %d 个",
			len(filesets), r.report.Versions)
	}
	if len(filesets) == 0 {
		return nil
	}

	latest := filesets[0] // ListFileSets 按 timestamp DESC, id DESC
	lookups, err := r.db.ListFileLookupsByFileSet(r.ctx, latest.ID)
	if err != nil {
		return err
	}
	if int64(len(lookups)) != r.lastFilesetEntries {
		return fmt.Errorf("重建校验失败：最新版本 %d 有 %d 个文件条目，写入时记录 %d 个",
			latest.ID, len(lookups), r.lastFilesetEntries)
	}
	return nil
}

// closeDB 关闭索引库；可重复调用。
func (r *runner) closeDB() error {
	if r.db == nil {
		return nil
	}
	db := r.db
	r.db = nil
	if err := db.Close(); err != nil {
		return fmt.Errorf("关闭重建索引库失败: %w", err)
	}
	return nil
}

// fail 统一处理重建失败：关闭并删除未完成的索引库，保留旧索引库与卷。
func (r *runner) fail(err error) (Report, error) {
	if ctxErr := r.ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		err = cancelError(ctxErr)
	}
	_ = r.closeDB()
	if rmErr := removeIndexFiles(r.opt.indexPath); rmErr != nil {
		return r.report, fmt.Errorf("%w；清理未完成索引库失败: %v", err, rmErr)
	}
	return r.report, err
}

// warn 记录一条警告并写 WARN 日志。
func (r *runner) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.report.Warnings = append(r.report.Warnings, msg)
	if r.opt.log != nil {
		r.opt.log.Warn("%s", msg)
	}
}

// cancelError 保留 errors.Is(err, context.Canceled) 语义。
func cancelError(err error) error {
	return fmt.Errorf("重建已取消: %w", err)
}

// removeIndexFiles 删除未完成的新索引库及 SQLite 可能产生的边文件。
func removeIndexFiles(path string) error {
	var failures []string
	for _, item := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err := os.Remove(item); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, err.Error())
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "；"))
	}
	return nil
}
