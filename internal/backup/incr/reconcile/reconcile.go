// Package reconcile 实现增量任务的启动对账。
//
// 对账范围见 docs/DEVELOPMENT.md 第 12 节：
//  1. 把旧版 <target>/.tmp 迁移为 <target>/tmp，并删除本任务的残留临时文件；
//  2. 扫描 <target> 布局中的正式卷文件（根目录 dlist、dblock/、dindex/），
//     与索引库 remotevolume 对比；
//  3. 清理 remotevolume.state=temporary 的卷记录与卷文件；
//  4. 把既不被 blocksetentry 引用、也不匹配 blocklisthash.hash 的块
//     移入 deletedblock。
//
// 设计原则是只做安全、可恢复的操作：无索引库记录的卷文件只告警不删除，
// 唯一例外是 pipeline 通过 pending 清单明确标记为“已落盘、未记账”的卷
// （中断运行的残留），对账会删除它们。索引库外键或写操作失败只记 warning，
// 不中断其余卷/块的清理。ctx 取消时返回已经完成的 Report 与 ctx.Err()。
package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
)

// remotevolume.state 的取值，见 docs/DEVELOPMENT.md 第 6 节。
// 当前生产代码只会写入 temporary/uploaded/missing 三种状态；deleting/deleted
// 仅保留在文档的 schema 说明中，没有代码路径会产生。
const (
	stateTemporary = "temporary"
	stateUploaded  = "uploaded"
	stateMissing   = "missing"
)

// Options 是一次对账的输入。
type Options struct {
	Task config.Task
	DB   *index.DB
	Log  *logfile.Logger // 可为 nil
}

// Report 汇总一次对账的结果。
//
// Missing 与 Extra 的卷名来自索引库/磁盘原始文件名；TemporaryRemoved、
// PendingRemoved 与 OrphanBlocks 只统计本次实际删除成功的数量。
// PendingRemoved 来自 {target}/tmp/{taskid}.pending.json：pipeline 在卷落盘
// 但尚未记账时写入，对账据此删除中断运行留下的未记录卷。Warnings 包含
// 非致命问题，调用方可直接展示。
type Report struct {
	TemporaryRemoved int      // 删除的 temporary 卷数量
	PendingRemoved   int      // 依据 pending 清单删除的残留卷数量
	Missing          []string // DB 有、磁盘缺失的卷名
	Extra            []string // 磁盘有、DB 无记录的卷名
	OrphanBlocks     int64    // 移到 deletedblock 并删除的孤立 block 数
	Warnings         []string
}

// Run 对增量任务执行一次启动对账。
//
// 目标目录不存在时跳过磁盘侧操作（不标记 missing），避免备份盘未挂载时
// 把全部卷误判为缺失；索引库中无外键引用的 temporary 记录仍会被清理。
// 目标路径存在但不是目录时返回错误。
//
// 返回的 Report 始终包含已完成部分的结果；ctx 取消时 error 为 ctx.Err()。
func Run(ctx context.Context, opts Options) (Report, error) {
	var report Report
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if strings.TrimSpace(opts.Task.ID) == "" {
		return report, errors.New("对账失败：任务 ID 不能为空")
	}
	if opts.DB == nil {
		return report, errors.New("对账失败：索引数据库不能为空")
	}

	r := &runner{
		taskID: opts.Task.ID,
		target: opts.Task.TargetPath,
		db:     opts.DB,
		log:    opts.Log,
		report: &report,
	}
	err := r.run(ctx)
	return report, err
}

type runner struct {
	taskID string
	target string
	db     *index.DB
	log    *logfile.Logger
	report *Report
}

// diskVolume 是目标目录中一个正式卷文件的磁盘信息。
type diskVolume struct {
	size int64
}

