package rebuild

import (
	"fmt"
	"sort"

	"autobackup/internal/backup/incr/index"
)

// writeVolumeRows 在一个事务中写入全部 dblock/dindex 卷、卷关联与块记录。
//
// 块记录按 dindex 的 vol 映射建立，即使某个块没有被任何 dlist 版本引用也
// 写入 block 表：这样 dindex 与 block 表保持一致，retention/compact 可以
// 把未引用块当作浪费空间处理。同一 (hash,size) 出现在多个 dblock 时只保留
// 候选列表中的第一个卷（扫描阶段已按卷创建时间排序）。
func (r *runner) writeVolumeRows() error {
	if err := r.ctx.Err(); err != nil {
		return cancelError(err)
	}

	tx, err := r.db.Begin(r.ctx)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	for _, block := range r.scan.dblocks {
		volume := &index.RemoteVolume{
			Name:      block.name,
			Type:      "blocks",
			Size:      block.size,
			Hash:      block.digest,
			State:     "uploaded",
			CreatedAt: block.createdAt,
		}
		if err := tx.InsertVolume(r.ctx, volume); err != nil {
			return err
		}
		r.blockVolumeIDs[block.name] = volume.ID
	}
	for _, idx := range r.scan.indexes {
		// 不可读或 manifest task_id 不匹配的索引卷不登记进新库：把文件留在
		// 磁盘上作为未记录卷，交给孤儿分析/清理，避免新库出现无法校验、
		// 也没有 indexblocklink 的 uploaded 记录。
		if idx.data == nil {
			continue
		}
		volume := &index.RemoteVolume{
			Name:      idx.name,
			Type:      "index",
			Size:      idx.size,
			Hash:      idx.digest,
			State:     "uploaded",
			CreatedAt: idx.createdAt,
		}
		if err := tx.InsertVolume(r.ctx, volume); err != nil {
			return err
		}
		idx.dbID = volume.ID
	}

	for _, idx := range r.scan.indexes {
		if idx.blockVolume == "" || idx.dbID == 0 {
			continue
		}
		blockID := r.blockVolumeID(idx.blockVolume)
		if blockID == 0 {
			continue
		}
		if err := tx.InsertIndexBlockLink(r.ctx, idx.dbID, blockID); err != nil {
			return err
		}
	}

	keys := make([]blockKey, 0, len(r.scan.candidates))
	for key := range r.scan.candidates {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].hash != keys[j].hash {
			return keys[i].hash < keys[j].hash
		}
		return keys[i].size < keys[j].size
	})

	for i, key := range keys {
		if i%256 == 0 {
			if err := r.ctx.Err(); err != nil {
				return cancelError(err)
			}
		}
		candidates := r.scan.candidates[key]
		if len(candidates) == 0 {
			continue
		}
		volumeID := r.blockVolumeID(candidates[0].volume)
		if volumeID == 0 {
			return fmt.Errorf("内部错误：块 %s 的候选卷 %s 没有索引记录",
				key.hash, candidates[0].volume)
		}
		block := &index.Block{Hash: key.hash, Size: key.size, VolumeID: volumeID}
		if err := tx.InsertBlock(r.ctx, block); err != nil {
			return err
		}
		r.blockIDs[key] = block.ID
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交卷与块记录失败: %w", err)
	}
	committed = true
	return nil
}

// blockVolumeID 按 dblock 文件名返回其索引库 ID；不存在时返回 0。
func (r *runner) blockVolumeID(name string) int64 {
	return r.blockVolumeIDs[name]
}

// resolveBlock 在已写入的 block 表中查找 (hash,size)，失败时给出中文诊断。
func (r *runner) resolveBlock(key blockKey) (int64, error) {
	if id, ok := r.blockIDs[key]; ok {
		return id, nil
	}
	if sizes, ok := r.knownBlockSizes[key.hash]; ok {
		return 0, fmt.Errorf("块 %s 在索引卷中记录的大小为 %s，与清单推导的 %d 不一致",
			key.hash, formatSizes(sizes), key.size)
	}
	return 0, fmt.Errorf("块 %s（%d 字节）不在任何索引卷的块列表中，可能缺少 dindex 或 dblock",
		key.hash, key.size)
}
