package full

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"autobackup/internal/backup/restorecommon"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
	"autobackup/internal/taskpause"
)

// RestoreOptions 是全量恢复的配置。
//
// Conflict 只接受 "overwrite"（默认）、"skip"、"rename"；空值等同 overwrite。
// TaskID/Log/Bus 用于日志与进度，均可为空。
type RestoreOptions struct {
	ZipPath   string
	TargetDir string
	Conflict  string // "overwrite" | "skip" | "rename"；空=overwrite
	TaskID    string // 日志/进度用，可为空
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

	// OnWarning 可选：每产生一条告警后回调其原文，与 RestoreReport.Warnings
	// 一一对应、顺序一致。nil 时不回调。
	OnWarning func(msg string)
}

// RestoreReport 是一次全量恢复的结果。
//
// Files/Bytes 只统计成功写入的文件；Skipped 是冲突或非法路径跳过的条目数；
// Warnings 记录非法文件名、符号链接、元数据恢复失败等全部告警。
type RestoreReport struct {
	Files    int64
	Bytes    int64
	Skipped  int64
	Warnings []string
}

const (
	// restoreLogInterval 是 [恢复] 逐文件日志的节流间隔；告警不受节流限制。
	restoreLogInterval = time.Second

	// 进度回调节流：几万文件的恢复若每文件都写 job 锁会让 Get()/copyProgress
	// 长时间等待。按文件数/时间节流，终态强制上报。
	restoreProgressMinInterval = 100 * time.Millisecond
	restoreProgressMinBytes    = 1 << 20
)

// restoreKind 是 zip 条目的类别。
type restoreKind int

const (
	restoreKindFile restoreKind = iota
	restoreKindDir
	restoreKindSymlink
)

// restoreOutcome 是单个文件的处理结果。
type restoreOutcome int

const (
	restoreSucceeded restoreOutcome = iota
	restoreSkipped
	restoreFailed
)

