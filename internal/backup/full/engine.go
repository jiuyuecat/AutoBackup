// Package full 实现全量备份引擎：两遍扫描（统计 + 压缩）、流式 zip 写入、
// fsync 后原子改名、进度上报、保留清理与启动清理。
//
// 行为与 reference/autobackup/core/engine.py 对齐；规格见
// docs/DEVELOPMENT.md 第 7.1、8 节。运行历史、任务状态与锁由 app 层负责，
// 本包只处理单个任务的一次执行与目标目录清理。
package full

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

	"autobackup/internal/config"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
)

// maxOutputNameAttempts 限制同一秒内文件名冲突的回退次数，避免异常目录下死循环。
const maxOutputNameAttempts = 10000

// Options 是 Engine 的配置。Log、Bus 可为 nil（测试或无人值守场景）；
// Now 可注入时钟，nil 表示 time.Now。
type Options struct {
	Log *logfile.Logger
	Bus *state.Bus
	Now func() time.Time
}

// Engine 是全量备份引擎。不持有单次运行的业务状态，可被多个任务复用。
type Engine struct {
	log *logfile.Logger
	bus *state.Bus
	now func() time.Time
}

// New 创建全量备份引擎。
func New(opts Options) *Engine {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Engine{log: opts.Log, bus: opts.Bus, now: now}
}

// Result 是一次全量备份的结果。
//
// OutputPath 是正式 zip 的绝对路径；Files/Bytes 只统计成功写入的文件。
// Warnings 记录被跳过/清理失败的文件与目录，已按出现顺序去重。
type Result struct {
	OutputPath string
	Files      int64
	Bytes      int64
	Warnings   []string
}

// Run 执行一次全量备份。
//
// 预检失败、过滤正则无效、zip 写入失败返回 error；单个文件打不开时跳过并
// 记入 Warnings，不中断任务。ctx 取消时删除 .tmp 并返回 ctx.Err()，
// 已有备份文件不受影响。
func (e *Engine) Run(ctx context.Context, task config.Task) (Result, error) {
	var result Result
	if err := ctx.Err(); err != nil {
		return result, err
	}

	source, target, err := e.precheck(task)
	if err != nil {
		return result, err
	}

	filters, err := compileFilters(task.Filters)
	if err != nil {
		return result, err
	}

	level, err := compressionLevel(task)
	if err != nil {
		return result, err
	}

	started := e.now()
	outputPath, tmpPath, err := allocateOutputName(target, task.ID, started)
	if err != nil {
		return result, err
	}
	result.OutputPath = outputPath

	rs := &runState{
		engine:     e,
		taskID:     task.ID,
		outputPath: outputPath,
		warned:     make(map[string]struct{}),
	}
	defer e.clearActive(task.ID)

	e.info("[扫描] 正在统计文件: %s", task.SourcePath)
	rs.update("scanning", 0, 0, "[扫描] 正在统计文件...")

	stats, err := e.scan(ctx, source, task.Depth, filters, rs)
	if err != nil {
		result.Warnings = rs.warnings
		return result, err
	}
	e.info("[扫描] 完成，共 %d 个文件，总大小 %.1fMB", stats.files, float64(stats.bytes)/(1024*1024))

	rs.filesTotal = stats.files
	rs.bytesTotal = stats.bytes
	rs.update("scanning", 0, 0, fmt.Sprintf("[扫描] 完成，共 %d 个文件", stats.files))

	e.info("[压缩] 准备中...")
	rs.update("compressing", 0, 0, "[压缩] 准备中...")

	files, bytes, err := e.writeZip(ctx, task, filters, level, source, outputPath, tmpPath, rs)
	result.Files = files
	result.Bytes = bytes
	if err != nil {
		result.Warnings = rs.warnings
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
		return result, err
	}
	e.info("[压缩] 完成，文件数: %d", files)

	// 与参考实现一致：先按 keep_count 清理旧备份，再记录完成日志。
	if task.AutoDelete && task.KeepCount > 0 {
		for _, msg := range e.removeOldBackups(ctx, task) {
			rs.recordWarning(msg)
		}
	}

	rs.update("finalizing", files, bytes, "")
	elapsed := e.now().Sub(started)
	if elapsed < 0 {
		elapsed = 0
	}
	e.info("[%s] 完成 — %d files, 用时 %s, %s", task.ID, files, formatElapsed(elapsed), outputPath)

	result.Warnings = rs.warnings
	return result, nil
}

