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

	"autobackup/internal/backup/incr/chunk"
	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/scan"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

type writtenVolume struct {
	blocks volume.SealedVolume
	index  volume.SealedVolume
	keys   []blockKey
}

// repairVolumePlan 是一个坏 dblock 的补块计划。多个卷的缺失块会合并成
// 一次源目录扫描，再按卷分发恢复结果。
type repairVolumePlan struct {
	bv     *blockVolumeState
	wanted map[blockKey]index.Block
}

// repairBlocks 尝试从源目录恢复坏 dblock 中缺失的块，并把可恢复块写入新卷。
//
// 所有坏卷的缺失块先汇总为一次源目录扫描，避免 N 个坏卷扫描 N 次；随后
// 逐卷写新卷/提交，单卷失败不影响其他卷。
func (r *runner) repairBlocks(ctx context.Context) error {
	plans := make([]*repairVolumePlan, 0)
	allWanted := make(map[blockKey]index.Block)
	for _, bv := range r.blockVolumes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !bv.bad || len(bv.missing) == 0 {
			continue
		}
		plan := &repairVolumePlan{bv: bv, wanted: make(map[blockKey]index.Block, len(bv.missing))}
		for _, block := range bv.missing {
			key := keyOfBlock(block)
			plan.wanted[key] = block
			if _, ok := allWanted[key]; !ok {
				allWanted[key] = block
			}
		}
		plans = append(plans, plan)
	}

	var recovered map[blockKey][]byte
	if len(plans) > 0 && len(allWanted) > 0 && strings.TrimSpace(r.task.SourcePath) != "" {
		r.progress("扫描源目录", "")
		var err error
		recovered, err = r.recoverFromSource(ctx, allWanted)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			r.addError("扫描源目录恢复数据失败: %v", err)
		}
	}

	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		bv := plan.bv

		// 只重读当前卷的仍可读块：校验阶段不跨卷持有块内容。
		good, err := r.readGoodBlocks(ctx, bv)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			r.addError("重新读取数据卷 %s 的可恢复块失败: %v", bv.vol.Name, err)
			continue
		}
		data := make(map[blockKey][]byte, len(good)+len(plan.wanted))
		for key, blob := range good {
			data[key] = blob
		}
		recoveredCount := 0
		for key, blob := range recovered {
			expected, ok := plan.wanted[key]
			if !ok || int64(len(blob)) != expected.Size {
				continue
			}
			data[key] = blob
			recoveredCount++
		}

		// 覆盖判定严格按 (hash, size)：同 hash 不同 size 属于脏数据，
		// 不能因为另一个 size 的块已恢复就误判它已被覆盖。
		covered := make(map[blockKey]bool, len(data))
		for key := range data {
			covered[key] = true
		}
		remaining := make([]index.Block, 0, len(plan.wanted))
		for _, block := range bv.missing {
			if !covered[keyOfBlock(block)] {
				remaining = append(remaining, block)
			}
		}

		if recoveredCount > 0 {
			r.report.RecoveredBlocks += recoveredCount
			r.warn("数据卷 %s 从源目录恢复 %d 个块", bv.vol.Name, recoveredCount)
		}
		if len(data) > 0 {
			r.progress("写入新数据卷", bv.vol.Name)
			written, err := r.writeVolumes(ctx, data)
			if err != nil {
				r.addError("写入数据卷 %s 的修复卷失败: %v", bv.vol.Name, err)
				continue
			}
			if err := r.recordRepairedVolumes(ctx, bv, written); err != nil {
				cleanupWritten(written)
				r.addError("登记数据卷 %s 的修复卷失败: %v", bv.vol.Name, err)
				continue
			}
			r.report.RepairedMetadata = append(r.report.RepairedMetadata, bv.vol.Name)
			r.cleanupOldVolume(ctx, bv, len(remaining) == 0)
		}

		if len(remaining) > 0 {
			r.report.UnrecoveredBlocks += len(remaining)
			r.addError("数据卷 %s 有 %d 个块无法从源目录恢复", bv.vol.Name, len(remaining))
			for _, block := range remaining {
				refs, err := r.db.ListFilesByBlock(ctx, block.ID)
				if err != nil {
					r.warn("查询块 %s 的受影响文件失败: %v", block.Hash, err)
					continue
				}
				for _, ref := range refs {
					r.report.UnrecoverableFiles = append(r.report.UnrecoverableFiles, ref.Path)
				}
			}
		}
		bv.goodKeys = nil
	}
	r.report.UnrecoverableFiles = uniqueSorted(r.report.UnrecoverableFiles, maxReportItems)
	return nil
}