// run 按第 12 节的顺序执行对账。每一步之间检查 ctx。
func (r *runner) run(ctx context.Context) error {
	targetUsable, err := r.checkTarget()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 先迁移旧版 .tmp：pending 清单只有落到新目录后才会被下面的清理步骤读取。
	if targetUsable {
		volume.MigrateLegacyTempDir(r.target)
	}

	if err := r.cleanTemporaryFiles(ctx, targetUsable); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var diskVolumes map[string]diskVolume
	if targetUsable {
		diskVolumes, err = r.scanVolumeFiles(ctx)
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	volumes, err := r.db.ListVolumes(ctx, "")
	if err != nil {
		return fmt.Errorf("[%s] 读取索引库卷列表失败: %w", r.taskID, err)
	}

	if targetUsable {
		// 先按 pending 清单删除中断运行的残留，再与磁盘对比：已被清理的卷
		// 不应出现在 Extra 汇总里。
		if err := r.cleanPendingVolumes(ctx, volumes, diskVolumes); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if targetUsable {
		if err := r.compareVolumes(ctx, volumes, diskVolumes); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := r.cleanupTemporaryVolumes(ctx, volumes); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := r.cleanupOrphanBlocks(ctx); err != nil {
		return err
	}
	// 处理结束后收尾：pending 清单清空后 tmp 可能已经为空，删除空目录；
	// 非空（其他任务文件、删除失败的清单）时 os.Remove 失败并静默忽略。
	if targetUsable {
		r.removeEmptyTmpDir()
	}
	return nil
}

// checkTarget 判断目标目录是否可用于磁盘侧对账。
//
// 返回 false 表示目标目录为空或不存在：此时跳过磁盘扫描与 missing 判定，
// 只记 warning。目标路径存在但不是目录属于配置错误，直接返回错误。
func (r *runner) checkTarget() (bool, error) {
	if strings.TrimSpace(r.target) == "" {
		r.warn("目标目录为空，跳过磁盘清理与卷文件对账")
		return false, nil
	}
	info, err := os.Stat(r.target)
	if err != nil {
		if os.IsNotExist(err) {
			r.warn("目标目录 %s 不存在，跳过磁盘清理与卷文件对账", r.target)
			return false, nil
		}
		return false, fmt.Errorf("[%s] 读取目标目录失败 %s: %w", r.taskID, r.target, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("[%s] 目标路径不是目录: %s", r.taskID, r.target)
	}
	return true, nil
}

// cleanTemporaryFiles 删除 <target>/tmp 下本任务的残留临时文件。
//
// 只处理同时满足以下条件的普通文件：文件名以 "{taskid}_" 开头、包含
// ".tmp"、不是目录/符号链接。其他任务的文件与子目录一律保留。
func (r *runner) cleanTemporaryFiles(ctx context.Context, targetUsable bool) error {
	if !targetUsable {
		return nil
	}
	tmpDir := volume.TempDir(r.target)
	info, err := os.Stat(tmpDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("[%s] 读取临时卷目录失败 %s: %w", r.taskID, tmpDir, err)
	}
	if !info.IsDir() {
		r.warn("临时卷路径不是目录，跳过残留清理: %s", tmpDir)
		return nil
	}

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return fmt.Errorf("[%s] 读取临时卷目录失败 %s: %w", r.taskID, tmpDir, err)
	}

	prefix := r.taskID + "_"
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.Contains(name, ".tmp") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			r.warn("读取残留临时文件信息失败 %s: %v", name, err)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(tmpDir, name)
		if err := os.Remove(path); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			r.warn("删除残留临时文件失败 %s: %v", path, err)
			continue
		}
		r.logInfo("启动对账: 删除残留临时文件 %s", path)
	}
	return nil
}

// removeEmptyTmpDir 尝试删除空的 {target}/tmp；目录不存在、非空或路径
// 不是目录时静默忽略。
func (r *runner) removeEmptyTmpDir() {
	volume.RemoveEmptyTempDir(r.target)
}

// scanVolumeFiles 扫描目标目录布局，返回本任务正式卷的文件名与大小。
//
// 卷位于三个位置：根目录的 dlist、dblock/ 下的 dblock、dindex/ 下的 dindex；
// 其余普通文件（含其他任务的卷、非法命名）一律忽略。
func (r *runner) scanVolumeFiles(ctx context.Context) (map[string]diskVolume, error) {
	files, err := volume.ScanLayout(r.target)
	if err != nil {
		return nil, fmt.Errorf("[%s] 读取目标目录布局失败 %s: %w", r.taskID, r.target, err)
	}

	volumes := make(map[string]diskVolume)
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 只保留本任务的严格卷名；ScanLayout 已保证是普通文件。
		if !volume.MatchTaskName(r.taskID, file.Name) {
			continue
		}
		volumes[file.Name] = diskVolume{size: file.Size}
	}
	return volumes, nil
}