// runState 汇总一次运行的进度与警告，避免在 walk 回调中反复传参。
type runState struct {
	engine     *Engine
	taskID     string
	outputPath string

	filesTotal int64
	bytesTotal int64

	warnings []string
	warned   map[string]struct{}
}

// update 更新阶段与进度并推送到 state.Bus（Bus 为 nil 时只更新本地字段）。
func (rs *runState) update(phase string, filesDone, bytesDone int64, current string) {
	if rs.engine.bus == nil {
		return
	}
	rs.engine.setActive(state.Active{
		TaskID:      rs.taskID,
		Phase:       phase,
		FilesTotal:  rs.filesTotal,
		FilesDone:   filesDone,
		BytesTotal:  rs.bytesTotal,
		BytesDone:   bytesDone,
		CurrentFile: current,
		OutputPath:  rs.outputPath,
	})
}

// addWarning 记录并输出一条警告（自动去重，扫描/压缩两遍遍历不会重复刷屏）。
func (rs *runState) addWarning(msg string) {
	if rs.recordWarning(msg) {
		rs.engine.warn("%s", msg)
	}
}

// recordWarning 只记录警告，不写日志；返回是否为首次出现。
func (rs *runState) recordWarning(msg string) bool {
	if _, ok := rs.warned[msg]; ok {
		return false
	}
	rs.warned[msg] = struct{}{}
	rs.warnings = append(rs.warnings, msg)
	return true
}

// precheck 校验任务类型、源/目标目录与过滤正则的前置条件，返回清理后的路径。
func (e *Engine) precheck(task config.Task) (source, target string, err error) {
	if task.Type != config.TaskTypeFull {
		return "", "", fmt.Errorf("任务 %s 的类型为 %q，全量引擎只支持 full", task.ID, task.Type)
	}
	if !filepath.IsAbs(task.SourcePath) {
		return "", "", fmt.Errorf("源路径必须是绝对路径: %s", task.SourcePath)
	}
	if !filepath.IsAbs(task.TargetPath) {
		return "", "", fmt.Errorf("目标路径必须是绝对路径: %s", task.TargetPath)
	}

	source = filepath.Clean(task.SourcePath)
	target = filepath.Clean(task.TargetPath)

	info, err := os.Stat(source)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "", fmt.Errorf("源目录不存在: %s", task.SourcePath)
		}
		return "", "", fmt.Errorf("读取源目录失败 %s: %w", task.SourcePath, err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("源路径不是目录: %s", task.SourcePath)
	}

	// 先做文本路径重叠检查，避免在源目录内部创建目标目录后才报错。
	if err := checkPathRelation(source, target); err != nil {
		return "", "", err
	}

	info, err = os.Stat(target)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return "", "", fmt.Errorf("读取目标目录失败 %s: %w", task.TargetPath, err)
		}
		// 与参考实现一致：目标目录不存在时自动创建，供首次运行使用。
		if err := os.MkdirAll(target, 0o755); err != nil {
			return "", "", fmt.Errorf("创建目标目录失败 %s: %w", task.TargetPath, err)
		}
		if info, err = os.Stat(target); err != nil {
			return "", "", fmt.Errorf("读取目标目录失败 %s: %w", task.TargetPath, err)
		}
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("目标路径不是目录: %s", task.TargetPath)
	}

	if err := checkOverlap(source, target); err != nil {
		return "", "", err
	}
	if err := checkWritable(target); err != nil {
		return "", "", err
	}
	return source, target, nil
}

// checkOverlap 拒绝源与目标相同或互相包含。先比文本路径，再比 EvalSymlinks
// 之后的真实路径，避免符号链接绕过检查导致备份写入自身。
func checkOverlap(source, target string) error {
	if err := checkPathRelation(source, target); err != nil {
		return err
	}
	sourceReal, err := filepath.EvalSymlinks(source)
	if err != nil {
		return nil
	}
	targetReal, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil
	}
	if sourceReal == source && targetReal == target {
		return nil
	}
	return checkPathRelation(sourceReal, targetReal)
}

