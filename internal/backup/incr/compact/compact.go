// Package compact 回收增量任务数据卷中的浪费空间。
//
// 规格见 docs/DEVELOPMENT.md 第 10.3 节。v1 的取舍：
//   - 实现“存在空卷”和“总浪费比例 >= 25% 且至少 2 个 dblock 有浪费”两个
//     触发条件；满足任一后重写所有含浪费（含空卷）的 dblock。
//   - 不实现“小卷合并”触发：按单卷重写并不会减少小卷数量，收益有限，
//     留待后续版本。
//
// 重写一个 dblock 的步骤：读取仍被版本引用的块 -> 写新 dblock/dindex
// （临时文件 + 原子改名）-> 单个索引事务插入新卷、更新 block.volume_id、
// 删除死亡块与旧卷记录 -> 提交 -> 删除旧卷文件。任何一步失败都会删除
// 本次写出的新卷，旧卷在事务提交前保持完整。
package compact

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/logfile"
)

// 与 tasks 表默认值一致的兜底常量。
const (
	defaultBlocksize  int64 = 1 << 20  // 1 MiB
	defaultDblockSize int64 = 50 << 20 // 50 MiB
)

// wasteThreshold 是总浪费比例触发阈值（25%）。
const wasteThreshold = 0.25

// compactTestHook 仅本包测试用于注入失败；生产代码始终为 nil。
// stage 取值："after-write"（新卷已写、事务未开始）、"before-commit"。
var compactTestHook func(stage, volumeName string) error

// Report 汇总一次 compact 的结果。
//
// 计数口径：
//   - RewrittenVolumes：实际重写了存活块的旧 dblock 数（空卷只删除，不计入）；
//   - DeletedVolumes：删除的旧卷文件数（dblock + 覆盖它的 dindex）；
//   - DeletedVolumeBytes：这些旧卷的字节数（索引库记录或磁盘大小）；
//   - NewVolumeBytes：新 dblock + 新 dindex 的字节数；
//   - ReclaimedBytes = DeletedVolumeBytes - NewVolumeBytes（压缩后大小，
//     小块场景可能为负）；
//   - MovedBlocks：迁移到新卷的存活块行数。
type Report struct {
	RewrittenVolumes   int
	DeletedVolumes     int
	DeletedVolumeBytes int64
	NewVolumeBytes     int64
	ReclaimedBytes     int64
	MovedBlocks        int64
	Warnings           []string
}