// pendingJournalFile 是 pipeline 写出的 pending 清单的磁盘格式。
// 与 incr.pendingJournal 保持一致，但本包独立解码，避免从 pipeline 包
// 暴露未导出的实现类型。
type pendingJournalFile struct {
	TaskID  string   `json:"task_id"`
	Volumes []string `json:"volumes"`
}

// cleanPendingVolumes 按 {target}/tmp/{taskid}.pending.json 删除“已落盘、
// 尚未记账”的残留卷。
//
// pipeline 写卷顺序是“文件原子改名 → 索引库事务提交”，两步之间进程被强杀
// 会留下磁盘有、索引库无记录的卷。清单里的卷名只信任本任务的合法卷名；已出现
// 在 remotevolume 中的条目说明其实已经记账，必须保留文件。文件不存在时跳过。
// 处理完成后删除清单；上下文取消或删除文件失败时保留清单，供下次重试。
//
// 成功删除的卷同时从 disk 中移除，避免后续 compareVolumes 把它们计入 Extra。
func (r *runner) cleanPendingVolumes(ctx context.Context, volumes []index.RemoteVolume, disk map[string]diskVolume) error {
	path := filepath.Join(volume.TempDir(r.target), r.taskID+".pending.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		r.warn("读取 pending 卷清单失败 %s: %v", path, err)
		return nil
	}

	var journal pendingJournalFile
	if err := json.Unmarshal(data, &journal); err != nil {
		r.warn("解析 pending 卷清单失败 %s: %v", path, err)
		return nil
	}
	if journal.TaskID != r.taskID {
		r.warn("pending 卷清单 %s 的任务 ID %q 与当前任务 %q 不一致，跳过", path, journal.TaskID, r.taskID)
		return nil
	}

	known := make(map[string]struct{}, len(volumes))
	for i := range volumes {
		if err := ctx.Err(); err != nil {
			return err
		}
		known[volumes[i].Name] = struct{}{}
	}

	names := append([]string(nil), journal.Volumes...)
	sort.Strings(names)
	removeFailed := false
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			// 保留清单，下次启动继续处理。
			return err
		}
		// 只信任本任务的正式卷名；MatchTaskName 同时保证 name 是纯文件名。
		if !volume.MatchTaskName(r.taskID, name) {
			continue
		}
		if _, ok := known[name]; ok {
			// 已记账（崩溃发生在提交之后、移除清单之前），保留文件。
			continue
		}
		// 卷名只用于定位布局中的路径（dblock/dindex 子目录或根目录 dlist）。
		volumePath := volume.Path(r.target, name)
		info, err := os.Lstat(volumePath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			r.warn("读取 pending 卷文件信息失败 %s: %v", volumePath, err)
			removeFailed = true
			continue
		}
		if !info.Mode().IsRegular() {
			// 正式卷必须是普通文件；目录/设备等不在这里删除。
			continue
		}
		if err := os.Remove(volumePath); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			r.warn("删除 pending 卷文件失败 %s: %v", volumePath, err)
			removeFailed = true
			continue
		}
		delete(disk, name)
		r.report.PendingRemoved++
		r.logInfo("启动对账: 清理中断运行的残留卷 %s", volumePath)
	}

	if removeFailed {
		// 有文件删不掉时保留清单，下次启动可以重试。
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		r.warn("删除 pending 卷清单失败 %s: %v", path, err)
	}
	return nil
}

