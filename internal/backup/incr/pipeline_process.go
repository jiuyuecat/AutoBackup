package incr

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

// processChanges 按路径顺序处理全部新增/变化条目。
//
// 文件在回调中同步写入 dblock：chunk.Stream 复用的缓冲只在回调期间有效，
// 不能把 data 留到之后再写。目录与符号链接不读文件，直接暂存。
func (r *run) processChanges(ctx context.Context) error {
	entries := make([]core.Entry, 0, len(r.changes.Added)+len(r.changes.Changed))
	entries = append(entries, r.changes.Added...)
	entries = append(entries, r.changes.Changed...)
	sortEntriesByPath(entries)

	r.procTotal = int64(len(entries))
	r.procBytes = sumFileBytes(entries)
	r.procDone = 0
	r.bytesDone = 0
	r.activeDone = 0
	lastPath := ""
	if r.procTotal > 0 {
		r.setActive("", true)
	}

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}

		var (
			pf  *pendingFile
			err error
		)
		switch entry.Meta.Type {
		case "file":
			pf, err = r.processFile(ctx, entry)
			if err != nil {
				return err
			}
		case "dir", "symlink":
			pf = &pendingFile{entry: entry}
		default:
			r.warn("跳过条目 %s: 未知的文件类型 %q", entry.Path, entry.Meta.Type)
		}

		r.procDone++
		if entry.Meta.Type == "file" {
			// 读取失败也推进字节进度，避免进度条停在 99% 一类的位置。
			r.bytesDone += entry.Meta.Size
		}

		if pf != nil {
			r.staged[entry.Path] = pf
			r.processed = append(r.processed, pf)
		}

		lastPath = entry.Path
		r.setActive(entry.Path, false)
	}
	if r.procTotal > 0 {
		r.setActive(lastPath, true)
	}
	return nil
}

// processFile 单遍读取一个文件、写入新块，并暂存切块结果。
//
// 读取失败（被占用、无权限等）返回 (nil,nil) 并记录 warning；只有索引库、
// 卷写入与取消错误才向上返回。
func (r *run) processFile(ctx context.Context, entry core.Entry) (*pendingFile, error) {
	absPath := filepath.Join(r.source, filepath.FromSlash(entry.Path))
	r.info("[切块] %s", entry.Path)

	beforeNew := r.uploadedBlocks
	beforeReuse := r.reusedBlocks

	// chunk.Stream 的回调错误与文件读取错误都从同一个 error 返回；这里单独
	// 记录回调中的卷/索引错误，避免把磁盘写失败误当成“跳过文件”继续备份。
	var callbackErr error
	content, err := r.chunker.Stream(ctx, absPath, func(ref core.BlockRef, data []byte) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			callbackErr = ctxErr
			return ctxErr
		}
		if werr := r.writeBlock(ctx, ref, data, false); werr != nil {
			callbackErr = werr
			return werr
		}
		return nil
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if callbackErr != nil {
			return nil, callbackErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		r.warn("跳过文件 %s: %v", entry.Path, err)
		return nil, nil
	}

	// blocklist 块与数据块一样查重/写入 dblock；ListItems 供当前卷的 dindex
	// 写入 list/<hash> 条目。
	for _, list := range content.BlockLists {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := r.writeBlock(ctx, list.Ref, list.Data, true); err != nil {
			return nil, err
		}
	}

	r.info("[去重] 新块 %d, 复用 %d",
		r.uploadedBlocks-beforeNew, r.reusedBlocks-beforeReuse)

	return &pendingFile{entry: entry, content: content}, nil
}

