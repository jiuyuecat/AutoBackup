package incr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

// buildFileList 生成新版本的完整 dlist 记录（按 Path 升序，即扫描顺序）。
//
//   - 已处理的变化条目用本次切块结果；
//   - 未变化条目复用上一版本 filelookup，并从索引库重建块字段；
//   - 变化条目读取失败被跳过的，不进入新版本。
//
// 未变化条目引用的 blockset 先按 ID 去重，再一次性批量读取块信息，避免为
// 每个文件单独查询 blockset/blocklisthash/blocksetentry/block。批量结果只
// 在本次 run 内使用，不跨运行缓存。
func (r *run) buildFileList(ctx context.Context) ([]volume.FileListRecord, int64, int64, error) {
	// 第一遍只收集未变化条目的 blockset ID；staged 与读取失败的变化文件
	// 不参与批量查询。
	blocksetIDs := make([]int64, 0)
	seen := make(map[int64]struct{})
	for _, entry := range r.current {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		if _, ok := r.staged[entry.Path]; ok {
			continue
		}
		if r.added[entry.Path] || r.changed[entry.Path] {
			continue
		}
		lookup, ok := r.previousLookups[entry.Path]
		if !ok {
			return nil, 0, 0, fmt.Errorf("索引库缺少未变化文件 %s 的记录，无法生成新版本", entry.Path)
		}
		if lookup.BlocksetID == 0 {
			continue
		}
		if _, ok := seen[lookup.BlocksetID]; ok {
			continue
		}
		seen[lookup.BlocksetID] = struct{}{}
		blocksetIDs = append(blocksetIDs, lookup.BlocksetID)
	}

	blocksets, err := r.db.GetBlockSetContents(ctx, blocksetIDs)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("批量读取未变化文件的块序列失败: %w", err)
	}

	// 第二遍按扫描顺序生成记录，保持与原有单条读取完全一致的语义。
	records := make([]volume.FileListRecord, 0, len(r.current))
	fileIDs := make(map[string]int64, len(r.current))
	var files, totalSize int64

	for _, entry := range r.current {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}

		if pf, ok := r.staged[entry.Path]; ok {
			record, err := r.recordFromPending(pf)
			if err != nil {
				return nil, 0, 0, err
			}
			records = append(records, record)
			fileIDs[entry.Path] = 0 // 在最终事务中回填
			if record.Type == "file" {
				files++
				totalSize += record.Size
			}
			continue
		}

		if r.added[entry.Path] || r.changed[entry.Path] {
			// 读取失败的变化文件：已经记录 warning，不进入新版本。
			continue
		}

		lookup, ok := r.previousLookups[entry.Path]
		if !ok {
			return nil, 0, 0, fmt.Errorf("索引库缺少未变化文件 %s 的记录，无法生成新版本", entry.Path)
		}
		record, err := recordFromPrevious(lookup, blocksets)
		if err != nil {
			return nil, 0, 0, err
		}
		records = append(records, record)
		fileIDs[entry.Path] = lookup.ID
		if record.Type == "file" {
			files++
			totalSize += record.Size
		}
	}

	r.fileIDs = fileIDs
	return records, files, totalSize, nil
}

// recordFromPending 用本次切块结果生成清单记录。
func (r *run) recordFromPending(pf *pendingFile) (volume.FileListRecord, error) {
	entry := pf.entry
	record := volume.FileListRecord{
		Path:       entry.Path,
		Type:       entry.Meta.Type,
		Size:       entry.Meta.Size,
		MtimeNS:    entry.Meta.MtimeNS,
		Mode:       entry.Meta.Mode,
		Attrs:      entry.Meta.Attrs,
		UID:        entry.Meta.UID,
		GID:        entry.Meta.GID,
		LinkTarget: entry.Meta.LinkTarget,
	}

	switch entry.Meta.Type {
	case "file":
		// 使用实际读取到的长度，保证块序列与清单大小一致。
		record.Size = pf.content.Length
		switch {
		case pf.content.Length == 0:
			// 空文件不写 blockhash/blocklists。
		case len(pf.content.Blocks) == 1:
			record.BlockHash = pf.content.Blocks[0].Hash
		case len(pf.content.Blocks) > 1:
			if len(pf.content.BlockLists) == 0 {
				return record, fmt.Errorf("文件 %s 有 %d 个数据块但缺少 blocklist",
					entry.Path, len(pf.content.Blocks))
			}
			record.BlockLists = make([]string, len(pf.content.BlockLists))
			for i, list := range pf.content.BlockLists {
				record.BlockLists[i] = list.Ref.Hash
			}
		default:
			return record, fmt.Errorf("文件 %s 的内容长度 %d 与块数 0 不一致",
				entry.Path, pf.content.Length)
		}
	case "dir":
		record.Size = 0
	case "symlink":
		record.Size = 0
		record.LinkTarget = entry.Meta.LinkTarget
	}
	return record, nil
}