// Restore 把全量 zip 解压到目标目录。
//
// 路径安全：条目名统一转成 "/" 分隔的相对路径，逐段用 fsutil.IsValidName 校验，
// 再用 filepath.Rel + filepath.IsLocal 确认目标路径位于 TargetDir 内；任何不满足
// 的条目跳过并告警。符号链接条目在 v1 中不重建。单个条目失败只记告警并继续；
// zip 打不开、目标目录不可写等前置错误返回 error。ctx 取消返回 ctx.Err()，
// 已恢复的文件保留，不要求回滚。
func Restore(ctx context.Context, opts RestoreOptions) (RestoreReport, error) {
	var report RestoreReport
	if err := ctx.Err(); err != nil {
		return report, err
	}

	conflict, err := restoreConflict(opts.Conflict)
	if err != nil {
		return report, err
	}

	zipPath, target, err := restorePrecheck(opts)
	if err != nil {
		return report, err
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}

	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return report, fmt.Errorf("打开 zip 文件失败 %s: %w", zipPath, err)
	}
	defer func() { _ = reader.Close() }()

	run := &restoreRun{
		log:        opts.Log,
		bus:        opts.Bus,
		taskID:     opts.TaskID,
		kind:       opts.Kind,
		jobID:      opts.JobID,
		target:     target,
		report:     &report,
		started:    time.Now(),
		onProgress: opts.OnProgress,
		onWarning:  opts.OnWarning,

		verifiedDirs: make(map[string]struct{}),
	}
	defer run.clearActive()
	// 终态强制上报一次，保证被节流的计数收敛到最终报告（含成功/取消/出错路径）。
	defer run.emitProgress(true)

	// 先分类并统计总量，进度条在真正写入前就能显示文件数/总字节。
	items := make([]restoreItem, len(reader.File))
	for i, file := range reader.File {
		kind := restoreEntryKind(file)
		items[i] = restoreItem{file: file, kind: kind}
		if kind == restoreKindFile {
			run.filesTotal++
			run.bytesTotal += int64(file.UncompressedSize64)
		}
	}
	run.progress("")

	caseInsensitive := fsutil.CaseInsensitiveFS(target)
	seenCase := make(map[string]string)
	dirs := make(map[string]fsutil.Meta)

	buf := make([]byte, copyBufferSize)
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return report, err
		}

		file := item.file
		if item.kind == restoreKindSymlink {
			// 全量备份跟随符号链接，不会产生链接条目；外部 zip 的链接不重建，
			// 避免经由链接把数据写到目标目录之外。
			run.addWarning(fmt.Sprintf("跳过符号链接 %s: v1 不支持恢复符号链接", file.Name))
			continue
		}

		rel, isDir, pathErr := restoreRelPath(target, file)
		if pathErr != nil {
			run.skip()
			run.addWarning(pathErr.Error())
			if item.kind == restoreKindFile {
				run.fileDone(0, file.Name)
			}
			continue
		}

		if item.kind == restoreKindDir || isDir {
			if err := run.mkdirAll(rel); err != nil {
				run.skip()
				run.addWarning(fmt.Sprintf("创建目录 %s 失败: %v", rel, err))
				continue
			}
			dirs[rel] = fsutil.Meta{
				Type:    "dir",
				MtimeNS: restoreModTime(file).UnixNano(),
				Mode:    uint32(file.Mode().Perm()),
			}
			continue
		}

		// 目标文件系统不区分大小写时（Windows 等），zip 内 A.txt 与 a.txt
		// 会互相覆盖；保留首个并跳过后续条目。
		if caseInsensitive {
			key := strings.ToLower(rel)
			if first, ok := seenCase[key]; ok {
				run.skip()
				run.addWarning(fmt.Sprintf("跳过大小写冲突条目 %s: 已恢复 %s", rel, first))
				run.fileDone(0, rel)
				continue
			}
			seenCase[key] = rel
		}

		run.logFile(rel)
		n, outcome, err := run.restoreFile(ctx, file, rel, conflict, buf)
		if err != nil {
			// 当前条目只在 ctx 取消时返回 error；其余失败都转为告警并继续。
			return report, err
		}
		doneBytes := int64(0)
		switch outcome {
		case restoreSucceeded:
			report.Files++
			report.Bytes += n
			doneBytes = n
		case restoreSkipped:
			run.skip()
		}
		run.fileDone(doneBytes, rel)
	}

	if err := ctx.Err(); err != nil {
		return report, err
	}

	// 写文件会更新父目录 mtime，目录元数据必须最后恢复；按深度从深到浅，
	// 避免先给父目录设置只读权限后无法处理子目录。
	if err := run.applyDirMeta(ctx, dirs); err != nil {
		return report, err
	}

	elapsed := time.Since(run.started)
	if elapsed < 0 {
		elapsed = 0
	}
	label := run.taskID
	if label == "" {
		label = "恢复"
	}
	run.info("[%s] 恢复完成 — %d files, 用时 %s, %s",
		label, report.Files, formatElapsed(elapsed), target)

	return report, nil
}

// restoreItem 预分类的 zip 条目，避免遍历时重复判断类型。
type restoreItem struct {
	file *zip.File
	kind restoreKind
}

// restoreRun 汇总一次恢复的进度、日志与报告。
type restoreRun struct {
	log    *logfile.Logger
	bus    *state.Bus
	taskID string
	kind   string
	jobID  string
	target string
	report *RestoreReport

	started    time.Time
	filesTotal int64
	bytesTotal int64
	filesDone  int64
	bytesDone  int64
	lastLog    time.Time

	onProgress func(restored, skipped, bytes int64)
	onWarning  func(msg string)
	// progressAt/progressBytes 记录上次回调的时点与字节数，用于节流；
	// progressSent 保证终态强制上报一次。
	progressAt    time.Time
	progressBytes int64
	progressSent  bool

	// verifiedDirs 缓存本次恢复已校验/创建的相对目录 (/ 分隔)。恢复任务单
	// 写者执行；缓存避免每个文件都从 target 开始逐段 Lstat。
	verifiedDirs map[string]struct{}
}