// Run 对增量任务执行一次 compact。
//
// db 为空、任务 ID 为空、目标目录为空或块大小非法时返回错误。单个卷
// 重写失败时清理本次新卷并返回错误（之前已完成的卷保持已替换状态）。
// ctx 取消时返回 ctx.Err() 与已完成部分的 Report。
func Run(ctx context.Context, db *index.DB, task config.Task, targetDir string, log *logfile.Logger, now func() time.Time) (Report, error) {
	var report Report
	if ctx == nil {
		return report, errors.New("context 不能为空")
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if db == nil {
		return report, errors.New("compact 失败：索引数据库不能为空")
	}
	if strings.TrimSpace(task.ID) == "" {
		return report, errors.New("compact 失败：任务 ID 不能为空")
	}
	if strings.TrimSpace(targetDir) == "" {
		return report, errors.New("compact 失败：目标目录不能为空")
	}

	// 整个 compact run 共用一个块读取器，避免每个存活块都重新打开旧 dblock。
	reader, err := volume.NewBlockReader(targetDir)
	if err != nil {
		return report, fmt.Errorf("compact 失败：%w", err)
	}
	defer func() { _ = reader.Close() }()

	blocksize := task.Blocksize
	if blocksize <= 0 {
		blocksize = defaultBlocksize
	}
	dblockSize := task.DblockSize
	if dblockSize <= 0 {
		dblockSize = defaultDblockSize
	}
	if now == nil {
		now = time.Now
	}

	r := &runner{
		db:         db,
		task:       task,
		targetDir:  targetDir,
		log:        log,
		now:        now,
		blocksize:  blocksize,
		dblockSize: dblockSize,
		createdAt:  now().UTC().Format(time.RFC3339),
		report:     &report,
		reader:     reader,
	}
	err = r.run(ctx)
	return report, err
}

// runner 保存一次 compact 的配置与统计。
type runner struct {
	db        *index.DB
	task      config.Task
	targetDir string
	log       *logfile.Logger
	now       func() time.Time

	blocksize  int64
	dblockSize int64
	createdAt  string
	report     *Report
	reader     *volume.BlockReader

	// blocklistHashes 是全部 blocklisthash.hash，用于判断新 dindex 需要
	// 写哪些 list/<hash> 条目。
	blocklistHashes map[string]struct{}
}

// blockKey 是块在 block 表中的唯一键 (hash, size)。
type blockKey struct {
	hash string
	size int64
}

// volumeStat 是一个旧 dblock 的规划信息。
type volumeStat struct {
	vol      index.RemoteVolume
	all      []index.Block
	live     []index.Block
	dead     []index.Block
	liveSize int64
	allSize  int64
	fileSize int64
}

// wasted 返回卷内不再被引用的原始字节数。
func (v *volumeStat) wasted() int64 { return v.allSize - v.liveSize }

// newVolume 是一个已经写到磁盘、等待索引事务登记的新卷对。
type newVolume struct {
	blockVol *volume.SealedVolume
	indexVol *volume.SealedVolume
	refs     []core.BlockRef
}

// run 执行规划、重写与清理。
func (r *runner) run(ctx context.Context) error {
	volumes, err := r.db.ListVolumes(ctx, "blocks")
	if err != nil {
		return fmt.Errorf("[%s] 读取数据卷列表失败: %w", r.task.ID, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(volumes) == 0 {
		return nil
	}

	stats, err := r.plan(ctx, volumes)
	if err != nil {
		return err
	}
	candidates := selectCandidates(stats)
	if len(candidates) == 0 {
		return nil
	}

	for _, stat := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.compactVolume(ctx, stat); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		r.report.ReclaimedBytes = r.report.DeletedVolumeBytes - r.report.NewVolumeBytes
	}

	r.logInfo("compact 完成: 重写 %d 个卷、删除 %d 个旧卷、迁移 %d 个块、回收 %d 字节",
		r.report.RewrittenVolumes, r.report.DeletedVolumes,
		r.report.MovedBlocks, r.report.ReclaimedBytes)
	return nil
}

// plan 读取块引用状态并为每个 dblock 计算存活/死亡块。
func (r *runner) plan(ctx context.Context, volumes []index.RemoteVolume) ([]*volumeStat, error) {
	allBlocks, err := r.db.ListAllBlocks(ctx)
	if err != nil {
		return nil, fmt.Errorf("[%s] 读取块列表失败: %w", r.task.ID, err)
	}
	referencedIDs, err := r.db.ListReferencedBlockIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("[%s] 读取块引用失败: %w", r.task.ID, err)
	}
	blocklistHashes, err := r.db.ListAllBlockListHashes(ctx)
	if err != nil {
		return nil, fmt.Errorf("[%s] 读取 blocklist 哈希失败: %w", r.task.ID, err)
	}

	referenced := make(map[int64]struct{}, len(referencedIDs))
	for _, id := range referencedIDs {
		referenced[id] = struct{}{}
	}
	lists := make(map[string]struct{}, len(blocklistHashes))
	for _, h := range blocklistHashes {
		lists[h.Hash] = struct{}{}
	}
	r.blocklistHashes = lists

	byVolume := make(map[int64][]index.Block, len(volumes))
	for _, block := range allBlocks {
		byVolume[block.VolumeID] = append(byVolume[block.VolumeID], block)
	}

	stats := make([]*volumeStat, 0, len(volumes))
	for _, vol := range volumes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stat := &volumeStat{vol: vol, all: byVolume[vol.ID]}
		if stat.all == nil {
			stat.all = []index.Block{}
		}
		stat.fileSize = vol.Size
		if path, err := r.volumePath(vol.Name); err == nil {
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				stat.fileSize = info.Size()
			}
		}
		for _, block := range stat.all {
			stat.allSize += block.Size
			_, byID := referenced[block.ID]
			_, byHash := lists[block.Hash]
			if byID || byHash {
				stat.live = append(stat.live, block)
				stat.liveSize += block.Size
			} else {
				stat.dead = append(stat.dead, block)
			}
		}
		stats = append(stats, stat)
	}
	return stats, nil
}

