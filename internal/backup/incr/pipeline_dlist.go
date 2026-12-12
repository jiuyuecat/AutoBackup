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
//   - 已处理的变化条目用本次切块结果（r.processed 按 Path 升序，二分查找）；
//   - 未变化条目复用上一版本 filelookup，但从索引库按 Key 批量回查完整记录，
//     临时 map 只在本次调用内存活；
//   - 变化条目读取失败被跳过的，不进入新版本。
//
// 未变化条目的记录由 ListLookupRecordsByKeys 按 500 一批取回，meta_json 在
// scan 时即解析成紧凑元数据、原始字符串随即丢弃，避免整列 JSON 常驻内存。
// 未变化条目引用的 blockset 先按 ID 去重，再一次性批量读取块信息，避免为
// 每个文件单独查询。批量结果只在本次调用内使用。
func (r *run) buildFileList(ctx context.Context) ([]volume.FileListRecord, int64, int64, error) {
	// 批量回查未变化文件的索引记录（内部按 500 分批），建临时按 Path 索引
	// 的 map；生成清单结束即释放，不再全程常驻。
	batch, err := r.db.ListLookupRecordsByKeys(ctx, r.unchangedKeys)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("批量读取未变化文件的索引记录失败: %w", err)
	}
	previousByPath := make(map[string]index.LookupRecord, len(batch))
	for _, lookup := range batch {
		if lookup != nil {
			previousByPath[lookup.Path] = *lookup
		}
	}

	// 第一遍只收集未变化条目的 blockset ID；已处理的变化条目与读取失败的
	// 变化文件不参与批量查询。
	blocksetIDs := make([]int64, 0)
	seen := make(map[int64]struct{})
	for _, entry := range r.current {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		if r.findProcessed(entry.Path) != nil || r.isChangedPath(entry.Path) {
			continue
		}
		lookup, ok := previousByPath[entry.Path]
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

		if pf := r.findProcessed(entry.Path); pf != nil {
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

		if r.isChangedPath(entry.Path) {
			// 读取失败的变化文件：已经记录 warning，不进入新版本。
			continue
		}

		lookup, ok := previousByPath[entry.Path]
		if !ok {
			return nil, 0, 0, fmt.Errorf("索引库缺少未变化文件 %s 的记录，无法生成新版本", entry.Path)
		}
		record, err := recordFromLookupRecord(lookup, blocksets)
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
//
// 这是保留完整 filelookup 的入口（供测试与逐条参考实现使用）；生产路径
// buildFileList 走 recordFromLookupRecord，语义完全一致。
func recordFromPrevious(lookup index.FileLookup, blocksets map[int64]*index.BlockSetContent) (volume.FileListRecord, error) {
	var meta fsutil.Meta
	if lookup.MetaJSON != "" {
		if err := json.Unmarshal([]byte(lookup.MetaJSON), &meta); err != nil {
			return volume.FileListRecord{}, fmt.Errorf("解析文件 %s 的元数据失败: %w", lookup.Path, err)
		}
	}
	return buildRecordFromLookup(lookup.Path, lookup.Type, lookup.Size, lookup.MtimeNS,
		lookup.LinkTarget, lookup.BlocksetID, meta, blocksets)
}

// recordFromLookupRecord 是 recordFromPrevious 的紧凑元数据版本：meta_json
// 已在 scan 时解析并丢弃原始字符串，这里只消费结构化的元数据。输出必须与
// recordFromPrevious 逐字段一致。
func recordFromLookupRecord(lookup index.LookupRecord, blocksets map[int64]*index.BlockSetContent) (volume.FileListRecord, error) {
	return buildRecordFromLookup(lookup.Path, lookup.Type, lookup.Size, lookup.MtimeNS,
		lookup.LinkTarget, lookup.BlocksetID, lookup.Meta, blocksets)
}

// buildRecordFromLookup 是两条读取路径共享的记录重建逻辑，保证输出一致。
func buildRecordFromLookup(path, typ string, size, mtimeNS int64, linkTarget string,
	blocksetID int64, meta fsutil.Meta, blocksets map[int64]*index.BlockSetContent,
) (volume.FileListRecord, error) {
	record := volume.FileListRecord{
		Path:       path,
		Type:       typ,
		Size:       size,
		MtimeNS:    mtimeNS,
		Mode:       meta.Mode,
		Attrs:      meta.Attrs,
		UID:        meta.UID,
		GID:        meta.GID,
		LinkTarget: linkTarget,
	}
	if record.LinkTarget == "" {
		record.LinkTarget = meta.LinkTarget
	}
	if typ != "file" {
		record.Size = 0
		return record, nil
	}
	if blocksetID == 0 {
		if size > 0 {
			return volume.FileListRecord{}, fmt.Errorf(
				"索引库中非空文件 %s（%d 字节）缺少 blockset", path, size)
		}
		return record, nil
	}

	content, ok := blocksets[blocksetID]
	if !ok {
		// 与 GetBlockSet 的 ErrNotFound 错误链保持一致。
		return volume.FileListRecord{}, fmt.Errorf("读取文件 %s 的块序列失败: 块序列 %d: %w",
			path, blocksetID, index.ErrNotFound)
	}
	blockSet := content.BlockSet
	if blockSet.Length != size {
		return volume.FileListRecord{}, fmt.Errorf(
			"索引库中文件 %s 的大小 %d 与块序列长度 %d 不一致", path, size, blockSet.Length)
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
			"索引库中文件 %s 的块序列长度为 %d 但没有块记录", path, blockSet.Length)
	case 1:
		record.BlockHash = content.Entries[0].Block.Hash
		return record, nil
	default:
		return volume.FileListRecord{}, fmt.Errorf(
			"索引库中文件 %s 有 %d 个数据块但缺少 blocklist", path, len(content.Entries))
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

// commitPreloadDisabledForTest 由测试注入，用于构造“逐条查询”的串行参考
// 路径，与批量预加载路径做逐字节等价比较。生产路径恒为 false。
var commitPreloadDisabledForTest bool

// SetCommitPreloadDisabledForTest 控制 commitFileSet 是否跳过批量预加载
// （查询仍会走单条 DAO 兜底），仅供测试使用。
func SetCommitPreloadDisabledForTest(disabled bool) { commitPreloadDisabledForTest = disabled }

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

	// 循环内逐行执行的四条语句一次性预编译，省掉每条 SQL 的解析开销；
	// 纯插入表走多 VALUES 批量写入，见 ensureBlockSet 与下方的
	// InsertFileSetEntries。语句在事务结束时由 defer 关闭。
	stmts, err := index.PrepareCommitStmts(ctx, tx)
	if err != nil {
		return err
	}
	defer func() { _ = stmts.Close() }()

	cache, err := r.preloadCommitKeys(ctx, tx, stmts)
	if err != nil {
		return err
	}

	for _, pf := range r.processed {
		fileID, err := r.ensureFileLookup(ctx, tx, stmts, cache, pf)
		if err != nil {
			return err
		}
		r.fileIDs[pf.entry.Path] = fileID
	}
	// 变化条目的 ID 已全部回填到 fileIDs：processed 之后只被上面这个循环
	// 使用（findProcessed 在 buildFileList 阶段已完成），立即释放，避免几十万
	// 条 pendingFile 及其 FileContent/块引用常驻到事务提交结束。
	r.processed = nil
	// 提交缓存里的批量命中结果同样只服务于上面的 ensureFileLookup/ensureBlockSet；
	// 后续只按 records 写 filesetentry，提前置 nil 让大 map 在批量插入前可回收。
	cache.blockSets = nil
	cache.fileLookups = nil
	cache.blocksetIDByFile = nil
	cache.preloadedBS = nil
	cache.preloadedFL = nil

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

	// filesetentry 用的是已存在的 fileID，不依赖批量 insert 的
	// last_insert_rowid：先完整校验并收集 ID，再一次批量写入，语义与逐条
	// 插入完全一致（任一 ID 为 0 或批量失败都整体回滚）。
	fileIDs := make([]int64, 0, len(records))
	for _, record := range records {
		fileID := r.fileIDs[record.Path]
		if fileID == 0 {
			return fmt.Errorf("内部错误：文件 %s 缺少索引记录，无法加入版本", record.Path)
		}
		fileIDs = append(fileIDs, fileID)
	}
	// fileIDs 已按 records 顺序取齐，r.fileIDs 之后不再被读取（它是与清单
	// 同规模的大 map），立即释放。
	r.fileIDs = nil
	// records 到此已无消费者（后续只写 filesetentry 与提交事务）；清零底层
	// 数组可释放每条记录里 BlockLists 等大对象的引用，避免它们在提交事务
	// 期间继续占堆。调用方在本函数返回后不再读取 records。
	clear(records)
	if err := tx.InsertFileSetEntries(ctx, fileset.ID, fileIDs); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交版本失败: %w", err)
	}
	committed = true
	// fileset 事务已提交，dlist 的卷记录已在索引库中。
	r.journal.remove(dlist.Name)
	return nil
}

// commitCache 保存本次提交的两阶段批量预查询命中结果。
//
// blockset 在阶段一按 (full_hash,length) 预取并建好，filelookup 的 key 依赖
// blockset 的最终 ID（ensureBlockSet 新建的 blockset ID 只有处理完该阶段后
// 才知道），因此 filelookup 必须在所有 blockset 处理完毕后再按完整 key 预取。
type commitCache struct {
	blockSets   map[index.BlockSetKey]*index.BlockSet
	fileLookups map[index.FileLookupKey]*index.FileLookup

	// blocksetIDByFile 记录阶段一为每个 pendingFile 解析出的 blockset ID，
	// 避免修改 pendingFile 结构体（pipeline.go 不在本次改动范围内）。
	blocksetIDByFile map[*pendingFile]int64

	// preloadedBS / preloadedFL 记录本批批量查询覆盖过的所有 key。由于提交
	// 在单写事务中串行执行，批量查询未命中即等价于 Find* 返回 ErrNotFound；
	// 后续 ensure* 可直接插入，避免再次逐条查询。未覆盖的 key（例如测试中
	// 禁用预加载时）仍走单条 DAO 兜底。
	preloadedBS map[index.BlockSetKey]struct{}
	preloadedFL map[index.FileLookupKey]struct{}
}

// preloadCommitKeys 在独立的两阶段中批量取回所有可能命中的索引记录：
//  1. 第一阶段只按内容指纹 (full_hash,length) 预取 blockset——此时无需知道 ID；
//  2. 本次运行的 ensureBlockSet 已把新 blockset 的 ID 回填到 pf，随后按完整
//     (path,type,blockset_id,meta_hash) 四元组批量预取 filelookup。
//
// 批量预查询覆盖了所有 key：命中直接复用，未命中等价于 Find* 返回
// ErrNotFound（单写事务中无并发写入），因此查询次数从每文件两次降为每批
// 最多两次。测试禁用预加载时仍走单条 DAO 兜底，语义与逐条查询完全一致。
func (r *run) preloadCommitKeys(ctx context.Context, tx *index.Tx, stmts *index.CommitStmts) (*commitCache, error) {
	cache := &commitCache{
		blockSets:        make(map[index.BlockSetKey]*index.BlockSet),
		fileLookups:      make(map[index.FileLookupKey]*index.FileLookup),
		blocksetIDByFile: make(map[*pendingFile]int64, len(r.processed)),
		preloadedBS:      make(map[index.BlockSetKey]struct{}),
		preloadedFL:      make(map[index.FileLookupKey]struct{}),
	}
	if commitPreloadDisabledForTest {
		return cache, nil
	}

	// 阶段一：blockset 的 key 只依赖内容指纹，与 ID 无关，先批量预取。
	bsKeys := make([]index.BlockSetKey, 0, len(r.processed))
	for _, pf := range r.processed {
		if pf.entry.Meta.Type == "file" && pf.content.Length > 0 {
			bsKeys = append(bsKeys, index.BlockSetKey{
				FullHash: pf.content.FullHash, Length: pf.content.Length,
			})
		}
	}
	blockSets, err := tx.ListBlockSetsByKeys(ctx, bsKeys)
	if err != nil {
		return nil, err
	}
	cache.blockSets = blockSets
	for _, key := range bsKeys {
		cache.preloadedBS[key] = struct{}{}
	}

	// 先处理所有 blockset，让新建的 ID 回填到 pf；这是 filelookup key 的
	// 前置依赖（blockset_id），必须在预取 filelookup 之前完成。
	for _, pf := range r.processed {
		if pf.entry.Meta.Type != "file" || pf.content.Length == 0 {
			continue
		}
		if _, err := r.ensureBlockSet(ctx, tx, stmts, cache, pf); err != nil {
			return nil, err
		}
	}
	// 阶段一覆盖了全部“有内容文件”的 blockset key（命中或新建都写入了
	// cache.blockSets），commit 阶段再调 ensureBlockSet 必然命中该 map，
	// preloadedBS 不再被读取，立即释放。
	cache.preloadedBS = nil

	// 阶段二：blockset_id 已确定，按完整四元组批量预取 filelookup。
	flKeys := make([]index.FileLookupKey, 0, len(r.processed))
	for _, pf := range r.processed {
		entry := pf.entry
		var blocksetID int64
		if entry.Meta.Type == "file" && pf.content.Length > 0 {
			blocksetID = cache.blocksetIDByFile[pf]
		}
		flKeys = append(flKeys, index.FileLookupKey{
			Path: entry.Path, Type: entry.Meta.Type, BlocksetID: blocksetID, MetaHash: entry.MetaHash,
		})
	}
	lookups, err := tx.ListFileLookupsByKeys(ctx, flKeys)
	if err != nil {
		return nil, err
	}
	cache.fileLookups = lookups
	for _, key := range flKeys {
		cache.preloadedFL[key] = struct{}{}
	}
	return cache, nil
}

// ensureFileLookup 复用或插入 filelookup，返回文件 ID。
//
// 空文件不建 blockset：没有块引用，filelookup.blockset_id 为 NULL（0），
// 恢复时直接创建空文件；这也避免产生无人引用的 length=0 blockset 行。
func (r *run) ensureFileLookup(ctx context.Context, tx *index.Tx, stmts *index.CommitStmts, cache *commitCache, pf *pendingFile) (int64, error) {
	entry := pf.entry
	var blocksetID int64
	if entry.Meta.Type == "file" && pf.content.Length > 0 {
		id, err := r.ensureBlockSet(ctx, tx, stmts, cache, pf)
		if err != nil {
			return 0, err
		}
		blocksetID = id
	}

	size := entry.Meta.Size
	if entry.Meta.Type == "file" {
		size = pf.content.Length
	}
	// MetaJSON 只在写入索引库时需要，由 Meta 现场序列化（与扫描阶段生成
	// MetaHash 用的是同一个 core.MetaJSON），避免把长字符串随扫描结果常驻内存。
	metaJSON, _, err := core.MetaJSON(entry.Meta)
	if err != nil {
		return 0, fmt.Errorf("编码文件 %s 的元数据失败: %w", entry.Path, err)
	}
	lookup := &index.FileLookup{
		Path:       entry.Path,
		Type:       entry.Meta.Type,
		Size:       size,
		MtimeNS:    entry.Meta.MtimeNS,
		MetaHash:   entry.MetaHash,
		MetaJSON:   metaJSON,
		BlocksetID: blocksetID,
		LinkTarget: entry.Meta.LinkTarget,
	}
	key := lookup.Key()

	// 先查内存预加载结果；命中直接复用。
	if found, ok := cache.fileLookups[key]; ok && found != nil {
		return found.ID, nil
	}
	// 该 key 已被批量查询覆盖但未命中：单写事务中不存在并发写入，等价于
	// FindFileLookup 返回 ErrNotFound，直接插入，避免再次逐条查询。
	if _, preloaded := cache.preloadedFL[key]; !preloaded {
		found, err := stmts.FindFileLookup(ctx, lookup.Path, lookup.Type, lookup.BlocksetID, lookup.MetaHash)
		if err == nil {
			cache.fileLookups[key] = found
			return found.ID, nil
		}
		if !errors.Is(err, index.ErrNotFound) {
			return 0, err
		}
	}
	if err := stmts.InsertFileLookup(ctx, lookup); err != nil {
		return 0, err
	}
	cache.fileLookups[key] = lookup
	return lookup.ID, nil
}

// ensureBlockSet 按 (full_hash,length) 复用或创建 blockset，并写入块顺序与
// blocklisthash。所有数据块此时必须已经封卷并提交（最后一个卷在写 dlist 前封存）。
//
// 新建 blockset 时，数据块与 blocklist 哈希按 blockset 维度聚合后批量写入，
// 避免为每个块执行一条 INSERT；查询/插入 blockset 本身复用预编译语句。
func (r *run) ensureBlockSet(ctx context.Context, tx *index.Tx, stmts *index.CommitStmts, cache *commitCache, pf *pendingFile) (int64, error) {
	content := pf.content
	if content.Length > 0 && len(content.Blocks) == 0 {
		return 0, fmt.Errorf("文件 %s 的内容长度 %d 与块数 0 不一致",
			pf.entry.Path, content.Length)
	}
	if len(content.Blocks) > 1 && len(content.BlockLists) == 0 {
		return 0, fmt.Errorf("文件 %s 有 %d 个数据块但缺少 blocklist",
			pf.entry.Path, len(content.Blocks))
	}

	key := index.BlockSetKey{FullHash: content.FullHash, Length: content.Length}
	// 先查内存预加载结果；命中直接复用。
	if found, ok := cache.blockSets[key]; ok && found != nil {
		cache.blocksetIDByFile[pf] = found.ID
		return found.ID, nil
	}
	// 该 key 已被批量查询覆盖但未命中：单写事务中不存在并发写入，等价于
	// FindBlockSet 返回 ErrNotFound，直接新建；未覆盖的 key 走单条 DAO 兜底。
	var blockSet *index.BlockSet
	if _, preloaded := cache.preloadedBS[key]; !preloaded {
		var err error
		blockSet, err = stmts.FindBlockSet(ctx, content.FullHash, content.Length)
		if err == nil {
			cache.blockSets[key] = blockSet
			cache.blocksetIDByFile[pf] = blockSet.ID
			return blockSet.ID, nil
		}
		if !errors.Is(err, index.ErrNotFound) {
			return 0, err
		}
	}

	blockSet = &index.BlockSet{Length: content.Length, FullHash: content.FullHash}
	if err := stmts.InsertBlockSet(ctx, blockSet); err != nil {
		return 0, err
	}
	cache.blockSets[key] = blockSet
	cache.blocksetIDByFile[pf] = blockSet.ID

	// 先解析全部块 ID（可能回退到 FindBlock 查询），再按 blockset 维度批量
	// 插入，保证字段顺序与逐条插入完全一致。
	entries := make([]index.BlockSetEntry, 0, len(content.Blocks))
	for idx, ref := range content.Blocks {
		blockID, err := r.resolveBlockID(ctx, tx, ref)
		if err != nil {
			return 0, err
		}
		entries = append(entries, index.BlockSetEntry{
			BlockSetID: blockSet.ID,
			Idx:        idx,
			BlockID:    blockID,
		})
	}
	if err := tx.InsertBlockSetEntries(ctx, entries); err != nil {
		return 0, err
	}

	hashes := make([]index.BlockListHash, 0, len(content.BlockLists))
	for idx, list := range content.BlockLists {
		hashes = append(hashes, index.BlockListHash{
			BlockSetID: blockSet.ID,
			Idx:        idx,
			Hash:       list.Ref.Hash,
		})
	}
	if err := tx.InsertBlockListHashes(ctx, hashes); err != nil {
		return 0, err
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
