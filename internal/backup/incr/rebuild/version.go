package rebuild

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

// versionBatchSize 控制每个索引事务处理的清单条目数。块内容读取发生在
// 事务之外，避免长时间持有 SQLite 写事务。
const versionBatchSize = 256

// preparedBlock 是一个已解析到 block 表 ID 的数据块。
type preparedBlock struct {
	hash string
	size int64
	id   int64
}

// preparedFile 是可在不访问卷/数据库的情况下写入索引库的一个条目。
type preparedFile struct {
	path       string
	typ        string
	size       int64
	mtimeNS    int64
	metaJSON   string
	metaHash   string
	linkTarget string

	blocks     []preparedBlock
	listHashes []string
	fullHash   string
	hasBlocks  bool
}

// blockSetKey 对应 blockset 表唯一键 (full_hash,length)。
type blockSetKey struct {
	fullHash string
	length   int64
}

// fullHashKey 是单次重建运行内 full_hash 缓存的键：blocklist 哈希序列 +
// 文件大小。相同内容出现在多个版本时，清单记录的哈希序列与大小一致。
type fullHashKey struct {
	listHashes string
	size       int64
}

// makeFullHashKey 用 blocklist 哈希序列与文件大小构造缓存键。
func makeFullHashKey(record volume.FileListRecord) fullHashKey {
	return fullHashKey{
		listHashes: strings.Join(record.BlockLists, "\x00"),
		size:       record.Size,
	}
}

// fullHashComputeHook 在真正读取数据块计算 full_hash 前调用；仅本包测试
// 用于确认同一内容只计算一次。
var fullHashComputeHook func()

// rebuildVersion 重建一个 dlist 版本：先写 files 卷与 fileset，再分批写入
// 文件记录、块序列与版本条目。
func (r *runner) rebuildVersion(dl *dlistVolume) error {
	if err := r.ctx.Err(); err != nil {
		return cancelError(err)
	}

	full, err := volume.ReadFileList(dl.path)
	if err != nil {
		return fmt.Errorf("读取清单卷 %s 失败: %w", dl.name, err)
	}
	if full.Manifest.TaskID != r.opt.taskID {
		return fmt.Errorf("清单卷 %s 的 manifest 任务 ID 为 %q，与任务 %q 不一致",
			dl.name, full.Manifest.TaskID, r.opt.taskID)
	}
	if full.Manifest.Blocksize != r.scan.blocksize {
		return fmt.Errorf("清单卷 %s 的块大小 %d 与其他版本 %d 不一致",
			dl.name, full.Manifest.Blocksize, r.scan.blocksize)
	}
	if full.Manifest.HashAlgorithm != r.scan.hashAlgorithm ||
		full.Manifest.Compression != r.scan.compression {
		return fmt.Errorf("清单卷 %s 的哈希/压缩配置与索引库不一致", dl.name)
	}
	timestamp := full.FileSet.Timestamp
	if timestamp == "" {
		return fmt.Errorf("清单卷 %s 的 fileset.timestamp 为空", dl.name)
	}

	createdAt := full.Manifest.CreatedAt
	if createdAt == "" {
		createdAt = timestamp
	}

	// 统计与文件头核对，不阻止重建但给出警告。
	var fileCount, totalSize int64
	for _, record := range full.Files {
		if record.Type != "file" {
			continue
		}
		fileCount++
		if record.Size > 0 {
			totalSize += record.Size
		}
	}
	if fileCount != full.FileSet.FileCount {
		r.warn("清单卷 %s 的 file_count 为 %d，与 filelist 中 %d 个文件条目不一致",
			dl.name, full.FileSet.FileCount, fileCount)
	}
	if totalSize != full.FileSet.TotalSize {
		r.warn("清单卷 %s 的 total_size 为 %d，与 filelist 文件大小合计 %d 不一致",
			dl.name, full.FileSet.TotalSize, totalSize)
	}

	filesetID, err := r.insertFileSet(dl, full, createdAt, timestamp)
	if err != nil {
		return err
	}

	seen := make(map[int64]bool)
	var entries int64
	for start := 0; start < len(full.Files); start += versionBatchSize {
		if err := r.ctx.Err(); err != nil {
			return cancelError(err)
		}
		end := start + versionBatchSize
		if end > len(full.Files) {
			end = len(full.Files)
		}

		batch := make([]*preparedFile, 0, end-start)
		for _, record := range full.Files[start:end] {
			prepared, err := r.prepareFile(record)
			if err != nil {
				return fmt.Errorf("重建版本 %s 的条目 %q 失败: %w", timestamp, record.Path, err)
			}
			batch = append(batch, prepared)
		}

		inserted, err := r.writeBatch(filesetID, batch, seen)
		if err != nil {
			return err
		}
		entries += inserted
	}

	r.lastFilesetEntries = entries
	r.report.Versions++
	r.report.Files += fileCount
	if r.opt.log != nil {
		r.opt.log.Info("重建版本 %s：%d 个条目（%d 个文件）", timestamp, len(full.Files), fileCount)
	}
	return nil
}

