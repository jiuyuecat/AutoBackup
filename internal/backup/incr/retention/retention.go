// Package retention 实现增量任务的版本保留策略与版本删除。
//
// 策略与删除语义见 docs/DEVELOPMENT.md 第 10.1、10.2 节：
//   - keep_versions > 0：保留最新 N 个版本；
//   - keep_time 非空：保留 now-keep_time 之后的版本（支持 Nm/Nh/Nd）；
//   - 两者同时配置时取并集（任一条件满足即保留），最新版本永远保留；
//   - 未配置任何策略时保留全部版本。
//
// 删除只清理不再被保留版本引用的数据：filesetentry -> fileset -> dlist 卷，
// 然后是 filelookup、blockset、block。仍被保留版本引用的 blockset/block
// 一律不动。文件删除在数据库事务之外执行，失败只记 warning。
package retention

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
)

// ErrLatestVersion 表示拒绝删除最新版本。
//
// 最新版本是默认恢复目标（Restore.Request.VersionID 为 0 时解析到它），
// 删除后 WebUI 的“最新版本”语义会突然跳变，因此默认拒绝；需要强制删除
// 时由调用方先显式选择新的默认恢复点（后续版本再提供参数）。
var ErrLatestVersion = errors.New("不能删除最新版本")

// keepTimePattern 与 P1-2 的任务校验一致：正整数 + m/h/d。
var keepTimePattern = regexp.MustCompile(`^([0-9]+)[mhd]$`)

// Report 汇总一次保留清理的结果。
//
// DeletedVersions 是删除的版本 ID（时间从新到旧）；DeletedFiles/
// DeletedBlocksets/DeletedBlocks 是本次事务实际删除的行数。Warnings 保存
// 非致命问题（例如 dlist 文件已不存在或无法删除），调用方可直接展示。
type Report struct {
	DeletedVersions  []int64
	DeletedFiles     int64
	DeletedBlocksets int64
	DeletedBlocks    int64
	Warnings         []string
}

// versionEntry 是解析时间后的版本，用于统一排序与策略计算。
type versionEntry struct {
	set index.FileSet
	at  time.Time
}

// VersionsToDelete 按保留策略计算应删除的版本 ID。
//
// sets 的顺序不限：内部按时间从新到旧排序（同一时刻按 ID 从大到小）。
// 返回的 ID 按同样的从新到旧顺序排列。keep_time 非法或版本时间无法解析
// 时返回中文错误。
func VersionsToDelete(sets []index.FileSet, task config.Task, now time.Time) ([]int64, error) {
	if task.KeepVersions < 0 {
		return nil, fmt.Errorf("保留版本数 %d 无效：不能为负数", task.KeepVersions)
	}

	keepDuration, useTime, err := parseKeepTime(task.KeepTime)
	if err != nil {
		return nil, err
	}
	if task.KeepVersions == 0 && !useTime {
		return nil, nil
	}

	entries, err := parseVersions(sets)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}

	var cutoff time.Time
	if useTime {
		cutoff = now.Add(-keepDuration)
	}

	toDelete := make([]int64, 0)
	for i, entry := range entries {
		// 最新版本永远保留，即使策略要求删除它。
		if i == 0 {
			continue
		}
		if task.KeepVersions > 0 && i < task.KeepVersions {
			continue
		}
		// 两个策略取并集：只要时间条件满足就保留。
		if useTime && !entry.at.Before(cutoff) {
			continue
		}
		toDelete = append(toDelete, entry.set.ID)
	}
	return toDelete, nil
}

// parseKeepTime 把 Nm/Nh/Nd 解析为 time.Duration；空值返回 useTime=false。
func parseKeepTime(value string) (time.Duration, bool, error) {
	s := strings.TrimSpace(value)
	if s == "" {
		return 0, false, nil
	}
	m := keepTimePattern.FindStringSubmatch(s)
	if m == nil {
		return 0, false, fmt.Errorf("保留时间 %q 无效：应为 Nm、Nh 或 Nd（如 30d）", value)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n <= 0 {
		return 0, false, fmt.Errorf("保留时间 %q 无效：间隔必须为正整数", value)
	}

	var unit time.Duration
	switch s[len(s)-1] {
	case 'm':
		unit = time.Minute
	case 'h':
		unit = time.Hour
	case 'd':
		unit = 24 * time.Hour
	}
	// 防止 n*unit 溢出为负数。
	if n > int64(1<<62)/int64(unit) {
		return 0, false, fmt.Errorf("保留时间 %q 过大", value)
	}
	return time.Duration(n) * unit, true, nil
}

// parseVersions 解析并排序版本时间。排序规则与 ListFileSets 一致：
// timestamp DESC, id DESC。
func parseVersions(sets []index.FileSet) ([]versionEntry, error) {
	entries := make([]versionEntry, 0, len(sets))
	for _, set := range sets {
		at, err := time.Parse(time.RFC3339, strings.TrimSpace(set.Timestamp))
		if err != nil {
			return nil, fmt.Errorf("版本 %d 的时间 %q 无效: %w", set.ID, set.Timestamp, err)
		}
		entries = append(entries, versionEntry{set: set, at: at})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if !entries[i].at.Equal(entries[j].at) {
			return entries[i].at.After(entries[j].at)
		}
		return entries[i].set.ID > entries[j].set.ID
	})
	return entries, nil
}