// recordFromPrevious 使用上一版本 filelookup 与批量预取的 blockset 内容重建
// 未变化条目的清单记录。单块文件写 blockhash；多块文件按 blocklisthash 顺序
// 写 blocklists。
func recordFromPrevious(lookup index.FileLookup, blocksets map[int64]*index.BlockSetContent) (volume.FileListRecord, error) {
	var meta fsutil.Meta
	if lookup.MetaJSON != "" {
		if err := json.Unmarshal([]byte(lookup.MetaJSON), &meta); err != nil {
			return volume.FileListRecord{}, fmt.Errorf("解析文件 %s 的元数据失败: %w", lookup.Path, err)
		}
	}

	record := volume.FileListRecord{
		Path:       lookup.Path,
		Type:       lookup.Type,
		Size:       lookup.Size,
		MtimeNS:    lookup.MtimeNS,
		Mode:       meta.Mode,
		Attrs:      meta.Attrs,
		UID:        meta.UID,
		GID:        meta.GID,
		LinkTarget: lookup.LinkTarget,
	}
	if record.LinkTarget == "" {
		record.LinkTarget = meta.LinkTarget
	}
	if lookup.Type != "file" {
		record.Size = 0
		return record, nil
	}
	if lookup.BlocksetID == 0 {
		if lookup.Size > 0 {
			return volume.FileListRecord{}, fmt.Errorf(
				"索引库中非空文件 %s（%d 字节）缺少 blockset", lookup.Path, lookup.Size)
		}
		return record, nil
	}

	content, ok := blocksets[lookup.BlocksetID]
	if !ok {
		// 与 GetBlockSet 的 ErrNotFound 错误链保持一致。
		return volume.FileListRecord{}, fmt.Errorf("读取文件 %s 的块序列失败: 块序列 %d: %w",
			lookup.Path, lookup.BlocksetID, index.ErrNotFound)
	}
	blockSet := content.BlockSet
	if blockSet.Length != lookup.Size {
		return volume.FileListRecord{}, fmt.Errorf(
			"索引库中文件 %s 的大小 %d 与块序列长度 %d 不一致", lookup.Path, lookup.Size, blockSet.Length)
	}
	if blockSet.Length == 0 {
		return record, nil
	}

	if len(content.ListHashes) > 0 {
		record.BlockLists = make([]string, len(content.ListHashes))
		copy(record.BlockLists, content.ListHashes)
		return record, nil
	}

	switch len(content.Entries) {
	case 0:
		return volume.FileListRecord{}, fmt.Errorf(
			"索引库中文件 %s 的块序列长度为 %d 但没有块记录", lookup.Path, blockSet.Length)
	case 1:
		record.BlockHash = content.Entries[0].Block.Hash
		return record, nil
	default:
		return volume.FileListRecord{}, fmt.Errorf(
			"索引库中文件 %s 有 %d 个数据块但缺少 blocklist", lookup.Path, len(content.Entries))
	}
}