// insertFileSet 写入 dlist 的 files 卷记录与 fileset 行，返回 fileset ID。
func (r *runner) insertFileSet(dl *dlistVolume, full *volume.DList, createdAt, timestamp string) (int64, error) {
	tx, err := r.db.Begin(r.ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	filesVolume := &index.RemoteVolume{
		Name:      dl.name,
		Type:      "files",
		Size:      dl.size,
		Hash:      dl.digest,
		State:     "uploaded",
		CreatedAt: createdAt,
	}
	if err := tx.InsertVolume(r.ctx, filesVolume); err != nil {
		return 0, err
	}

	fileset := &index.FileSet{
		VolumeID:  filesVolume.ID,
		Timestamp: timestamp,
		FileCount: full.FileSet.FileCount,
		TotalSize: full.FileSet.TotalSize,
		IsFull:    full.FileSet.IsFull,
		SourceOS:  full.Manifest.SourceOS,
	}
	if err := tx.InsertFileSet(r.ctx, fileset); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交版本 %s 的 fileset 失败: %w", timestamp, err)
	}
	committed = true
	return fileset.ID, nil
}

// prepareFile 把一条 filelist 记录解析为可写库的结构；块内容读取与
// full_hash 计算都在事务之外完成。
func (r *runner) prepareFile(record volume.FileListRecord) (*preparedFile, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, cancelError(err)
	}
	if record.Path == "" {
		return nil, errors.New("清单条目缺少 path")
	}

	switch record.Type {
	case "file":
		return r.prepareFileEntry(record)
	case "dir", "symlink":
		if record.BlockHash != "" || len(record.BlockLists) > 0 {
			r.warn("清单条目 %s（%s）带有块引用，已忽略", record.Path, record.Type)
		}
		linkTarget := ""
		if record.Type == "symlink" {
			linkTarget = record.LinkTarget
		}
		meta := fsutil.Meta{
			Type:       record.Type,
			Size:       0,
			MtimeNS:    record.MtimeNS,
			Mode:       record.Mode,
			Attrs:      record.Attrs,
			UID:        record.UID,
			GID:        record.GID,
			LinkTarget: linkTarget,
		}
		metaJSON, metaHash, err := core.MetaJSON(meta)
		if err != nil {
			return nil, err
		}
		return &preparedFile{
			path:       record.Path,
			typ:        record.Type,
			size:       0,
			mtimeNS:    record.MtimeNS,
			metaJSON:   metaJSON,
			metaHash:   metaHash,
			linkTarget: linkTarget,
		}, nil
	default:
		return nil, fmt.Errorf("清单条目的类型 %q 无效（应为 file/dir/symlink）", record.Type)
	}
}

// prepareFileEntry 处理普通文件：空文件无 blockset；单块文件 full_hash 等于
// 块哈希；多块文件按 blocklist 顺序读取数据块重算完整 SHA256。
func (r *runner) prepareFileEntry(record volume.FileListRecord) (*preparedFile, error) {
	if record.Size < 0 {
		return nil, fmt.Errorf("文件大小 %d 无效", record.Size)
	}

	meta := fsutil.Meta{
		Type:       "file",
		Size:       record.Size,
		MtimeNS:    record.MtimeNS,
		Mode:       record.Mode,
		Attrs:      record.Attrs,
		UID:        record.UID,
		GID:        record.GID,
		LinkTarget: "",
	}
	metaJSON, metaHash, err := core.MetaJSON(meta)
	if err != nil {
		return nil, err
	}
	prepared := &preparedFile{
		path:     record.Path,
		typ:      "file",
		size:     record.Size,
		mtimeNS:  record.MtimeNS,
		metaJSON: metaJSON,
		metaHash: metaHash,
	}

	if record.Size == 0 {
		if record.BlockHash != "" || len(record.BlockLists) > 0 {
			r.warn("空文件 %s 在清单中带有块引用，已忽略", record.Path)
		}
		return prepared, nil
	}

	if record.BlockHash != "" && len(record.BlockLists) > 0 {
		return nil, errors.New("同时包含 blockhash 和 blocklists")
	}
	if record.BlockHash != "" {
		if !validBlockHash(record.BlockHash) {
			return nil, fmt.Errorf("块哈希 %q 不是合法的 base64url(SHA256)", record.BlockHash)
		}
		if record.Size > r.scan.blocksize {
			return nil, fmt.Errorf("单块文件大小 %d 超过块大小 %d",
				record.Size, r.scan.blocksize)
		}
		id, err := r.resolveBlock(blockKey{hash: record.BlockHash, size: record.Size})
		if err != nil {
			return nil, err
		}
		prepared.blocks = []preparedBlock{{hash: record.BlockHash, size: record.Size, id: id}}
		prepared.fullHash = record.BlockHash
		prepared.hasBlocks = true
		return prepared, nil
	}

	if len(record.BlockLists) == 0 {
		return nil, errors.New("非空文件缺少 blockhash 与 blocklists")
	}
	if err := r.prepareMultiBlock(prepared, record); err != nil {
		return nil, err
	}
	return prepared, nil
}