// selectCandidates 按第 10.3 节的触发条件选择要重写的卷。
//
// 触发条件（任一）：
//  1. 至少一个 dblock 的存活块数为 0；
//  2. 总浪费比例 >= 25% 且至少 2 个 dblock 有浪费。
//
// 触发后重写所有含浪费的 dblock（空卷也包含）。未实现小卷合并触发。
func selectCandidates(stats []*volumeStat) []*volumeStat {
	var (
		totalAll, totalWaste   int64
		wasteCount, emptyCount int
	)
	for _, stat := range stats {
		totalAll += stat.allSize
		waste := stat.wasted()
		if waste > 0 {
			totalWaste += waste
			wasteCount++
		}
		if len(stat.live) == 0 {
			emptyCount++
		}
	}

	trigger := emptyCount > 0
	if !trigger && totalAll > 0 && wasteCount >= 2 {
		trigger = float64(totalWaste)/float64(totalAll) >= wasteThreshold
	}
	if !trigger {
		return nil
	}

	candidates := make([]*volumeStat, 0, wasteCount+emptyCount)
	for _, stat := range stats {
		// 空卷即使没有 block 行（wasted=0）也要删除；含浪费的卷一并重写。
		if stat.wasted() <= 0 && len(stat.live) != 0 {
			continue
		}
		candidates = append(candidates, stat)
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].vol.ID < candidates[j].vol.ID
	})
	return candidates
}