// Apply 执行一次保留清理：删除策略淘汰的版本，以及因此不再被引用的
// filelookup/blockset/block。
//
// 所有索引删除在单个事务中完成；dlist 文件在提交后删除，删除失败只记
// warning（索引行已经删除，残留文件由启动对账作为“多余卷”告警）。
// 重复调用是幂等的：第二次没有可删除的版本时返回空 Report。
func Apply(ctx context.Context, db *index.DB, task config.Task, targetDir string, log *logfile.Logger, now func() time.Time) (Report, error) {
	var report Report
	if ctx == nil {
		return report, errors.New("context 不能为空")
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if db == nil {
		return report, errors.New("保留清理失败：索引数据库不能为空")
	}
	if strings.TrimSpace(task.ID) == "" {
		return report, errors.New("保留清理失败：任务 ID 不能为空")
	}
	if strings.TrimSpace(targetDir) == "" {
		return report, errors.New("保留清理失败：目标目录不能为空")
	}
	if now == nil {
		now = time.Now
	}

	sets, err := db.ListFileSets(ctx)
	if err != nil {
		return report, fmt.Errorf("[%s] 读取版本列表失败: %w", task.ID, err)
	}
	deleteIDs, err := VersionsToDelete(sets, task, now())
	if err != nil {
		return report, fmt.Errorf("[%s] 计算保留策略失败: %w", task.ID, err)
	}
	if len(deleteIDs) == 0 {
		return report, nil
	}

	targets := make(map[int64]struct{}, len(deleteIDs))
	for _, id := range deleteIDs {
		targets[id] = struct{}{}
	}
	victims := make([]index.FileSet, 0, len(deleteIDs))
	for _, set := range sets {
		if _, ok := targets[set.ID]; ok {
			victims = append(victims, set)
		}
	}
	return deleteVersions(ctx, db, task, targetDir, victims, "保留清理", log)
}

// DeleteVersion 删除单个增量版本及其不再被引用的 filelookup/blockset/block，
// 并删除对应 dlist 文件。
//
// 最新版本默认拒绝删除（ErrLatestVersion），因为它仍是默认恢复目标。
// 版本不存在返回 ErrNotFound。删除在单个事务中完成；dlist 文件在提交后
// 删除，失败只记 warning。重复调用返回 ErrNotFound。
func DeleteVersion(ctx context.Context, db *index.DB, task config.Task, targetDir string, versionID int64, log *logfile.Logger, now func() time.Time) (Report, error) {
	var report Report
	if ctx == nil {
		return report, errors.New("context 不能为空")
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if db == nil {
		return report, errors.New("删除版本失败：索引数据库不能为空")
	}
	if strings.TrimSpace(task.ID) == "" {
		return report, errors.New("删除版本失败：任务 ID 不能为空")
	}
	if strings.TrimSpace(targetDir) == "" {
		return report, errors.New("删除版本失败：目标目录不能为空")
	}
	if versionID <= 0 {
		return report, fmt.Errorf("删除版本失败：版本 ID %d 必须大于 0", versionID)
	}
	// now 只为与 Apply 保持相同的调用契约；单版本删除不需要保留策略时间。
	if now == nil {
		now = time.Now
	}

	version, err := db.GetFileSet(ctx, versionID)
	if err != nil {
		if errors.Is(err, index.ErrNotFound) {
			return report, fmt.Errorf("版本 %d: %w", versionID, index.ErrNotFound)
		}
		return report, fmt.Errorf("[%s] 读取版本 %d 失败: %w", task.ID, versionID, err)
	}
	latest, err := db.LatestFileSet(ctx)
	if err != nil && !errors.Is(err, index.ErrNotFound) {
		return report, fmt.Errorf("[%s] 读取最新版本失败: %w", task.ID, err)
	}
	if err == nil && latest.ID == versionID {
		return report, fmt.Errorf("[%s] 版本 %d: %w", task.ID, versionID, ErrLatestVersion)
	}

	return deleteVersions(ctx, db, task, targetDir, []index.FileSet{*version}, "删除版本", log)
}

// deleteVersions 在单个事务中删除 victims 指定的版本，并清理因此不再被
// 引用的数据。label 仅用于日志前缀，不改变删除语义。
//
// 仍被其它版本引用的 filelookup/blockset/block 与 dlist 卷记录一律保留。
func deleteVersions(ctx context.Context, db *index.DB, task config.Task, targetDir string, victims []index.FileSet, label string, log *logfile.Logger) (Report, error) {
	var report Report
	if err := ctx.Err(); err != nil {
		return report, err
	}

	type dlistFile struct {
		name string
	}
	dlistFiles := make([]dlistFile, 0, len(victims))
	deletedVersions := make([]int64, 0, len(victims))

	tx, err := db.Begin(ctx)
	if err != nil {
		return report, fmt.Errorf("[%s] 开始%s事务失败: %w", task.ID, label, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	for _, set := range victims {
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}

		if err := tx.DeleteFileSetEntries(ctx, set.ID); err != nil {
			return Report{}, fmt.Errorf("[%s] 删除版本 %d 的文件条目失败: %w", task.ID, set.ID, err)
		}
		if err := tx.DeleteFileSet(ctx, set.ID); err != nil {
			return Report{}, fmt.Errorf("[%s] 删除版本 %d 失败: %w", task.ID, set.ID, err)
		}
		deletedVersions = append(deletedVersions, set.ID)

		volume, err := tx.GetVolume(ctx, set.VolumeID)
		if err != nil {
			if errors.Is(err, index.ErrNotFound) {
				report.Warnings = append(report.Warnings,
					fmt.Sprintf("版本 %d 的清单卷记录 %d 不存在", set.ID, set.VolumeID))
				continue
			}
			return Report{}, fmt.Errorf("[%s] 读取版本 %d 的清单卷失败: %w", task.ID, set.ID, err)
		}
		if volume.Type != "files" {
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("版本 %d 的清单卷 %s 类型为 %q，期望 files", set.ID, volume.Name, volume.Type))
		}
		refs, err := tx.CountFileSetRefsByVolume(ctx, volume.ID)
		if err != nil {
			return Report{}, fmt.Errorf("[%s] 统计清单卷 %s 的引用失败: %w", task.ID, volume.Name, err)
		}
		if refs > 0 {
			// 仍有其它版本使用同一清单卷，保留记录与文件。
			continue
		}
		if err := tx.DeleteVolume(ctx, volume.ID); err != nil {
			if errors.Is(err, index.ErrNotFound) {
				continue
			}
			return Report{}, fmt.Errorf("[%s] 删除清单卷记录 %s 失败: %w", task.ID, volume.Name, err)
		}
		dlistFiles = append(dlistFiles, dlistFile{name: volume.Name})
	}

	deletedFiles, err := tx.DeleteOrphanFileLookups(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("[%s] 清理孤儿文件记录失败: %w", task.ID, err)
	}
	deletedSets, err := tx.DeleteOrphanBlockSets(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("[%s] 清理孤儿块序列失败: %w", task.ID, err)
	}

	blocks, err := tx.ListUnreferencedBlocks(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("[%s] 查询未引用块失败: %w", task.ID, err)
	}
	var deletedBlocks int64
	for _, block := range blocks {
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}
		if err := tx.InsertDeletedBlockIgnore(ctx, &index.DeletedBlock{
			Hash:     block.Hash,
			Size:     block.Size,
			VolumeID: block.VolumeID,
		}); err != nil {
			return Report{}, fmt.Errorf("[%s] 记录已删除块 %s 失败: %w", task.ID, block.Hash, err)
		}
		if err := tx.DeleteBlock(ctx, block.ID); err != nil {
			if errors.Is(err, index.ErrNotFound) {
				continue
			}
			return Report{}, fmt.Errorf("[%s] 删除未引用块 %s 失败: %w", task.ID, block.Hash, err)
		}
		deletedBlocks++
	}

	if err := tx.Commit(); err != nil {
		return Report{}, fmt.Errorf("[%s] 提交%s事务失败: %w", task.ID, label, err)
	}
	committed = true

	report.DeletedVersions = deletedVersions
	report.DeletedFiles = deletedFiles
	report.DeletedBlocksets = deletedSets
	report.DeletedBlocks = deletedBlocks

	for _, file := range dlistFiles {
		if err := removeDListFile(targetDir, file.name); err != nil {
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("删除清单文件 %s 失败: %v", file.name, err))
		}
	}

	if log != nil {
		log.Info("[%s] %s: 删除 %d 个版本、%d 个文件记录、%d 个块序列、%d 个块",
			task.ID, label, len(report.DeletedVersions), report.DeletedFiles,
			report.DeletedBlocksets, report.DeletedBlocks)
	}
	for _, warning := range report.Warnings {
		if log != nil {
			log.Warn("[%s] %s: %s", task.ID, label, warning)
		}
	}
	return report, nil
}

// removeDListFile 删除目标目录下的清单卷文件。文件不存在视为成功；卷名
// 不是安全的本地文件名时返回错误，避免路径穿越。
func removeDListFile(targetDir, name string) error {
	if name == "" || name == "." || name == ".." || !filepath.IsLocal(name) ||
		filepath.Base(name) != name {
		return fmt.Errorf("卷名 %q 不是安全的文件名", name)
	}
	path := volume.Path(targetDir, name)
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return nil
}