// writeBlock 处理一个数据块或 blocklist 块：内存命中 → 索引库命中 → 新块。
//
// listItem 为 true 时，如果块最终落在当前未封卷的 dblock 中，同时把原始内容
// 记入 currentListItems，封卷时写入 dindex 的 list/<hash> 条目。
func (r *run) writeBlock(ctx context.Context, ref core.BlockRef, data []byte, listItem bool) error {
	if ref.Size != int64(len(data)) {
		return fmt.Errorf("块 %s 的大小 %d 与内容长度 %d 不一致", ref.Hash, ref.Size, len(data))
	}
	key := blockKey{hash: ref.Hash, size: ref.Size}

	if block, ok := r.blocks[key]; ok {
		r.reusedBlocks++
		if listItem && block.newBlock {
			if _, exists := r.currentListItems[ref.Hash]; !exists {
				r.currentListItems[ref.Hash] = append([]byte(nil), data...)
			}
		}
		return nil
	}

	existing, err := r.db.FindBlock(ctx, ref.Hash, ref.Size)
	if err == nil {
		if r.usableBlockVolumes[existing.VolumeID] {
			r.blocks[key] = &pendingBlock{id: existing.ID}
			r.reusedBlocks++
			return nil
		}
		// 块记录所在卷文件已不在磁盘上（目标目录被清空/卷丢失）：不能复用，
		// 记为待迁移，下面按新块写入本次 dblock，封卷时把块记录指到新卷。
		// 旧 blockset 引用的是同一个块 ID，因此迁移后旧版本也能继续读取。
		r.repointBlocks[key] = existing.ID
	} else if !errors.Is(err, index.ErrNotFound) {
		return fmt.Errorf("查询块 %s 失败: %w", ref.Hash, err)
	}

	if r.writer == nil {
		writer, werr := volume.NewBlockWriter(volume.BlockWriterOptions{
			TargetDir:  r.target,
			TaskID:     r.task.ID,
			Blocksize:  r.task.Blocksize,
			DblockSize: r.task.DblockSize,
			SourceOS:   fsutil.OSName(),
			Now:        r.p.now,
		})
		if werr != nil {
			return fmt.Errorf("创建数据卷失败: %w", werr)
		}
		r.writer = writer
	}

	// 块哈希已由 chunk.Stream 计算；这里跳过 writer 的重复 SHA256。
	if err := r.writer.AddPrehashed(ref.Hash, data); err != nil {
		return fmt.Errorf("写入块 %s 到数据卷失败: %w", ref.Hash, err)
	}

	block := &pendingBlock{newBlock: true}
	r.blocks[key] = block
	if listItem {
		r.currentListItems[ref.Hash] = append([]byte(nil), data...)
	}
	r.uploadedBlocks++
	r.uploadedBytes += ref.Size

	if r.writer.ShouldSeal() {
		return r.sealCurrent(ctx)
	}
	return nil
}

// sealCurrent 封存当前 dblock：写 dindex、在索引库事务中记录卷与块。
//
// 顺序固定为“dblock 原子改名 → dindex 原子改名 → 索引库提交”。任一步失败
// 都会删除本次写出的文件；已提交的旧卷不受影响。
func (r *run) sealCurrent(ctx context.Context) error {
	if r.writer == nil {
		return nil
	}
	writer := r.writer
	r.writer = nil

	if err := ctx.Err(); err != nil {
		_ = writer.Abort()
		return err
	}

	sealed, err := writer.Seal()
	if err != nil {
		if sealed != nil {
			r.removeVolumeFile(sealed.Path)
		}
		_ = writer.Abort()
		if errors.Is(err, volume.ErrNoBlocks) {
			return nil
		}
		return fmt.Errorf("封存数据卷失败: %w", err)
	}
	// dblock 已原子改名到正式路径，但尚未记账；先写入 pending 清单。
	r.journal.add(sealed.Name)

	blocks := writer.Blocks()
	if err := ctx.Err(); err != nil {
		r.removeVolumeFile(sealed.Path)
		return err
	}

	indexVol, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
		TargetDir:   r.target,
		TaskID:      r.task.ID,
		Blocksize:   r.task.Blocksize,
		SourceOS:    fsutil.OSName(),
		Now:         r.p.now,
		BlockVolume: *sealed,
		Blocks:      blocks,
		ListItems:   r.currentListItems,
	})
	if err != nil {
		if indexVol != nil {
			r.removeVolumeFile(indexVol.Path)
		}
		r.removeVolumeFile(sealed.Path)
		return fmt.Errorf("写索引卷失败: %w", err)
	}
	r.journal.add(indexVol.Name)

	if err := ctx.Err(); err != nil {
		r.removeVolumeFile(indexVol.Path)
		r.removeVolumeFile(sealed.Path)
		return err
	}

	blockIDs, err := r.recordVolumes(ctx, sealed, indexVol, blocks)
	if err != nil {
		r.removeVolumeFile(indexVol.Path)
		r.removeVolumeFile(sealed.Path)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	// 索引库已提交：两个卷的 pending 记录可以移除。
	r.journal.remove(sealed.Name, indexVol.Name)

	for i, ref := range blocks {
		block, ok := r.blocks[blockKey{hash: ref.Hash, size: ref.Size}]
		if !ok {
			continue
		}
		block.id = blockIDs[i]
		block.newBlock = false
	}

	r.info("[写卷] %s (%d 块, %d 字节)", sealed.Name, len(blocks), sealed.Size)

	r.currentListItems = make(map[string][]byte)
	return nil
}