// writeDList 写清单卷。版本时间使用本次运行开始时刻，保证 dlist 文件名、
// fileset.timestamp 与后续 fileset 行一致。
//
// 目标目录内容曾丢失时，索引库里可能仍有同名 dlist 记录，而旧文件已不在
// 磁盘上；volume 的命名只检查磁盘，可能生成重名。这里按索引库再核对一次，
// 冲突时删除刚写的文件并把版本时间推后 1 秒重试。
func (r *run) writeDList(records []volume.FileListRecord, files, bytes int64) (*volume.SealedVolume, error) {
	const maxNameAttempts = 32
	for attempt := 0; attempt < maxNameAttempts; attempt++ {
		timestamp := r.startedAt
		sealed, err := volume.WriteFileList(volume.WriteFileListOptions{
			TargetDir: r.target,
			TaskID:    r.task.ID,
			Timestamp: timestamp,
			Blocksize: r.task.Blocksize,
			SourceOS:  fsutil.OSName(),
			Now:       r.p.now,
			FileSet: volume.FileSetInfo{
				Timestamp: timestamp.UTC().Format(time.RFC3339),
				IsFull:    true,
				FileCount: files,
				TotalSize: bytes,
			},
			Files: records,
		})
		if sealed != nil {
			r.dlistPath = sealed.Path
		}
		if err != nil {
			if sealed != nil {
				r.removeVolumeFile(sealed.Path)
			}
			return nil, fmt.Errorf("写清单卷失败: %w", err)
		}

		_, lookupErr := r.db.GetVolumeByName(context.Background(), sealed.Name)
		switch {
		case errors.Is(lookupErr, index.ErrNotFound):
			// dlist 已落盘但 fileset 事务尚未提交；先写入 pending 清单。
			r.journal.add(sealed.Name)
			return sealed, nil
		case lookupErr != nil:
			r.removeVolumeFile(sealed.Path)
			return nil, fmt.Errorf("检查清单卷名是否被占用失败: %w", lookupErr)
		default:
			// 索引库已有同名卷记录：删除刚写的文件，版本时间 +1 秒后重试。
			r.removeVolumeFile(sealed.Path)
			r.startedAt = r.startedAt.Add(time.Second)
		}
	}
	return nil, fmt.Errorf("清单卷名与索引库记录连续 %d 次冲突，无法生成新版本", maxNameAttempts)
}

// 提交事务的超时按版本记录数放大：固定 10s 在几十万文件、慢盘或杀毒扫描
// 环境下可能让整个备份在收尾阶段被回滚。
const (
	commitBaseTimeout      = 30 * time.Second
	commitPerRecordTimeout = 100 * time.Microsecond
)

func commitTimeout(recordCount int) time.Duration {
	return commitBaseTimeout + time.Duration(recordCount)*commitPerRecordTimeout
}

// commitFileSet 在独立事务中写入 blockset/filelookup/filesetentry/版本记录。
//
// 事务使用 Background + 按记录数放大的超时，不随运行 ctx 取消：一旦开始提交
// 就保证新版本完整，避免出现“卷已提交、清单缺失”的半版本。
func (r *run) commitFileSet(records []volume.FileListRecord, files, bytes int64, dlist *volume.SealedVolume) error {
	ctx, cancel := context.WithTimeout(context.Background(), commitTimeout(len(records)))
	defer cancel()

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("开始版本提交事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	for _, pf := range r.processed {
		fileID, err := r.ensureFileLookup(ctx, tx, pf)
		if err != nil {
			return err
		}
		r.fileIDs[pf.entry.Path] = fileID
	}

	filesVolume := &index.RemoteVolume{
		Name:      dlist.Name,
		Type:      "files",
		Size:      dlist.Size,
		Hash:      dlist.Hash,
		State:     "uploaded",
		CreatedAt: r.p.now().UTC().Format(time.RFC3339),
	}
	if err := tx.InsertVolume(ctx, filesVolume); err != nil {
		return err
	}

	fileset := &index.FileSet{
		VolumeID:  filesVolume.ID,
		Timestamp: r.startedAt.UTC().Format(time.RFC3339),
		FileCount: files,
		TotalSize: bytes,
		IsFull:    true,
		SourceOS:  fsutil.OSName(),
	}
	if err := tx.InsertFileSet(ctx, fileset); err != nil {
		return err
	}

	for _, record := range records {
		fileID := r.fileIDs[record.Path]
		if fileID == 0 {
			return fmt.Errorf("内部错误：文件 %s 缺少索引记录，无法加入版本", record.Path)
		}
		if err := tx.InsertFileSetEntry(ctx, fileset.ID, fileID); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交版本失败: %w", err)
	}
	committed = true
	// fileset 事务已提交，dlist 的卷记录已在索引库中。
	r.journal.remove(dlist.Name)
	return nil
}