// prepareMultiBlock 解析 blocklist 并读取全部数据块，得到块顺序与 full_hash。
//
// blocklist 内容为若干 32 字节块哈希顺序拼接；dindex 的 list/<hash> 条目就是
// 原始内容。若某个 list 条目缺失（例如 dindex 损坏），退化为从 dblock 读取
// 该 blocklist 块。所有读取到的块都由 blockReader 校验 SHA256。
func (r *runner) prepareMultiBlock(prepared *preparedFile, record volume.FileListRecord) error {
	blocksize := r.scan.blocksize
	expected := int((record.Size-1)/blocksize + 1)
	if int64(expected) > 1<<40 {
		return fmt.Errorf("文件块数 %d 过多，拒绝重建", expected)
	}
	totalBytes := int64(32) * int64(expected)

	// blocklist 块按 blocksize 切分原始哈希流，单个块的长度不一定等于 32 的
	// 倍数（blocksize 可以小于或不是 32 的倍数），因此必须先把所有 list 内容
	// 按顺序拼接，再按 32 字节切出数据块哈希。
	rawHashes := make([]byte, 0, totalBytes)
	for idx, listHash := range record.BlockLists {
		if !validBlockHash(listHash) {
			return fmt.Errorf("第 %d 个 blocklist 哈希 %q 不是合法的 base64url(SHA256)", idx, listHash)
		}

		start := int64(idx) * blocksize
		if start >= totalBytes {
			return fmt.Errorf("第 %d 个 blocklist 超出数据块哈希序列", idx)
		}
		listSize := blocksize
		if remain := totalBytes - start; remain < listSize {
			listSize = remain
		}

		// blocklist 块本身也必须在 block 表中存在，恢复/verify 会按
		// (hash,size) 查找它。
		if _, err := r.resolveBlock(blockKey{hash: listHash, size: listSize}); err != nil {
			return fmt.Errorf("第 %d 个 blocklist: %w", idx, err)
		}

		content, ok := r.scan.lists[listHash]
		if !ok {
			data, err := r.readBlockContent(blockKey{hash: listHash, size: listSize})
			if err != nil {
				return fmt.Errorf("第 %d 个 blocklist 块 %s 无法读取: %w", idx, listHash, err)
			}
			content = data
		}
		if int64(len(content)) != listSize {
			return fmt.Errorf("第 %d 个 blocklist 块 %s 内容长度为 %d，期望 %d",
				idx, listHash, len(content), listSize)
		}
		rawHashes = append(rawHashes, content...)
		prepared.listHashes = append(prepared.listHashes, listHash)
	}

	if int64(len(rawHashes)) != totalBytes {
		return fmt.Errorf("blocklist 拼接长度为 %d，期望 %d", len(rawHashes), totalBytes)
	}
	if len(rawHashes)%sha256.Size != 0 {
		return fmt.Errorf("blocklist 拼接长度 %d 不是 32 的倍数", len(rawHashes))
	}
	dataHashes := make([]string, 0, expected)
	for offset := 0; offset < len(rawHashes); offset += sha256.Size {
		dataHashes = append(dataHashes,
			base64.RawURLEncoding.EncodeToString(rawHashes[offset:offset+sha256.Size]))
	}
	if len(dataHashes) != expected {
		return fmt.Errorf("blocklist 解析出 %d 个数据块，按文件大小应为 %d 个",
			len(dataHashes), expected)
	}

	key := makeFullHashKey(record)
	cachedHash, cached := r.fullHashes[key]
	if !cached && fullHashComputeHook != nil {
		fullHashComputeHook()
	}

	blocks := make([]preparedBlock, expected)
	hasher := sha256.New()
	for i, hash := range dataHashes {
		size := blocksize
		if i == expected-1 {
			size = record.Size - int64(i)*blocksize
		}
		id, err := r.resolveBlock(blockKey{hash: hash, size: size})
		if err != nil {
			return fmt.Errorf("第 %d 个数据块: %w", i, err)
		}
		if !cached {
			data, err := r.readBlockContent(blockKey{hash: hash, size: size})
			if err != nil {
				return fmt.Errorf("第 %d 个数据块: %w", i, err)
			}
			_, _ = hasher.Write(data)
		}
		blocks[i] = preparedBlock{hash: hash, size: size, id: id}
	}

	prepared.blocks = blocks
	if cached {
		prepared.fullHash = cachedHash
	} else {
		prepared.fullHash = base64.RawURLEncoding.EncodeToString(hasher.Sum(nil))
		r.fullHashes[key] = prepared.fullHash
	}
	prepared.hasBlocks = true
	return nil
}

