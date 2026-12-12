// Package compact 回收增量任务数据卷中的浪费空间。
//
// 规格见 docs/DEVELOPMENT.md 第 10.3 节。两条互斥路径：
//   - 常规重写：存在空卷，或总浪费比例 >= 25% 且至少 2 个 dblock 有浪费；
//     逐卷重写所有含浪费（含空卷）的 dblock。
//   - 小卷合并：常规触发不成立且小卷数量达到阈值时，把全部小卷的存活块
//     按当前 dblock_size 重新打包，减少卷数量。
//
// 两条路径共用同一套卷写入与提交流程：读取仍被版本引用的块 -> 写新
// dblock/dindex（临时文件 + 原子改名）-> 单个索引事务插入新卷、更新
// block.volume_id、删除死亡块与旧卷记录 -> 提交 -> 删除旧卷文件。任何一步
// 失败都会删除本次写出的新卷，旧卷在事务提交前保持完整。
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

// 小卷合并阈值：卷内块的原始总大小低于 dblockSize/smallVolumeSizeDivisor，
// 且至少 smallVolumeMinCount 个这样的卷有存活块时才触发。常量放在包级便于
// 测试按当前 dblockSize 构造边界样本。
const (
	smallVolumeSizeDivisor int64 = 10
	smallVolumeMinCount          = 50
)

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
	return runWith(ctx, db, task, targetDir, log, now, nil)
}