// recoverFromSource 扫描源目录，按原块大小重新切块，收集哈希匹配的块。
// 结果按 (hash, size) 索引，避免同 hash 不同 size 的待恢复记录互相覆盖。
func (r *runner) recoverFromSource(ctx context.Context, wanted map[blockKey]index.Block) (map[blockKey][]byte, error) {
	if r.sourceScanHook != nil {
		r.sourceScanHook()
	}
	entries, warnings, err := scan.Scan(ctx, scan.Options{
		SourcePath: r.task.SourcePath,
		Depth:      r.task.Depth,
		Filters:    r.task.Filters,
		TaskID:     "",
	})
	for _, warning := range warnings {
		r.warn("扫描源目录: %s", warning)
	}
	if err != nil {
		return nil, err
	}

	chunker, err := chunk.NewChunker(r.task.Blocksize)
	if err != nil {
		return nil, err
	}
	recovered := make(map[blockKey][]byte)
	allFound := func() bool {
		return len(recovered) >= len(wanted)
	}
	collect := func(ref core.BlockRef, data []byte) {
		key := blockKey{hash: ref.Hash, size: ref.Size}
		if _, ok := wanted[key]; !ok {
			return
		}
		if _, exists := recovered[key]; !exists {
			recovered[key] = append([]byte(nil), data...)
		}
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return recovered, err
		}
		if allFound() {
			break
		}
		if entry.Meta.Type != "file" {
			continue
		}
		path := filepath.Join(r.task.SourcePath, filepath.FromSlash(entry.Path))
		content, readErr := chunker.Stream(ctx, path, func(ref core.BlockRef, data []byte) error {
			collect(ref, data)
			return nil
		})
		if readErr != nil {
			r.warn("读取源文件 %s 失败: %v", entry.Path, readErr)
			continue
		}
		for _, list := range content.BlockLists {
			collect(list.Ref, list.Data)
		}
	}
	return recovered, nil
}

// writeVolumes 把块写成若干新 dblock，并为每个 dblock 生成 dindex。同 hash
// 不同 size 的重复记录只写入一次内容，索引更新时按 hash 覆盖全部行。
func (r *runner) writeVolumes(ctx context.Context, data map[blockKey][]byte) ([]writtenVolume, error) {
	keys := sortedBlockKeys(data)
	written := make([]writtenVolume, 0)
	var writer *volume.BlockWriter
	var currentKeys []blockKey
	var currentLists map[string][]byte
	// zip 条目按 hash 命名，同 hash 只能写一个条目；不同 size 的重复记录
	// 属于脏数据，只迁移与内容大小一致的那一行，并显式告警。
	writtenHashes := make(map[string]blockKey, len(keys))

	seal := func() error {
		if writer == nil {
			return nil
		}
		sealed, err := writer.Seal()
		if err != nil {
			if errors.Is(err, volume.ErrNoBlocks) {
				writer = nil
				return nil
			}
			return err
		}
		indexVol, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
			TargetDir:   r.task.TargetPath,
			TaskID:      r.task.ID,
			Blocksize:   r.task.Blocksize,
			SourceOS:    fsutil.OSName(),
			Now:         r.now,
			BlockVolume: *sealed,
			Blocks:      writer.Blocks(),
			ListItems:   currentLists,
		})
		if err != nil {
			_ = os.Remove(sealed.Path)
			return err
		}
		written = append(written, writtenVolume{
			blocks: *sealed,
			index:  *indexVol,
			keys:   append([]blockKey(nil), currentKeys...),
		})
		writer = nil
		currentKeys = nil
		currentLists = make(map[string][]byte)
		return nil
	}

	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			cleanupWritten(written)
			return nil, err
		}
		if previous, ok := writtenHashes[key.hash]; ok {
			if previous.size != key.size {
				r.warn("块 %s 存在同哈希不同大小的记录（%d 与 %d），只写入大小为 %d 的内容，其余按脏数据保留",
					key.hash, previous.size, key.size, previous.size)
			}
			continue
		}
		writtenHashes[key.hash] = key
		if writer == nil {
			var err error
			writer, err = volume.NewBlockWriter(volume.BlockWriterOptions{
				TargetDir:  r.task.TargetPath,
				TaskID:     r.task.ID,
				Blocksize:  r.task.Blocksize,
				DblockSize: r.task.DblockSize,
				SourceOS:   fsutil.OSName(),
				Now:        r.now,
			})
			if err != nil {
				cleanupWritten(written)
				return nil, err
			}
			currentLists = make(map[string][]byte)
		}
		if err := writer.Add(key.hash, data[key]); err != nil {
			_ = writer.Abort()
			cleanupWritten(written)
			return nil, err
		}
		currentKeys = append(currentKeys, key)
		if r.blocklistHashes[key.hash] {
			currentLists[key.hash] = append([]byte(nil), data[key]...)
		}
		if writer.ShouldSeal() {
			if err := seal(); err != nil {
				cleanupWritten(written)
				return nil, err
			}
		}
	}
	if err := seal(); err != nil {
		cleanupWritten(written)
		return nil, err
	}
	return written, nil
}