// compareVolumes 把索引库记录与磁盘卷文件对比。
//
//   - DB 有、磁盘无：uploaded/missing 卷标记为 missing（已是 missing 时不
//     重复写库与记 error 日志）；temporary/deleting/deleted 不在这里处理。
//   - 磁盘有、DB 无：收集后生成一条汇总 warning，不自动删除。
//   - 两边都有但大小不一致：记 warning，不修改状态。
//   - 磁盘有且大小匹配、状态为 missing：批量改回 uploaded（备盘重新挂载后
//     恢复状态，避免 verify 永久误报 missing）。
//
// 整卷哈希校验成本高（卷可达数十 MB），不在启动对账中重复计算；体积
// 校验已能发现截断/覆盖，完整哈希校验留给后续 verify 命令。
func (r *runner) compareVolumes(ctx context.Context, volumes []index.RemoteVolume, disk map[string]diskVolume) error {
	known := make(map[string]struct{}, len(volumes))
	var markMissing, restoreUploaded []index.RemoteVolume
	for i := range volumes {
		if err := ctx.Err(); err != nil {
			return err
		}
		v := volumes[i]
		known[v.Name] = struct{}{}

		dv, ok := disk[v.Name]
		if !ok {
			if v.State == stateTemporary {
				// temporary 由第 4 步清理，不能改成 missing。
				continue
			}
			r.report.Missing = append(r.report.Missing, v.Name)
			if v.State == stateMissing {
				// 已经是 missing，不重复写库与记 error 日志。
				continue
			}
			markMissing = append(markMissing, v)
			continue
		}

		if v.Size > 0 && dv.size != v.Size {
			r.warn("卷 %s 大小不一致：索引库记录 %d 字节，磁盘 %d 字节", v.Name, v.Size, dv.size)
			continue
		}
		if v.State == stateMissing {
			restoreUploaded = append(restoreUploaded, v)
		}
	}

	if err := r.updateVolumeStates(ctx, markMissing, restoreUploaded); err != nil {
		r.warn("批量更新卷状态失败: %v", err)
	} else {
		for i := range markMissing {
			r.logError("卷文件缺失，已标记 state=missing: %s", markMissing[i].Name)
		}
		if len(restoreUploaded) > 0 {
			r.logInfo("磁盘卷已恢复，状态改回 uploaded: %d 个", len(restoreUploaded))
		}
	}

	extra := make([]string, 0)
	for name := range disk {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := known[name]; ok {
			continue
		}
		extra = append(extra, name)
	}
	sort.Strings(extra)
	if len(extra) == 0 {
		return nil
	}

	// 每个任务只生成一条汇总 warning，避免中断运行后刷屏。
	var dblock, dindex, dlist int
	var totalSize int64
	for _, name := range extra {
		totalSize += disk[name].size
		switch typ, _ := volume.Classify(name); typ {
		case volume.TypeBlock:
			dblock++
		case volume.TypeIndex:
			dindex++
		case volume.TypeList:
			dlist++
		}
	}
	r.report.Extra = append(r.report.Extra, extra...)
	r.warn("发现 %d 个索引库未记录的卷（dlist %d / dblock %d / dindex %d，共 %s）："+
		"可能来自中断的运行，或索引库重建前留下的旧版本；可在“校验与修复”中查看和处理",
		len(extra), dlist, dblock, dindex, humanSize(totalSize))
	return nil
}

