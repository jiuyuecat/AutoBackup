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

// repairSourceScanHook 在 recoverFromSource 扫描源目录前调用；仅本包测试
// 用于确认多坏卷只扫描一次。生产代码始终为 nil。
var repairSourceScanHook func()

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

		data := make(map[blockKey][]byte, len(bv.good)+len(plan.wanted))
		for key, blob := range bv.good {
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

		// 同 hash 不同 size 的重复记录无法同时存在于卷中（zip 条目按 hash
		// 命名），只要该 hash 的数据已恢复就视为已覆盖，逐行迁移 volume_id。
		covered := make(map[string]bool, len(data))
		for key := range data {
			covered[key.hash] = true
		}
		remaining := make([]index.Block, 0, len(plan.wanted))
		for _, block := range bv.missing {
			if !covered[block.Hash] {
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
		bv.good = nil
	}
	r.report.UnrecoverableFiles = uniqueSorted(r.report.UnrecoverableFiles, maxReportItems)
	return nil
}

// recoverFromSource 扫描源目录，按原块大小重新切块，收集哈希匹配的块。
// 结果按 (hash, size) 索引，避免同 hash 不同 size 的待恢复记录互相覆盖。
func (r *runner) recoverFromSource(ctx context.Context, wanted map[blockKey]index.Block) (map[blockKey][]byte, error) {
	if repairSourceScanHook != nil {
		repairSourceScanHook()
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
	writtenHashes := make(map[string]bool, len(keys))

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
		if writtenHashes[key.hash] {
			// 同一 hash 的重复记录已写入一次，后续仅更新索引行。
			continue
		}
		writtenHashes[key.hash] = true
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
// 块按 hash 分组更新，确保同 hash 不同 size 的每一行都被迁移。
func (r *runner) recordRepairedVolumes(ctx context.Context, bv *blockVolumeState, written []writtenVolume) error {
	rowsByHash := make(map[string][]index.Block, len(bv.blocks))
	for _, block := range bv.blocks {
		rowsByHash[block.Hash] = append(rowsByHash[block.Hash], block)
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
			blocks := rowsByHash[key.hash]
			if len(blocks) == 0 {
				return fmt.Errorf("新卷包含未知块 %s", key.hash)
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