// runWith 是 Run 的实现，testHook 只由本包测试通过 runWith 注入，生产入口
// 传 nil。stage 取值："after-write"（新卷已写、事务未开始）、"before-commit"。
func runWith(ctx context.Context, db *index.DB, task config.Task, targetDir string, log *logfile.Logger, now func() time.Time, testHook func(stage, volumeName string) error) (Report, error) {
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
	// compact 写新卷会创建 {target}/tmp；运行结束（含失败/取消）尝试删除空目录。
	defer volume.RemoveEmptyTempDir(targetDir)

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
		testHook:   testHook,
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

	// testHook 由本包测试注入失败点；生产入口 Run 恒为 nil，不常驻包级状态。
	testHook func(stage, volumeName string) error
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
	if len(candidates) > 0 {
		// 常规触发优先；本次 Run 不混用小卷合并路径。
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
	} else {
		small := selectSmallVolumes(stats, r.dblockSize)
		if len(small) < smallVolumeMinCount {
			return nil
		}
		if err := r.mergeSmallVolumes(ctx, small); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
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
// 触发后重写所有含浪费的 dblock（空卷也包含）。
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

// selectSmallVolumes 返回所有满足“小卷”定义且有存活块的 dblock。
// 是否达到触发数量由调用方根据 smallVolumeMinCount 判断。
func selectSmallVolumes(stats []*volumeStat, dblockSize int64) []*volumeStat {
	if dblockSize <= 0 {
		return nil
	}
	limit := dblockSize / smallVolumeSizeDivisor
	small := make([]*volumeStat, 0, smallVolumeMinCount)
	for _, stat := range stats {
		if len(stat.live) > 0 && stat.allSize < limit {
			small = append(small, stat)
		}
	}
	sort.Slice(small, func(i, j int) bool {
		return small[i].vol.ID < small[j].vol.ID
	})
	return small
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

	// 逐块读取旧卷并立即写入新卷：任意时刻只持有单块内容，另加需要写入
	// dindex list/ 的 blocklist 块。高压缩比卷不会整体驻留内存。
	newVols, err := r.rewriteVolumes(ctx, stat, lists)
	if err != nil {
		return err
	}

	// 全部块已读完，释放旧卷句柄，保证 Windows 上后续删除旧卷文件不会
	// 因文件仍被打开而失败。
	if err := r.reader.Evict(stat.vol.Name); err != nil {
		r.warn("关闭旧数据卷 %s 失败: %v", stat.vol.Name, err)
	}
	committed := false
	defer func() {
		if !committed {
			r.removeVolumeFiles(newVols)
		}
	}()

	if hook := r.testHook; hook != nil {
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

	// 事务已提交，旧卷不再被引用；先按磁盘实际大小统计，再删除文件。
	var dindexBytes int64
	for _, iv := range oldIndexes {
		dindexBytes += r.volumeFileSize(iv.Name, iv.Size)
	}
	r.removeOldFiles(stat, oldIndexes)

	if len(stat.live) > 0 {
		r.report.RewrittenVolumes++
	}
	r.report.MovedBlocks += int64(len(stat.live))
	r.report.DeletedVolumes += 1 + len(oldIndexes)
	r.report.DeletedVolumeBytes += stat.fileSize + dindexBytes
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

// rewriteSource 是一个旧 dblock 中待迁移的存活块。
type rewriteSource struct {
	volumeName string
	live       []index.Block
}

// rewriteVolumes 重写单个旧 dblock；保留常规 compact 的入口。
func (r *runner) rewriteVolumes(ctx context.Context, stat *volumeStat, lists map[string][]byte) ([]newVolume, error) {
	return r.rewriteBlocks(ctx, []rewriteSource{{volumeName: stat.vol.Name, live: stat.live}}, lists)
}

// rewriteBlocks 按 sources 的顺序逐块读取旧卷并写入一个或多个新 dblock，
// 同时为每个新卷写 dindex。内存中只保留当前块与当前 dblock 需要的
// blocklist 内容；正是这一步让小卷合并与普通重写共用同一套封卷逻辑。
func (r *runner) rewriteBlocks(ctx context.Context, sources []rewriteSource, lists map[string][]byte) ([]newVolume, error) {
	out := make([]newVolume, 0, 1)
	total := 0
	for _, source := range sources {
		total += len(source.live)
	}
	if total == 0 {
		return out, nil
	}

	var writer *volume.BlockWriter
	// listItems 只保存当前新卷内 blocklist 块的内容，封卷后立即释放。
	var listItems map[string][]byte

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
		listItems = make(map[string][]byte)
		return nil
	}
	seal := func() error {
		w := writer
		if w == nil {
			return nil
		}
		writer = nil
		items := listItems
		listItems = nil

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
		indexVol, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
			TargetDir:   r.targetDir,
			TaskID:      r.task.ID,
			Blocksize:   r.blocksize,
			SourceOS:    fsutil.OSName(),
			Now:         r.now,
			BlockVolume: *sealed,
			Blocks:      refs,
			ListItems:   items,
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
	for _, source := range sources {
		for _, block := range source.live {
			if err := ctx.Err(); err != nil {
				if writer != nil {
					_ = writer.Abort()
				}
				r.removeVolumeFiles(out)
				return nil, err
			}
			data, err := r.reader.ReadBlock(source.volumeName, block.Hash)
			if err != nil {
				if writer != nil {
					_ = writer.Abort()
				}
				r.removeVolumeFiles(out)
				return nil, fmt.Errorf("[%s] 读取数据卷 %s 的块 %s 失败: %w",
					r.task.ID, source.volumeName, block.Hash, err)
			}
			if block.Size > 0 && int64(len(data)) != block.Size {
				if writer != nil {
					_ = writer.Abort()
				}
				r.removeVolumeFiles(out)
				return nil, fmt.Errorf("[%s] 数据卷 %s 的块 %s 大小 %d 与索引记录 %d 不一致",
					r.task.ID, source.volumeName, block.Hash, len(data), block.Size)
			}
			if err := writer.Add(block.Hash, data); err != nil {
				_ = writer.Abort()
				r.removeVolumeFiles(out)
				return nil, fmt.Errorf("[%s] 写入新数据卷失败: %w", r.task.ID, err)
			}
			if _, isList := r.blocklistHashes[block.Hash]; isList {
				// 优先使用旧 dindex 中的原始内容；旧 dindex 缺失/损坏时
				// 回退到数据卷中的块内容（两者哈希相同）。
				if oldData, ok := lists[block.Hash]; ok {
					listItems[block.Hash] = oldData
				} else {
					listItems[block.Hash] = append([]byte(nil), data...)
				}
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

	// 与合并路径一致：先在循环里收集块→新卷映射，循环结束后一次性批量迁移。
	// 批量 DAO 与逐条 UpdateBlockVolume 语义相同（块不存在同样返回 ErrNotFound），
	// 整个事务仍保证原子性。
	updates := make([]index.BlockVolumeUpdate, 0, len(stat.live))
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
			updates = append(updates, index.BlockVolumeUpdate{BlockID: id, VolumeID: blockVol.ID})
		}
		if err := tx.InsertIndexBlockLink(ctx, indexVol.ID, blockVol.ID); err != nil {
			return err
		}
	}
	if err := tx.UpdateBlockVolumes(ctx, updates); err != nil {
		return fmt.Errorf("[%s] 批量迁移块归属失败: %w", r.task.ID, err)
	}

	// 死亡块随旧卷一起消失，不需要写入 deletedblock。批量删除会忽略不存在的
	// ID，等价于逐条 DeleteBlock 时容忍 ErrNotFound；仍被引用的块整批失败回滚。
	if len(stat.dead) > 0 {
		ids := make([]int64, 0, len(stat.dead))
		for _, block := range stat.dead {
			ids = append(ids, block.ID)
		}
		if _, err := tx.DeleteBlocksByIDs(ctx, ids); err != nil {
			return fmt.Errorf("[%s] 删除数据卷 %s 的死亡块失败: %w",
				r.task.ID, stat.vol.Name, err)
		}
	}

	for _, iv := range oldIndexes {
		if _, err := tx.DeleteIndexBlockLinksByVolume(ctx, iv.ID); err != nil {
			return err
		}
		if err := tx.DeleteVolume(ctx, iv.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
			return fmt.Errorf("[%s] 删除旧索引卷记录 %s 失败: %w", r.task.ID, iv.Name, err)
		}
		// deletedblock.volume_id 存的是数据卷 ID，不存在指向索引卷的记录。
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

	if hook := r.testHook; hook != nil {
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

// mergeSmallVolumes 把一组小卷的全部存活块重新打包成按当前 dblockSize
// 封卷的新 dblock/dindex，然后在单个事务里切换索引映射并删除旧卷。
// 失败或取消时只清理本次新卷，旧卷及其索引记录不变。
func (r *runner) mergeSmallVolumes(ctx context.Context, stats []*volumeStat) error {
	if len(stats) < smallVolumeMinCount {
		return nil
	}

	// 参与合并的卷名全部先校验，避免把路径穿越名带进读/删流程。
	for _, stat := range stats {
		if _, err := r.volumePath(stat.vol.Name); err != nil {
			return err
		}
	}

	oldIndexes, lists, err := r.loadMergeIndexes(ctx, stats)
	if err != nil {
		return err
	}
	sources := make([]rewriteSource, 0, len(stats))
	moved := make([]index.Block, 0)
	var dead []index.Block
	for _, stat := range stats {
		sources = append(sources, rewriteSource{volumeName: stat.vol.Name, live: stat.live})
		moved = append(moved, stat.live...)
		dead = append(dead, stat.dead...)
	}

	newVols, err := r.rewriteBlocks(ctx, sources, lists)
	if err != nil {
		return err
	}
	// 必须在删除旧文件前释放读句柄，Windows 上否则会因文件被占用而删不掉。
	for _, stat := range stats {
		if err := r.reader.Evict(stat.vol.Name); err != nil {
			r.warn("关闭旧数据卷 %s 失败: %v", stat.vol.Name, err)
		}
	}
	committed := false
	defer func() {
		if !committed {
			r.removeVolumeFiles(newVols)
		}
	}()

	if hook := r.testHook; hook != nil {
		if err := hook("after-write", stats[0].vol.Name); err != nil {
			return fmt.Errorf("[%s] compact 测试钩子失败: %w", r.task.ID, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.commitMerge(ctx, stats, oldIndexes, newVols, moved, dead); err != nil {
		return err
	}
	committed = true

	// 事务已提交，先按磁盘实际大小统计，再删除旧卷文件。
	var deletedBytes, newBytes int64
	deletedCount := 0
	for _, stat := range stats {
		deletedBytes += stat.fileSize
		deletedCount++
		for _, iv := range oldIndexes[stat.vol.ID] {
			deletedBytes += r.volumeFileSize(iv.Name, iv.Size)
			deletedCount++
		}
	}
	for _, nv := range newVols {
		newBytes += nv.blockVol.Size + nv.indexVol.Size
	}
	for _, stat := range stats {
		r.removeOldFiles(stat, oldIndexes[stat.vol.ID])
	}

	r.report.RewrittenVolumes += len(stats)
	r.report.MovedBlocks += int64(len(moved))
	r.report.DeletedVolumes += deletedCount
	r.report.DeletedVolumeBytes += deletedBytes
	r.report.NewVolumeBytes += newBytes
	r.report.ReclaimedBytes = r.report.DeletedVolumeBytes - r.report.NewVolumeBytes
	r.logInfo("compact: 合并 %d 个小卷为 %d 个新卷，迁移 %d 个块，删除旧卷 %d 个",
		len(stats), len(newVols), len(moved), deletedCount)
	return nil
}

// loadMergeIndexes 读取所有待合并小卷的 dindex 关联与 list/<hash> 内容。
// 索引卷映射不一致时返回错误，避免删除并不覆盖该 dblock 的索引卷。
func (r *runner) loadMergeIndexes(ctx context.Context, stats []*volumeStat) (map[int64][]index.RemoteVolume, map[string][]byte, error) {
	perVolume := make(map[int64][]index.RemoteVolume, len(stats))
	lists := make(map[string][]byte)
	for _, stat := range stats {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		indexes, volumeLists, err := r.loadOldIndexes(ctx, stat.vol)
		if err != nil {
			return nil, nil, err
		}
		for _, iv := range indexes {
			if iv.Type != "index" {
				return nil, nil, fmt.Errorf("[%s] 卷 %s 关联的卷 %s 类型为 %q，期望 index",
					r.task.ID, stat.vol.Name, iv.Name, iv.Type)
			}
		}
		perVolume[stat.vol.ID] = indexes
		for hash, data := range volumeLists {
			if _, exists := lists[hash]; !exists {
				lists[hash] = data
			}
		}
	}
	return perVolume, lists, nil
}

// commitMerge 在单个事务中登记新卷、批量迁移全部存活块，并删除旧卷记录。
func (r *runner) commitMerge(ctx context.Context, stats []*volumeStat, oldIndexes map[int64][]index.RemoteVolume,
	newVols []newVolume, moved []index.Block, dead []index.Block) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("[%s] 开始小卷合并事务失败: %w", r.task.ID, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	blockIDs := make(map[blockKey]int64, len(moved))
	for _, block := range moved {
		blockIDs[blockKey{hash: block.Hash, size: block.Size}] = block.ID
	}
	updates := make([]index.BlockVolumeUpdate, 0, len(moved))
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
			updates = append(updates, index.BlockVolumeUpdate{BlockID: id, VolumeID: blockVol.ID})
		}
		if err := tx.InsertIndexBlockLink(ctx, indexVol.ID, blockVol.ID); err != nil {
			return err
		}
	}
	if err := tx.UpdateBlockVolumes(ctx, updates); err != nil {
		return fmt.Errorf("[%s] 批量迁移块归属失败: %w", r.task.ID, err)
	}

	// 死亡块随旧卷一起消失；仍被版本引用的块只改 volume_id，ID 保持不变。
	for _, block := range dead {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := tx.DeleteBlock(ctx, block.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
			return fmt.Errorf("[%s] 删除旧卷 %d 的死亡块 %s 失败: %w",
				r.task.ID, block.VolumeID, block.Hash, err)
		}
	}
	for _, stat := range stats {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, iv := range oldIndexes[stat.vol.ID] {
			if _, err := tx.DeleteIndexBlockLinksByVolume(ctx, iv.ID); err != nil {
				return err
			}
			if err := tx.DeleteVolume(ctx, iv.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
				return fmt.Errorf("[%s] 删除旧索引卷记录 %s 失败: %w", r.task.ID, iv.Name, err)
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
	}

	if hook := r.testHook; hook != nil {
		if err := hook("before-commit", stats[0].vol.Name); err != nil {
			return fmt.Errorf("[%s] compact 测试钩子失败: %w", r.task.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("[%s] 提交小卷合并事务失败: %w", r.task.ID, err)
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

// volumeFileSize 返回卷文件的实际大小；文件不可访问时回退到索引记录值。
func (r *runner) volumeFileSize(name string, fallback int64) int64 {
	path, err := r.volumePath(name)
	if err != nil {
		return fallback
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fallback
	}
	return info.Size()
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