// recordRepairedVolumes 在索引事务中登记新卷并把迁移块的 volume_id 指向新卷。
// 块严格按 (hash, size) 分组：同 hash 不同 size 的行不会被误迁移。
func (r *runner) recordRepairedVolumes(ctx context.Context, bv *blockVolumeState, written []writtenVolume) error {
	rows := make(map[blockKey][]index.Block, len(bv.blocks))
	for _, block := range bv.blocks {
		rows[keyOfBlock(block)] = append(rows[keyOfBlock(block)], block)
	}
	createdAt := r.now().UTC().Format(time.RFC3339)

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	for i := range written {
		item := &written[i]
		blockVol := &index.RemoteVolume{
			Name:      item.blocks.Name,
			Type:      "blocks",
			Size:      item.blocks.Size,
			Hash:      item.blocks.Hash,
			State:     "uploaded",
			CreatedAt: createdAt,
		}
		if err := tx.InsertVolume(ctx, blockVol); err != nil {
			return err
		}
		indexVol := &index.RemoteVolume{
			Name:      item.index.Name,
			Type:      "index",
			Size:      item.index.Size,
			Hash:      item.index.Hash,
			State:     "uploaded",
			CreatedAt: createdAt,
		}
		if err := tx.InsertVolume(ctx, indexVol); err != nil {
			return err
		}
		if err := tx.InsertIndexBlockLink(ctx, indexVol.ID, blockVol.ID); err != nil {
			return err
		}
		for _, key := range item.keys {
			blocks := rows[key]
			if len(blocks) == 0 {
				return fmt.Errorf("新卷包含未知块 %s（大小 %d）", key.hash, key.size)
			}
			for _, block := range blocks {
				if err := tx.UpdateBlockVolume(ctx, block.ID, blockVol.ID); err != nil {
					return err
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// cleanupOldVolume 在全部块迁移完成后删除旧卷记录并隔离旧文件；部分恢复时
// 只记录警告，保留旧记录供后续继续修复。
func (r *runner) cleanupOldVolume(ctx context.Context, bv *blockVolumeState, complete bool) {
	if !complete {
		r.warn("数据卷 %s 仍有未恢复的块，保留旧卷记录以便后续修复", bv.vol.Name)
		return
	}
	// 旧卷整体被新卷替换后，它的 manifest 问题也随旧文件消失。
	bv.oldRemoved = true
	for _, iv := range bv.indexVolumes {
		if err := r.removeIndexVolume(ctx, iv); err != nil {
			r.warn("清理数据卷 %s 的旧索引卷 %s 失败: %v", bv.vol.Name, iv.Name, err)
		}
	}
	if err := r.db.DeleteVolume(ctx, bv.vol.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
		r.warn("删除旧数据卷记录 %s 失败: %v", bv.vol.Name, err)
	}
	if bv.path != "" {
		if err := r.quarantineFile(bv.path); err != nil {
			r.warn("归档旧数据卷 %s 失败: %v", bv.vol.Name, err)
		}
	}
}

func cleanupWritten(written []writtenVolume) {
	for _, item := range written {
		_ = os.Remove(item.blocks.Path)
		_ = os.Remove(item.index.Path)
	}
}

func uniqueSorted(values []string, limit int) []string {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		if value != "" {
			set[value] = true
		}
	}
	out := make([]string, 0, len(set))
	for value := range set {
		out = append(out, value)
	}
	sort.Strings(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