// compactVolume 重写一个旧 dblock。失败时保证旧卷与索引记录不被修改，
// 并删除本次写出的新卷。
func (r *runner) compactVolume(ctx context.Context, stat *volumeStat) error {
	// 卷名先校验（拒绝路径穿越/非文件名），实际读取复用 run 级块读取器。
	if _, err := r.volumePath(stat.vol.Name); err != nil {
		return err
	}

	oldIndexes, lists, err := r.loadOldIndexes(ctx, stat.vol)
	if err != nil {
		return err
	}
	for _, iv := range oldIndexes {
		if iv.Type != "index" {
			return fmt.Errorf("[%s] 卷 %s 关联的卷 %s 类型为 %q，期望 index",
				r.task.ID, stat.vol.Name, iv.Name, iv.Type)
		}
	}

	contents := make(map[blockKey][]byte, len(stat.live))
	for _, block := range stat.live {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := r.reader.ReadBlock(stat.vol.Name, block.Hash)
		if err != nil {
			return fmt.Errorf("[%s] 读取数据卷 %s 的块 %s 失败: %w",
				r.task.ID, stat.vol.Name, block.Hash, err)
		}
		if block.Size > 0 && int64(len(data)) != block.Size {
			return fmt.Errorf("[%s] 数据卷 %s 的块 %s 大小 %d 与索引记录 %d 不一致",
				r.task.ID, stat.vol.Name, block.Hash, len(data), block.Size)
		}
		contents[blockKey{hash: block.Hash, size: block.Size}] = data
	}

	// 块已全部读入内存；释放旧卷句柄，保证 Windows 上后续删除旧卷文件不会
	// 因文件仍被打开而失败。
	if err := r.reader.Evict(stat.vol.Name); err != nil {
		r.warn("关闭旧数据卷 %s 失败: %v", stat.vol.Name, err)
	}

	newVols, err := r.writeNewVolumes(ctx, stat, contents, lists)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			r.removeVolumeFiles(newVols)
		}
	}()

	if hook := compactTestHook; hook != nil {
		if err := hook("after-write", stat.vol.Name); err != nil {
			return fmt.Errorf("[%s] compact 测试钩子失败: %w", r.task.ID, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := r.commitReplacement(ctx, stat, oldIndexes, newVols); err != nil {
		return err
	}
	committed = true

	// 事务已提交，旧卷不再被引用；删除文件失败只记 warning。
	r.removeOldFiles(stat, oldIndexes)

	if len(stat.live) > 0 {
		r.report.RewrittenVolumes++
	}
	r.report.MovedBlocks += int64(len(stat.live))
	r.report.DeletedVolumes += 1 + len(oldIndexes)
	r.report.DeletedVolumeBytes += stat.fileSize
	for _, iv := range oldIndexes {
		r.report.DeletedVolumeBytes += iv.Size
	}
	for _, nv := range newVols {
		r.report.NewVolumeBytes += nv.blockVol.Size + nv.indexVol.Size
	}

	r.logInfo("compact: 卷 %s 重写 %d 个块，删除旧卷 %d 个",
		stat.vol.Name, len(stat.live), 1+len(oldIndexes))
	return nil
}

// loadOldIndexes 返回覆盖该 dblock 的 dindex 记录与旧 dindex 中的
// list/<hash> 内容。dindex 文件缺失/损坏只记 warning，块内容仍可从
// dblock 读取；卷映射与关联不一致时返回错误，避免误删其它卷的索引。
func (r *runner) loadOldIndexes(ctx context.Context, blockVol index.RemoteVolume) ([]index.RemoteVolume, map[string][]byte, error) {
	links, err := r.db.ListIndexBlockLinksByBlockVolume(ctx, blockVol.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("[%s] 读取数据卷 %s 的索引关联失败: %w", r.task.ID, blockVol.Name, err)
	}

	indexes := make([]index.RemoteVolume, 0, len(links))
	lists := make(map[string][]byte)
	for _, link := range links {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		iv, err := r.db.GetVolume(ctx, link.IndexVolumeID)
		if err != nil {
			return nil, nil, fmt.Errorf("[%s] 读取索引卷 %d 失败: %w", r.task.ID, link.IndexVolumeID, err)
		}
		path, err := r.volumePath(iv.Name)
		if err != nil {
			return nil, nil, err
		}
		dindex, readErr := volume.ReadIndexVolume(path)
		if readErr != nil {
			r.warn("索引卷 %s 不可读，改用数据卷中的块内容重建 list 条目: %v", iv.Name, readErr)
			indexes = append(indexes, *iv)
			continue
		}
		if dindex.Volume.Volume != blockVol.Name {
			return nil, nil, fmt.Errorf("[%s] 索引卷 %s 映射的数据卷为 %s，与关联记录 %s 不一致",
				r.task.ID, iv.Name, dindex.Volume.Volume, blockVol.Name)
		}
		for hash, data := range dindex.Lists {
			if _, exists := lists[hash]; !exists {
				lists[hash] = data
			}
		}
		indexes = append(indexes, *iv)
	}
	return indexes, lists, nil
}

// writeNewVolumes 把存活块写入一个或多个新 dblock，并为每个新 dblock
// 写 dindex。返回的新卷尚未登记到索引库。
func (r *runner) writeNewVolumes(ctx context.Context, stat *volumeStat, contents map[blockKey][]byte, lists map[string][]byte) ([]newVolume, error) {
	out := make([]newVolume, 0, 1)
	if len(stat.live) == 0 {
		return out, nil
	}

	var writer *volume.BlockWriter
	start := func() error {
		w, err := volume.NewBlockWriter(volume.BlockWriterOptions{
			TargetDir:  r.targetDir,
			TaskID:     r.task.ID,
			Blocksize:  r.blocksize,
			DblockSize: r.dblockSize,
			SourceOS:   fsutil.OSName(),
			Now:        r.now,
		})
		if err != nil {
			return fmt.Errorf("[%s] 创建新数据卷失败: %w", r.task.ID, err)
		}
		writer = w
		return nil
	}
	seal := func() error {
		w := writer
		if w == nil {
			return nil
		}
		writer = nil

		sealed, err := w.Seal()
		if err != nil {
			_ = w.Abort()
			// finalize 可能在原子改名成功后因目录 sync 失败返回
			// vol+err，此时正式文件已经存在，必须一并清理。
			if sealed != nil {
				r.removeVolumeFile(sealed.Path)
			}
			if errors.Is(err, volume.ErrNoBlocks) {
				return nil
			}
			return fmt.Errorf("[%s] 封存新数据卷失败: %w", r.task.ID, err)
		}

		refs := w.Blocks()
		listItems := make(map[string][]byte)
		for _, ref := range refs {
			key := blockKey{hash: ref.Hash, size: ref.Size}
			data, ok := contents[key]
			if !ok {
				r.removeVolumeFile(sealed.Path)
				return fmt.Errorf("[%s] 内部错误：新数据卷缺少块 %s 的内容", r.task.ID, ref.Hash)
			}
			if _, isList := r.blocklistHashes[ref.Hash]; !isList {
				continue
			}
			// 优先使用旧 dindex 中的原始内容；旧 dindex 缺失/损坏时
			// 回退到数据卷中的块内容（两者哈希相同）。
			if oldData, ok := lists[ref.Hash]; ok {
				listItems[ref.Hash] = oldData
			} else {
				listItems[ref.Hash] = data
			}
		}

		indexVol, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
			TargetDir:   r.targetDir,
			TaskID:      r.task.ID,
			Blocksize:   r.blocksize,
			SourceOS:    fsutil.OSName(),
			Now:         r.now,
			BlockVolume: *sealed,
			Blocks:      refs,
			ListItems:   listItems,
		})
		if err != nil {
			if indexVol != nil {
				r.removeVolumeFile(indexVol.Path)
			}
			r.removeVolumeFile(sealed.Path)
			return fmt.Errorf("[%s] 写新索引卷失败: %w", r.task.ID, err)
		}
		out = append(out, newVolume{blockVol: sealed, indexVol: indexVol, refs: refs})
		return nil
	}

	if err := start(); err != nil {
		return nil, err
	}
	for _, block := range stat.live {
		if err := ctx.Err(); err != nil {
			_ = writer.Abort()
			r.removeVolumeFiles(out)
			return nil, err
		}
		data := contents[blockKey{hash: block.Hash, size: block.Size}]
		if err := writer.Add(block.Hash, data); err != nil {
			_ = writer.Abort()
			r.removeVolumeFiles(out)
			return nil, fmt.Errorf("[%s] 写入新数据卷失败: %w", r.task.ID, err)
		}
		if writer.ShouldSeal() {
			if err := seal(); err != nil {
				r.removeVolumeFiles(out)
				return nil, err
			}
			if err := start(); err != nil {
				r.removeVolumeFiles(out)
				return nil, err
			}
		}
	}
	if err := seal(); err != nil {
		r.removeVolumeFiles(out)
		return nil, err
	}
	return out, nil
}