// updateVolumeStates 在单个事务中把缺失卷标记为 missing、把已恢复的
// missing 卷改回 uploaded。一次提交避免逐个卷产生独立事务。
func (r *runner) updateVolumeStates(ctx context.Context, missing, uploaded []index.RemoteVolume) error {
	if len(missing) == 0 && len(uploaded) == 0 {
		return nil
	}
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("开始卷状态事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	for i := range missing {
		if err := tx.UpdateVolumeState(ctx, missing[i].ID, stateMissing); err != nil {
			return fmt.Errorf("把缺失卷 %s 标记为 missing 失败: %w", missing[i].Name, err)
		}
	}
	for i := range uploaded {
		if err := tx.UpdateVolumeState(ctx, uploaded[i].ID, stateUploaded); err != nil {
			return fmt.Errorf("把卷 %s 改回 uploaded 失败: %w", uploaded[i].Name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交卷状态变更失败: %w", err)
	}
	committed = true
	return nil
}

// humanSize 把字节数格式化为 B/KB/MB/GB，保留 1 位小数（B 不带小数）。
func humanSize(size int64) string {
	if size < 0 {
		size = 0
	}
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	units := []string{"KB", "MB", "GB"}
	value := float64(size)
	for i, unit := range units {
		value /= 1024
		if value < 1024 || i == len(units)-1 {
			return fmt.Sprintf("%.1f %s", value, unit)
		}
	}
	return fmt.Sprintf("%d B", size)
}

// cleanupTemporaryVolumes 删除 state=temporary 的卷记录与卷文件。
func (r *runner) cleanupTemporaryVolumes(ctx context.Context, volumes []index.RemoteVolume) error {
	for i := range volumes {
		if err := ctx.Err(); err != nil {
			return err
		}
		v := volumes[i]
		if v.State != stateTemporary {
			continue
		}
		deleted, err := r.removeTemporaryVolume(ctx, v)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			r.warn("清理 temporary 卷 %s 失败: %v", v.Name, err)
			continue
		}
		if !deleted {
			continue
		}
		r.report.TemporaryRemoved++
		r.logInfo("启动对账: 删除 temporary 卷记录与文件 %s", v.Name)
	}
	return nil
}

// removeTemporaryVolume 删除单个 temporary 卷。
//
// 只删除既不被 blocksetentry、也不匹配 blocklisthash.hash 的块；只要仍有块
// 被已提交版本引用，就保留整个卷（返回 deleted=false 与 nil error），避免
// 破坏旧版本。块清理完成后依次删除 indexblocklink、卷记录与磁盘文件。
func (r *runner) removeTemporaryVolume(ctx context.Context, v index.RemoteVolume) (bool, error) {
	unreferenced, err := r.db.ListUnreferencedBlocksByVolume(ctx, v.ID)
	if err != nil {
		return false, fmt.Errorf("读取卷的未引用块失败: %w", err)
	}
	ids := make([]int64, 0, len(unreferenced))
	for i := range unreferenced {
		ids = append(ids, unreferenced[i].ID)
	}
	if _, err := r.db.DeleteBlocksByIDs(ctx, ids); err != nil {
		return false, fmt.Errorf("删除卷的未引用块失败: %w", err)
	}

	remaining, err := r.db.ListBlocksByVolume(ctx, v.ID)
	if err != nil {
		return false, fmt.Errorf("读取卷的剩余块失败: %w", err)
	}
	if len(remaining) > 0 {
		r.warn("temporary 卷 %s 仍有 %d 个块仍被版本引用，保留卷记录与文件", v.Name, len(remaining))
		return false, nil
	}

	// temporary 卷关联的 indexblocklink 也属于未提交的运行，必须先删除，
	// 否则 remotevolume 外键会阻止清理并让记录长期残留。
	if _, err := r.db.DeleteIndexBlockLinksByVolume(ctx, v.ID); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("删除卷的索引关联失败: %w", err)
	}

	if err := r.db.DeleteVolume(ctx, v.ID); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		if errors.Is(err, index.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("删除卷记录失败: %w", err)
	}

	r.removeTemporaryVolumeFile(v.Name)
	return true, nil
}

// removeTemporaryVolumeFile 按卷名删除布局中的卷文件。文件不存在不算错误；
// 删除失败记 warning。卷名不是安全的本地文件名时跳过，避免路径穿越。
func (r *runner) removeTemporaryVolumeFile(name string) {
	if !volume.ValidName(name) {
		r.warn("temporary 卷 %q 的卷名不是安全的文件名，跳过磁盘文件删除", name)
		return
	}
	if strings.TrimSpace(r.target) == "" {
		r.warn("目标目录为空，无法删除 temporary 卷文件 %s", name)
		return
	}
	path := volume.Path(r.target, name)
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return
		}
		r.warn("删除 temporary 卷文件失败 %s: %v", path, err)
		return
	}
	r.logInfo("启动对账: 删除 temporary 卷文件 %s", path)
}