// progress 更新本任务进度；Bus 按 TaskID 原子合并，其他任务条目不受影响。
func (r *restoreRun) progress(current string) {
	if r.bus == nil {
		return
	}

	kind := r.kind
	if kind == "" {
		kind = "restore"
	}
	r.bus.UpdateActive(state.Active{
		TaskID:      r.taskID,
		Kind:        kind,
		JobID:       r.jobID,
		Phase:       "restoring",
		FilesTotal:  r.filesTotal,
		FilesDone:   r.filesDone,
		BytesTotal:  r.bytesTotal,
		BytesDone:   r.bytesDone,
		CurrentFile: current,
		OutputPath:  r.target,
		StartedAt:   r.started.UTC().Format(time.RFC3339),
		// 恢复时读取备份与写入目标大致同量，写速率直接用已恢复字节数。
		BytesWritten: r.bytesDone,
	})
}

// fileDone 记录一个文件条目的处理结果并刷新进度。
func (r *restoreRun) fileDone(n int64, current string) {
	r.filesDone++
	r.bytesDone += n
	r.progress(current)
	r.emitProgress(false)
}

// emitProgress 按需把当前报告计数回调给作业层。按字节/时间节流，避免几万
// 文件每文件写一次 job 锁；force=true 用于终态，保证收敛到最终值。
func (r *restoreRun) emitProgress(force bool) {
	if r.onProgress == nil {
		return
	}
	now := time.Now()
	if !force && r.progressSent &&
		r.bytesDone-r.progressBytes < restoreProgressMinBytes &&
		now.Sub(r.progressAt) < restoreProgressMinInterval {
		return
	}
	r.progressAt = now
	r.progressBytes = r.bytesDone
	r.progressSent = true
	r.onProgress(r.report.Files, r.report.Skipped, r.report.Bytes)
}

// clearActive 移除本任务的 active 条目；成功、失败、取消都会执行。
func (r *restoreRun) clearActive() {
	if r.bus == nil {
		return
	}
	r.bus.RemoveActive(r.taskID)
}

// logFile 按 1 秒节流记录逐文件日志；首条必定记录。
func (r *restoreRun) logFile(rel string) {
	if r.log == nil {
		return
	}
	now := time.Now()
	if !r.lastLog.IsZero() && now.Sub(r.lastLog) < restoreLogInterval {
		return
	}
	r.lastLog = now
	r.log.Info("[恢复] %s", rel)
}

func (r *restoreRun) info(format string, args ...any) {
	if r.log != nil {
		r.log.Info(format, args...)
	}
}

// skip 递增跳过计数。计数直接来自 report，回调在 fileDone 中统一节流上报。
func (r *restoreRun) skip() {
	r.report.Skipped++
}

// addWarning 记录告警并写日志；Warnings 保留全部条目，便于恢复报告汇总。
func (r *restoreRun) addWarning(msg string) {
	r.report.Warnings = append(r.report.Warnings, msg)
	if r.onWarning != nil {
		r.onWarning(msg)
	}
	if r.log != nil {
		r.log.Warn("%s", msg)
	}
}