// commitReplacement 在单个事务中登记新卷、迁移块并删除旧卷记录。
func (r *runner) commitReplacement(ctx context.Context, stat *volumeStat, oldIndexes []index.RemoteVolume, newVols []newVolume) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("[%s] 开始 compact 事务失败: %w", r.task.ID, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	blockIDs := make(map[blockKey]int64, len(stat.live))
	for _, block := range stat.live {
		blockIDs[blockKey{hash: block.Hash, size: block.Size}] = block.ID
	}

	for _, nv := range newVols {
		blockVol := &index.RemoteVolume{
			Name:      nv.blockVol.Name,
			Type:      "blocks",
			Size:      nv.blockVol.Size,
			Hash:      nv.blockVol.Hash,
			State:     "uploaded",
			CreatedAt: r.createdAt,
		}
		if err := tx.InsertVolume(ctx, blockVol); err != nil {
			return err
		}
		indexVol := &index.RemoteVolume{
			Name:      nv.indexVol.Name,
			Type:      "index",
			Size:      nv.indexVol.Size,
			Hash:      nv.indexVol.Hash,
			State:     "uploaded",
			CreatedAt: r.createdAt,
		}
		if err := tx.InsertVolume(ctx, indexVol); err != nil {
			return err
		}

		for _, ref := range nv.refs {
			id, ok := blockIDs[blockKey{hash: ref.Hash, size: ref.Size}]
			if !ok {
				return fmt.Errorf("[%s] 内部错误：新数据卷中的块 %s 没有对应的索引记录",
					r.task.ID, ref.Hash)
			}
			if err := tx.UpdateBlockVolume(ctx, id, blockVol.ID); err != nil {
				return err
			}
		}
		if err := tx.InsertIndexBlockLink(ctx, indexVol.ID, blockVol.ID); err != nil {
			return err
		}
	}

	// 死亡块随旧卷一起消失，不需要写入 deletedblock。
	for _, block := range stat.dead {
		if err := tx.DeleteBlock(ctx, block.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
			return fmt.Errorf("[%s] 删除数据卷 %s 的死亡块 %s 失败: %w",
				r.task.ID, stat.vol.Name, block.Hash, err)
		}
	}

	for _, iv := range oldIndexes {
		if _, err := tx.DeleteIndexBlockLinksByVolume(ctx, iv.ID); err != nil {
			return err
		}
		if err := tx.DeleteVolume(ctx, iv.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
			return fmt.Errorf("[%s] 删除旧索引卷记录 %s 失败: %w", r.task.ID, iv.Name, err)
		}
		if _, err := tx.DeleteDeletedBlocksByVolume(ctx, iv.ID); err != nil {
			return err
		}
	}
	if _, err := tx.DeleteIndexBlockLinksByVolume(ctx, stat.vol.ID); err != nil {
		return err
	}
	if err := tx.DeleteVolume(ctx, stat.vol.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
		return fmt.Errorf("[%s] 删除旧数据卷记录 %s 失败: %w", r.task.ID, stat.vol.Name, err)
	}
	if _, err := tx.DeleteDeletedBlocksByVolume(ctx, stat.vol.ID); err != nil {
		return err
	}

	if hook := compactTestHook; hook != nil {
		if err := hook("before-commit", stat.vol.Name); err != nil {
			return fmt.Errorf("[%s] compact 测试钩子失败: %w", r.task.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("[%s] 提交 compact 事务失败: %w", r.task.ID, err)
	}
	committed = true
	return nil
}

// removeOldFiles 删除旧 dblock 与 dindex 文件。失败只记 warning。
func (r *runner) removeOldFiles(stat *volumeStat, oldIndexes []index.RemoteVolume) {
	if path, err := r.volumePath(stat.vol.Name); err == nil {
		r.removeVolumeFileLogged(path)
	} else {
		r.warn("旧数据卷 %q 的卷名不安全，跳过文件删除: %v", stat.vol.Name, err)
	}
	for _, iv := range oldIndexes {
		if path, err := r.volumePath(iv.Name); err == nil {
			r.removeVolumeFileLogged(path)
		} else {
			r.warn("旧索引卷 %q 的卷名不安全，跳过文件删除: %v", iv.Name, err)
		}
	}
}

// removeVolumeFiles 删除尚未登记的本次新卷文件（失败回滚路径）。
func (r *runner) removeVolumeFiles(vols []newVolume) {
	for _, nv := range vols {
		r.removeVolumeFile(nv.blockVol.Path)
		r.removeVolumeFile(nv.indexVol.Path)
	}
}

// removeVolumeFile 删除文件；不存在视为成功，其它错误记 warning。
func (r *runner) removeVolumeFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		r.warn("删除卷文件失败 %s: %v", path, err)
	}
}

// removeVolumeFileLogged 删除文件并写 Info 日志。
func (r *runner) removeVolumeFileLogged(path string) {
	if err := os.Remove(path); err != nil {
		if !os.IsNotExist(err) {
			r.warn("删除旧卷文件失败 %s: %v", path, err)
		}
		return
	}
	r.logInfo("compact: 删除旧卷文件 %s", path)
}

// volumePath 把卷名转换为新布局下的正式路径，并拒绝路径穿越/非文件名。
func (r *runner) volumePath(name string) (string, error) {
	if name == "" || name == "." || name == ".." || !filepath.IsLocal(name) ||
		filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("卷名 %q 不是安全的文件名", name)
	}
	return volume.Path(r.targetDir, name), nil
}

// logInfo 写 Info 日志（含任务 ID）。
func (r *runner) logInfo(format string, args ...any) {
	if r.log == nil {
		return
	}
	r.log.Info("[%s] %s", r.task.ID, fmt.Sprintf(format, args...))
}

// warn 记录非致命问题：加入 Report.Warnings 并写 WARN 日志。
func (r *runner) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.report.Warnings = append(r.report.Warnings, msg)
	if r.log != nil {
		r.log.Warn("[%s] %s", r.task.ID, msg)
	}
}