func checkPathRelation(source, target string) error {
	rel, err := filepath.Rel(source, target)
	if err != nil {
		// 不同卷（Windows 盘符）必然不重叠。
		return nil
	}
	switch {
	case rel == ".":
		return fmt.Errorf("源目录与目标目录不能相同: %s", source)
	case isWithinRel(rel):
		return fmt.Errorf("目标目录不能位于源目录内部: 源 %s，目标 %s", source, target)
	}

	rel, err = filepath.Rel(target, source)
	if err != nil {
		return nil
	}
	switch {
	case rel == ".":
		return fmt.Errorf("源目录与目标目录不能相同: %s", source)
	case isWithinRel(rel):
		return fmt.Errorf("源目录不能位于目标目录内部: 源 %s，目标 %s", source, target)
	}
	return nil
}

// isWithinRel 判断 filepath.Rel 的结果是否表示子路径（而非 .. 或跨卷）。
func isWithinRel(rel string) bool {
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// checkWritable 通过实际创建并删除探测文件验证目标目录可写。
func checkWritable(dir string) error {
	probe, err := os.CreateTemp(dir, ".autobackup-probe-*")
	if err != nil {
		return fmt.Errorf("目标目录不可写 %s: %w", dir, err)
	}
	name := probe.Name()

	if _, err := probe.Write([]byte("probe")); err != nil {
		_ = probe.Close()
		_ = os.Remove(name)
		return fmt.Errorf("目标目录不可写 %s: %w", dir, err)
	}
	if err := probe.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("目标目录不可写 %s: %w", dir, err)
	}
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("清理目标目录探测文件失败 %s: %w", name, err)
	}
	return nil
}

// allocateOutputName 生成 {taskid}_{YYYYMMDD_HHMMSS}.zip；同一秒已存在时依次
// 追加 _2、_3。返回正式路径与对应的 .tmp 路径。
func allocateOutputName(target, taskID string, now time.Time) (outputPath, tmpPath string, err error) {
	base := taskID + "_" + now.Format("20060102_150405")
	for i := 1; i <= maxOutputNameAttempts; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s_%d", base, i)
		}
		output := filepath.Join(target, name+".zip")
		tmp := output + ".tmp"

		exists, err := pathExists(output)
		if err != nil {
			return "", "", err
		}
		if exists {
			continue
		}
		exists, err = pathExists(tmp)
		if err != nil {
			return "", "", err
		}
		if !exists {
			return output, tmp, nil
		}
	}
	return "", "", fmt.Errorf("同一秒内的备份文件名冲突过多: %s", base)
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("检查备份文件是否存在失败 %s: %w", path, err)
}

// compressionLevel 返回 flate 压缩级别；0 按默认 6 处理，其余越界值报错。
func compressionLevel(task config.Task) (int, error) {
	level := task.CompressionLevel
	if level == 0 {
		return 6, nil
	}
	if level < 1 || level > 9 {
		return 0, fmt.Errorf("压缩级别 %d 无效：必须在 1-9 之间", level)
	}
	return level, nil
}

// formatElapsed 与参考实现 scheduler._fmt_elapsed 一致：
// >=1h 用 h、>=1m 用 m、否则用 s，均保留两位小数。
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

func (e *Engine) info(format string, args ...any) {
	if e.log != nil {
		e.log.Info(format, args...)
	}
}

func (e *Engine) warn(format string, args ...any) {
	if e.log != nil {
		e.log.Warn(format, args...)
	}
}

// activeMu 串行化“读快照 → 合并本任务 → 写回”的进度更新。
// state.Bus 只提供整体替换的 SetActive，没有按任务更新的接口；全量引擎共用
// 一把包级锁，避免并行任务的进度互相覆盖。
var activeMu sync.Mutex

func (e *Engine) setActive(active state.Active) {
	if e.bus == nil {
		return
	}
	activeMu.Lock()
	defer activeMu.Unlock()

	current := e.bus.Snapshot().Active
	next := make([]state.Active, 0, len(current)+1)
	replaced := false
	for _, item := range current {
		if item.TaskID != active.TaskID {
			next = append(next, item)
			continue
		}
		if !replaced {
			next = append(next, active)
			replaced = true
		}
	}
	if !replaced {
		next = append(next, active)
	}
	e.bus.SetActive(next)
}

func (e *Engine) clearActive(taskID string) {
	if e.bus == nil {
		return
	}
	activeMu.Lock()
	defer activeMu.Unlock()

	current := e.bus.Snapshot().Active
	next := make([]state.Active, 0, len(current))
	for _, item := range current {
		if item.TaskID != taskID {
			next = append(next, item)
		}
	}
	e.bus.SetActive(next)
}