// restoreFile 恢复单个文件：解压到同目录临时文件 → Sync → Close → 原子改名，
// 最后应用 mtime/权限。ctx 取消是唯一的致命错误；其余失败记告警并继续。
func (r *restoreRun) restoreFile(ctx context.Context, file *zip.File, rel, conflict string, buf []byte) (int64, restoreOutcome, error) {
	if err := ctx.Err(); err != nil {
		return 0, restoreFailed, err
	}
	if err := taskpause.Wait(ctx); err != nil {
		return 0, restoreFailed, err
	}

	dest := filepath.Join(r.target, filepath.FromSlash(rel))
	resolved, skip, info, err := restorecommon.ResolveTarget(dest, conflict)
	if err != nil {
		var renameErr *restorecommon.RenameError
		if errors.As(err, &renameErr) {
			r.addWarning(fmt.Sprintf("生成重命名目标失败 %s: %v", rel, restoreRenameMessage(renameErr)))
			return 0, restoreSkipped, nil
		}
		r.addWarning(fmt.Sprintf("检查目标文件失败 %s: %v", dest, err))
		return 0, restoreFailed, nil
	}
	if skip {
		return 0, restoreSkipped, nil
	}
	dest = resolved
	if info != nil && conflict == restorecommon.ConflictOverwrite && info.IsDir() {
		r.addWarning(fmt.Sprintf("无法覆盖同名目录，已跳过: %s", dest))
		return 0, restoreSkipped, nil
	}

	if err := r.mkdirAll(restoreParent(rel)); err != nil {
		r.addWarning(fmt.Sprintf("创建文件父目录失败 %s: %v", rel, err))
		return 0, restoreSkipped, nil
	}

	rc, err := file.Open()
	if err != nil {
		r.addWarning(fmt.Sprintf("打开 zip 条目失败 %s: %v", rel, err))
		return 0, restoreFailed, nil
	}
	defer func() { _ = rc.Close() }()

	tmp, err := restorecommon.CreateTemp(filepath.Dir(dest))
	if err != nil {
		r.addWarning(fmt.Sprintf("创建恢复临时文件失败 %s: %v", filepath.Dir(dest), err))
		return 0, restoreFailed, nil
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		_ = tmp.Close()
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	n, err := io.CopyBuffer(tmp, restorecommon.NewContextReader(ctx, rc), buf)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return n, restoreFailed, ctxErr
		}
		r.addWarning(fmt.Sprintf("写入恢复文件失败 %s: %v", rel, err))
		return n, restoreFailed, nil
	}
	if err := tmp.Sync(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return n, restoreFailed, ctxErr
		}
		r.addWarning(fmt.Sprintf("同步恢复文件失败 %s: %v", rel, err))
		return n, restoreFailed, nil
	}
	if err := tmp.Close(); err != nil {
		r.addWarning(fmt.Sprintf("关闭恢复临时文件失败 %s: %v", rel, err))
		return n, restoreFailed, nil
	}
	if err := ctx.Err(); err != nil {
		return n, restoreFailed, err
	}
	if err := taskpause.Wait(ctx); err != nil {
		return n, restoreFailed, err
	}
	if err := restorecommon.RenameInto(tmpPath, dest, conflict == restorecommon.ConflictOverwrite); err != nil {
		r.addWarning(fmt.Sprintf("保存恢复文件失败 %s: %v", rel, err))
		return n, restoreFailed, nil
	}
	renamed = true

	meta := fsutil.Meta{
		Type:    "file",
		Size:    n,
		MtimeNS: restoreModTime(file).UnixNano(),
		Mode:    uint32(restoreFilePerm(file)),
	}
	for _, warn := range fsutil.ApplyMeta(dest, meta) {
		r.addWarning(warn.Error())
	}

	return n, restoreSucceeded, nil
}

// applyDirMeta 按路径深度从深到浅恢复目录 mtime/mode。
func (r *restoreRun) applyDirMeta(ctx context.Context, dirs map[string]fsutil.Meta) error {
	list := make([]restoreDirMeta, 0, len(dirs))
	for rel, meta := range dirs {
		list = append(list, restoreDirMeta{rel: rel, meta: meta})
	}
	sort.SliceStable(list, func(i, j int) bool {
		di, dj := strings.Count(list[i].rel, "/"), strings.Count(list[j].rel, "/")
		if di != dj {
			return di > dj
		}
		return list[i].rel > list[j].rel
	})

	for _, item := range list {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return err
		}
		dest := filepath.Join(r.target, filepath.FromSlash(item.rel))
		for _, warn := range fsutil.ApplyMeta(dest, item.meta) {
			r.addWarning(warn.Error())
		}
	}
	return nil
}

// restoreDirMeta 是待恢复的目录元数据。
type restoreDirMeta struct {
	rel  string
	meta fsutil.Meta
}

// restoreCtxReader 已迁移到 restorecommon.NewContextReader。

// restoreConflict 校验冲突策略，空值按 overwrite 处理。
func restoreConflict(value string) (string, error) {
	policy := restorecommon.NormalizeConflict(value)
	switch policy {
	case restorecommon.ConflictOverwrite,
		restorecommon.ConflictSkip,
		restorecommon.ConflictRename:
		return policy, nil
	default:
		return "", fmt.Errorf("冲突策略 %q 无效：只支持 overwrite、skip、rename", value)
	}
}