// ensureFileLookup 复用或插入 filelookup，返回文件 ID。
//
// 空文件不建 blockset：没有块引用，filelookup.blockset_id 为 NULL（0），
// 恢复时直接创建空文件；这也避免产生无人引用的 length=0 blockset 行。
func (r *run) ensureFileLookup(ctx context.Context, tx *index.Tx, pf *pendingFile) (int64, error) {
	entry := pf.entry
	var blocksetID int64
	if entry.Meta.Type == "file" && pf.content.Length > 0 {
		id, err := r.ensureBlockSet(ctx, tx, pf)
		if err != nil {
			return 0, err
		}
		blocksetID = id
	}

	size := entry.Meta.Size
	if entry.Meta.Type == "file" {
		size = pf.content.Length
	}
	lookup := &index.FileLookup{
		Path:       entry.Path,
		Type:       entry.Meta.Type,
		Size:       size,
		MtimeNS:    entry.Meta.MtimeNS,
		MetaHash:   entry.MetaHash,
		MetaJSON:   entry.MetaJSON,
		BlocksetID: blocksetID,
		LinkTarget: entry.Meta.LinkTarget,
	}

	found, err := tx.FindFileLookup(ctx, lookup.Path, lookup.Type, lookup.BlocksetID, lookup.MetaHash)
	if err == nil {
		return found.ID, nil
	}
	if !errors.Is(err, index.ErrNotFound) {
		return 0, err
	}
	if err := tx.InsertFileLookup(ctx, lookup); err != nil {
		return 0, err
	}
	return lookup.ID, nil
}

// ensureBlockSet 按 (full_hash,length) 复用或创建 blockset，并写入块顺序与
// blocklisthash。所有数据块此时必须已经封卷并提交（最后一个卷在写 dlist 前封存）。
func (r *run) ensureBlockSet(ctx context.Context, tx *index.Tx, pf *pendingFile) (int64, error) {
	content := pf.content
	if content.Length > 0 && len(content.Blocks) == 0 {
		return 0, fmt.Errorf("文件 %s 的内容长度 %d 与块数 0 不一致",
			pf.entry.Path, content.Length)
	}
	if len(content.Blocks) > 1 && len(content.BlockLists) == 0 {
		return 0, fmt.Errorf("文件 %s 有 %d 个数据块但缺少 blocklist",
			pf.entry.Path, len(content.Blocks))
	}

	blockSet, err := tx.FindBlockSet(ctx, content.FullHash, content.Length)
	if err == nil {
		return blockSet.ID, nil
	}
	if !errors.Is(err, index.ErrNotFound) {
		return 0, err
	}

	blockSet = &index.BlockSet{Length: content.Length, FullHash: content.FullHash}
	if err := tx.InsertBlockSet(ctx, blockSet); err != nil {
		return 0, err
	}

	for idx, ref := range content.Blocks {
		blockID, err := r.resolveBlockID(ctx, tx, ref)
		if err != nil {
			return 0, err
		}
		if err := tx.InsertBlockSetEntry(ctx, blockSet.ID, idx, blockID); err != nil {
			return 0, err
		}
	}
	for idx, list := range content.BlockLists {
		if err := tx.InsertBlockListHash(ctx, blockSet.ID, idx, list.Ref.Hash); err != nil {
			return 0, err
		}
	}
	return blockSet.ID, nil
}

// resolveBlockID 从本次内存索引或索引库解析块 ID。
func (r *run) resolveBlockID(ctx context.Context, tx *index.Tx, ref core.BlockRef) (int64, error) {
	if block, ok := r.blocks[blockKey{hash: ref.Hash, size: ref.Size}]; ok && block.id != 0 {
		return block.id, nil
	}
	block, err := tx.FindBlock(ctx, ref.Hash, ref.Size)
	if err != nil {
		return 0, fmt.Errorf("解析块 %s（%d 字节）失败: %w", ref.Hash, ref.Size, err)
	}
	return block.ID, nil
}