// orphanBlockBatchSize 是孤儿块清理每批的事务大小。deletedblock 有
// (hash,size,volume_id) 唯一约束，InsertDeletedBlockIgnore 保证重复对账幂等。
const orphanBlockBatchSize = 500

// cleanupOrphanBlocks 把逻辑孤儿块移入 deletedblock 后删除 block 行。
// 按批提交事务；某一批失败时回退到逐块处理，单个块失败只记 warning。
func (r *runner) cleanupOrphanBlocks(ctx context.Context) error {
	blocks, err := r.db.ListUnreferencedBlocks(ctx)
	if err != nil {
		return fmt.Errorf("[%s] 查询未引用块失败: %w", r.taskID, err)
	}

	for start := 0; start < len(blocks); start += orphanBlockBatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + orphanBlockBatchSize
		if end > len(blocks) {
			end = len(blocks)
		}
		deleted, err := r.cleanupOrphanBlockBatch(ctx, blocks[start:end])
		if err == nil {
			r.report.OrphanBlocks += deleted
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		r.warn("批量清理未引用块失败，改为逐块重试: %v", err)
		for i := start; i < end; i++ {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			r.cleanupOrphanBlock(ctx, blocks[i])
		}
	}
	return nil
}

// cleanupOrphanBlockBatch 在一个事务中记录并删除一批未引用块，返回删除的
// block 行数。任一块失败则整批回滚，由调用方逐块重试。
func (r *runner) cleanupOrphanBlockBatch(ctx context.Context, blocks []index.Block) (int64, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("开始孤儿块清理事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var deleted int64
	for i := range blocks {
		b := blocks[i]
		entry := &index.DeletedBlock{Hash: b.Hash, Size: b.Size, VolumeID: b.VolumeID}
		if err := tx.InsertDeletedBlockIgnore(ctx, entry); err != nil {
			return 0, fmt.Errorf("记录已删除块 %s 失败: %w", b.Hash, err)
		}
		if err := tx.DeleteBlock(ctx, b.ID); err != nil {
			if errors.Is(err, index.ErrNotFound) {
				continue
			}
			return 0, fmt.Errorf("删除孤立块 %s 失败: %w", b.Hash, err)
		}
		deleted++
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交孤儿块清理失败: %w", err)
	}
	committed = true
	return deleted, nil
}

// cleanupOrphanBlock 是批量失败后的逐块回退路径。
func (r *runner) cleanupOrphanBlock(ctx context.Context, b index.Block) {
	entry := &index.DeletedBlock{Hash: b.Hash, Size: b.Size, VolumeID: b.VolumeID}
	if err := r.db.InsertDeletedBlockIgnore(ctx, entry); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return
		}
		r.warn("记录已删除块 %s 失败: %v", b.Hash, err)
		return
	}
	if err := r.db.DeleteBlock(ctx, b.ID); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return
		}
		if errors.Is(err, index.ErrNotFound) {
			return
		}
		r.warn("删除孤立块 %s 失败: %v", b.Hash, err)
		return
	}
	r.report.OrphanBlocks++
}

// logInfo 写入 Info 日志（含 task id）。Log 可为 nil。
func (r *runner) logInfo(format string, args ...any) {
	if r.log == nil {
		return
	}
	r.log.Info("[%s] %s", r.taskID, fmt.Sprintf(format, args...))
}

// logError 写入 Error 日志（含 task id）。Log 可为 nil。
func (r *runner) logError(format string, args ...any) {
	if r.log == nil {
		return
	}
	r.log.Error("[%s] %s", r.taskID, fmt.Sprintf(format, args...))
}

// warn 记录非致命问题：加入 Report.Warnings 并写 WARN 日志。日志含 task id。
func (r *runner) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.report.Warnings = append(r.report.Warnings, msg)
	if r.log != nil {
		r.log.Warn("[%s] %s", r.taskID, msg)
	}
}