// restorePrecheck 校验 zip 与目标目录，必要时创建目标目录并验证可写。
func restorePrecheck(opts RestoreOptions) (zipPath, target string, err error) {
	if strings.TrimSpace(opts.ZipPath) == "" {
		return "", "", errors.New("zip 文件路径不能为空")
	}
	zipPath = filepath.Clean(opts.ZipPath)

	info, err := os.Stat(zipPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "", fmt.Errorf("zip 文件不存在: %s", opts.ZipPath)
		}
		return "", "", fmt.Errorf("读取 zip 文件失败 %s: %w", opts.ZipPath, err)
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("zip 路径不是普通文件: %s", opts.ZipPath)
	}

	if strings.TrimSpace(opts.TargetDir) == "" {
		return "", "", errors.New("恢复目标目录不能为空")
	}
	target = filepath.Clean(opts.TargetDir)

	info, err = os.Stat(target)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return "", "", fmt.Errorf("读取目标目录失败 %s: %w", opts.TargetDir, err)
		}
		// 与全量备份一致：目标目录不存在时自动创建，供首次恢复使用。
		if err := os.MkdirAll(target, 0o755); err != nil {
			return "", "", fmt.Errorf("创建目标目录失败 %s: %w", opts.TargetDir, err)
		}
		if info, err = os.Stat(target); err != nil {
			return "", "", fmt.Errorf("读取目标目录失败 %s: %w", opts.TargetDir, err)
		}
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("目标路径不是目录: %s", opts.TargetDir)
	}
	if err := checkWritable(target); err != nil {
		return "", "", err
	}
	return zipPath, target, nil
}

// restoreEntryKind 判断条目类型；符号链接优先于目录判断，避免名字以 "/" 结尾的
// 链接条目被误创建成目录。目录判断使用平台规范化后的名称：Windows 上
// `dir\` 也应按目录处理，Linux 上反斜杠只是文件名字符。
func restoreEntryKind(file *zip.File) restoreKind {
	if file.Mode()&os.ModeSymlink != 0 {
		return restoreKindSymlink
	}
	name := fsutil.NormalizeArchiveName(file.Name)
	if strings.HasSuffix(name, "/") || file.FileInfo().IsDir() {
		return restoreKindDir
	}
	return restoreKindFile
}

// restoreRelPath 把 zip 条目名转成安全的 "/" 相对路径。
//
// 反斜杠按目标平台处理（Windows 视为分隔符，Linux 保留为文件名字符）；
// 拒绝空名、绝对路径、盘符、UNC、空段、..、NUL 以及平台非法名称
// （Windows 非法字符/保留名/结尾点空格，Linux 非 UTF-8）。
// 最后用 filepath.Rel + filepath.IsLocal 二次确认目标路径位于 target 内。
func restoreRelPath(target string, file *zip.File) (rel string, isDir bool, err error) {
	name := file.Name
	if name == "" {
		return "", false, errors.New("zip 条目名为空，已跳过")
	}
	if strings.ContainsRune(name, 0) {
		return "", false, fmt.Errorf("zip 条目名包含 NUL 字符，已跳过: %q", name)
	}

	rel = fsutil.NormalizeArchiveName(name)
	isDir = strings.HasSuffix(rel, "/") || file.FileInfo().IsDir()
	if isDir {
		rel = strings.TrimSuffix(rel, "/")
	}
	if rel == "" {
		return "", isDir, fmt.Errorf("zip 条目名为空，已跳过: %q", name)
	}
	if strings.HasPrefix(rel, "/") {
		return "", isDir, fmt.Errorf("zip 条目为绝对路径或 UNC 路径，已跳过: %s", name)
	}
	if fsutil.HasDriveLetter(rel) {
		return "", isDir, fmt.Errorf("zip 条目包含 Windows 盘符，已跳过: %s", name)
	}

	for _, segment := range strings.Split(rel, "/") {
		if segment == "" {
			return "", isDir, fmt.Errorf("zip 条目包含空路径段，已跳过: %s", name)
		}
		if segment == ".." {
			return "", isDir, fmt.Errorf("zip 条目包含 .. 路径段，已跳过: %s", name)
		}
		if err := fsutil.IsValidName(segment); err != nil {
			return "", isDir, fmt.Errorf("zip 条目路径非法，已跳过 %s: %v", name, err)
		}
	}

	dest := filepath.Join(target, filepath.FromSlash(rel))
	inside, err := filepath.Rel(target, dest)
	if err != nil {
		return "", isDir, fmt.Errorf("zip 条目路径无法转换，已跳过 %s: %v", name, err)
	}
	if inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) || !filepath.IsLocal(inside) {
		return "", isDir, fmt.Errorf("zip 条目路径越界，已跳过: %s", name)
	}
	return rel, isDir, nil
}