// writeBatch 在一个事务中写入一批文件记录、块序列与版本条目。
func (r *runner) writeBatch(filesetID int64, batch []*preparedFile, seen map[int64]bool) (int64, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, cancelError(err)
	}

	tx, err := r.db.Begin(r.ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var inserted int64
	for _, file := range batch {
		if err := r.ctx.Err(); err != nil {
			return 0, cancelError(err)
		}

		var blocksetID int64
		if file.hasBlocks {
			blocksetID, err = r.ensureBlockSet(tx, file)
			if err != nil {
				return 0, err
			}
		}
		fileID, err := r.ensureFileLookup(tx, file, blocksetID)
		if err != nil {
			return 0, err
		}
		if seen[fileID] {
			r.warn("版本 %d 中的条目 %q 重复，已跳过多余记录", filesetID, file.path)
			continue
		}
		if err := tx.InsertFileSetEntry(r.ctx, filesetID, fileID); err != nil {
			return 0, err
		}
		seen[fileID] = true
		inserted++
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交版本条目失败: %w", err)
	}
	committed = true
	return inserted, nil
}

// ensureBlockSet 按 (full_hash,length) 复用或创建 blockset，并写入数据块顺序
// 与 blocklist 哈希顺序。
func (r *runner) ensureBlockSet(tx *index.Tx, file *preparedFile) (int64, error) {
	key := blockSetKey{fullHash: file.fullHash, length: file.size}
	if id, ok := r.blockSets[key]; ok {
		return id, nil
	}

	existing, err := tx.FindBlockSet(r.ctx, file.fullHash, file.size)
	if err == nil {
		r.blockSets[key] = existing.ID
		return existing.ID, nil
	}
	if !errors.Is(err, index.ErrNotFound) {
		return 0, err
	}

	blockSet := &index.BlockSet{Length: file.size, FullHash: file.fullHash}
	if err := tx.InsertBlockSet(r.ctx, blockSet); err != nil {
		return 0, err
	}
	for idx, block := range file.blocks {
		if err := tx.InsertBlockSetEntry(r.ctx, blockSet.ID, idx, block.id); err != nil {
			return 0, err
		}
	}
	for idx, hash := range file.listHashes {
		if err := tx.InsertBlockListHash(r.ctx, blockSet.ID, idx, hash); err != nil {
			return 0, err
		}
	}
	r.blockSets[key] = blockSet.ID
	return blockSet.ID, nil
}

// ensureFileLookup 按 (path,type,blockset_id,meta_hash) 复用或插入文件记录。
func (r *runner) ensureFileLookup(tx *index.Tx, file *preparedFile, blocksetID int64) (int64, error) {
	lookup := &index.FileLookup{
		Path:       file.path,
		Type:       file.typ,
		Size:       file.size,
		MtimeNS:    file.mtimeNS,
		MetaHash:   file.metaHash,
		MetaJSON:   file.metaJSON,
		BlocksetID: blocksetID,
		LinkTarget: file.linkTarget,
	}

	existing, err := tx.FindFileLookup(r.ctx, lookup.Path, lookup.Type, lookup.BlocksetID, lookup.MetaHash)
	if err == nil {
		return existing.ID, nil
	}
	if !errors.Is(err, index.ErrNotFound) {
		return 0, err
	}
	if err := tx.InsertFileLookup(r.ctx, lookup); err != nil {
		return 0, err
	}
	return lookup.ID, nil
}