// recordVolumes 在单个索引事务中记录 dblock、dindex、块与 indexblocklink。
// 返回与 blocks 顺序一致的块记录 ID。
func (r *run) recordVolumes(ctx context.Context, sealed, indexVol *volume.SealedVolume, blocks []core.BlockRef) ([]int64, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("开始卷记录事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	createdAt := r.p.now().UTC().Format(time.RFC3339)
	blockVolume := &index.RemoteVolume{
		Name:      sealed.Name,
		Type:      "blocks",
		Size:      sealed.Size,
		Hash:      sealed.Hash,
		State:     "uploaded",
		CreatedAt: createdAt,
	}
	if err := tx.InsertVolume(ctx, blockVolume); err != nil {
		return nil, err
	}

	indexVolume := &index.RemoteVolume{
		Name:      indexVol.Name,
		Type:      "index",
		Size:      indexVol.Size,
		Hash:      indexVol.Hash,
		State:     "uploaded",
		CreatedAt: createdAt,
	}
	if err := tx.InsertVolume(ctx, indexVolume); err != nil {
		return nil, err
	}

	blockIDs := make([]int64, len(blocks))
	for i, ref := range blocks {
		// 卷缺失但块记录仍在：复用原块 ID，只把 volume_id 迁到本次新卷，
		// 避免 (hash,size) 唯一约束冲突，同时修正旧 blockset 的块位置。
		if existingID, ok := r.repointBlocks[blockKey{hash: ref.Hash, size: ref.Size}]; ok {
			if err := tx.UpdateBlockVolume(ctx, existingID, blockVolume.ID); err != nil {
				return nil, err
			}
			blockIDs[i] = existingID
			continue
		}
		block := &index.Block{Hash: ref.Hash, Size: ref.Size, VolumeID: blockVolume.ID}
		if err := tx.InsertBlock(ctx, block); err != nil {
			return nil, err
		}
		blockIDs[i] = block.ID
	}

	if err := tx.InsertIndexBlockLink(ctx, indexVolume.ID, blockVolume.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交卷记录失败: %w", err)
	}
	committed = true

	r.createdVolumes = append(r.createdVolumes,
		createdVolume{
			dbID:    blockVolume.ID,
			name:    blockVolume.Name,
			path:    sealed.Path,
			kind:    "blocks",
			indexID: indexVolume.ID,
		},
		createdVolume{
			dbID: indexVolume.ID,
			name: indexVolume.Name,
			path: indexVol.Path,
			kind: "index",
		},
	)
	return blockIDs, nil
}

// removeVolumeFile 删除本次写出的卷文件；不存在视为成功，其他错误记 warning。
// 仍被旧版本引用的卷由 cleanupBlocksVolume 判定后跳过，不会走到这里。
func (r *run) removeVolumeFile(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		r.warn("删除卷文件失败 %s: %v", path, err)
	}
}