// restoreParent 返回 "/" 相对路径的父目录；顶层文件返回空串。
func restoreParent(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return ""
}

// mkdirAll 逐段创建目标目录，拒绝经由已存在的符号链接或非目录组件写入，
// 保证恢复不会逃出 TargetDir。已验证/创建的目录按相对路径缓存在 run 内，
// 避免每个文件重复从 target 开始 Lstat；恢复任务串行执行，缓存不会跨任务
// 共享。若恢复期间有外部进程替换目录，缓存本身无法替代最终写入系统调用，
// 这里依靠任务锁与单写者约束。
func (r *restoreRun) mkdirAll(relDir string) error {
	if relDir == "" || relDir == "." {
		return nil
	}
	if _, ok := r.verifiedDirs[relDir]; ok {
		return nil
	}

	current := r.target
	prefix := ""
	for _, segment := range strings.Split(relDir, "/") {
		if prefix == "" {
			prefix = segment
		} else {
			prefix += "/" + segment
		}
		current = filepath.Join(current, segment)
		if _, ok := r.verifiedDirs[prefix]; ok {
			continue
		}

		info, err := os.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("路径包含符号链接，拒绝写入: %s", current)
			}
			if !info.IsDir() {
				return fmt.Errorf("路径不是目录: %s", current)
			}
			r.verifiedDirs[prefix] = struct{}{}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("检查目录失败 %s: %w", current, err)
		}
		if err := os.Mkdir(current, 0o755); err != nil {
			// 并发恢复可能刚好创建了同一目录；以最终状态为准。
			if info, statErr := os.Lstat(current); statErr == nil && info.IsDir() {
				r.verifiedDirs[prefix] = struct{}{}
				continue
			}
			return fmt.Errorf("创建目录失败 %s: %w", current, err)
		}
		r.verifiedDirs[prefix] = struct{}{}
	}
	return nil
}

// restoreRenameMessage 把共享包的 rename 失败映射为全量恢复原有文案。
func restoreRenameMessage(err *restorecommon.RenameError) error {
	if err.Exhausted {
		return fmt.Errorf("重命名冲突条目尝试超过 %d 次: %s",
			restorecommon.MaxRenameAttempts, filepath.Base(err.Dest))
	}
	return fmt.Errorf("检查重命名目标失败 %s: %w", err.Candidate, err.Err)
}

// restoreModTime 返回条目 mtime。
//
// Go 的 zip reader 对只有 DOS 时间的条目用 UTC 解释墙钟，而参考实现（Python
// zipfile）与资源管理器写的是本地墙钟；这类条目按本地时间还原。Go writer 会
// 额外写扩展时间戳，此时 Modified 的 Location 不是 time.UTC，直接使用绝对时间。
func restoreModTime(file *zip.File) time.Time {
	if file.ModifiedDate == 0 && file.ModifiedTime == 0 {
		return time.Now()
	}
	m := file.Modified
	if m.IsZero() {
		return time.Now()
	}
	if m.Location() == time.UTC {
		return time.Date(m.Year(), m.Month(), m.Day(), m.Hour(), m.Minute(), m.Second(), 0, time.Local)
	}
	return m
}

// restoreFilePerm 返回 zip 条目的权限位；条目未携带 mode 时按跨平台规则用 0644。
func restoreFilePerm(file *zip.File) os.FileMode {
	perm := file.Mode().Perm()
	if perm == 0 {
		return 0o644
	}
	return perm
}
