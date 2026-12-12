package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// --------------------------------- blockset ---------------------------------

// commitFileSet 热路径上复用的 SQL。提取为常量，供普通 DAO 与预编译语句共用，
// 保证两者语义完全一致。
const (
	sqlFindBlockSet        = `SELECT id, length, full_hash FROM blockset WHERE full_hash = ? AND length = ?`
	sqlInsertBlockSet      = `INSERT INTO blockset (length, full_hash) VALUES (?, ?)`
	sqlInsertBlockSetEntry = `INSERT INTO blocksetentry (blockset_id, idx, block_id) VALUES (?, ?, ?)`
	sqlInsertBlockListHash = `INSERT INTO blocklisthash (blockset_id, idx, hash) VALUES (?, ?, ?)`
)

// InsertBlockSet 写入块序列并回填 ID。(full_hash, length) 唯一。
func (q *Queries) InsertBlockSet(ctx context.Context, bs *BlockSet) error {
	if bs == nil {
		return errors.New("块序列记录不能为空")
	}
	res, err := q.q.ExecContext(ctx, sqlInsertBlockSet, bs.Length, bs.FullHash)
	if err != nil {
		return fmt.Errorf("写入块序列 %q 失败: %w", bs.FullHash, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("读取块序列 %q 的 ID 失败: %w", bs.FullHash, err)
	}
	bs.ID = id
	return nil
}

// FindBlockSet 按 (full_hash, length) 查找块序列；不存在时返回 ErrNotFound。
func (q *Queries) FindBlockSet(ctx context.Context, fullHash string, length int64) (*BlockSet, error) {
	if findBlockSetHook != nil {
		findBlockSetHook()
	}
	row := q.q.QueryRowContext(ctx, sqlFindBlockSet, fullHash, length)
	bs, err := scanBlockSet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("块序列 %q（长度 %d）: %w", fullHash, length, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("查询块序列 %q 失败: %w", fullHash, err)
	}
	return bs, nil
}

// ListBlockSetsByKeys 一次 IN 查询批量取回匹配 (full_hash, length) 的块序列，
// 返回以二元组为键的 map。这与 blockset 的唯一键语义完全一致。
//
// 每批最多 batchQueryLimit 组，重复 key 会被去重；keys 为空时返回空 map。
// 未命中的 key 不会出现在结果中，调用方按 FindBlockSet 的 ErrNotFound 语义
// 处理。结果指针只在本批查询生命周期内有效。
func (q *Queries) ListBlockSetsByKeys(ctx context.Context, keys []BlockSetKey) (map[BlockSetKey]*BlockSet, error) {
	out := make(map[BlockSetKey]*BlockSet, len(keys))
	unique := uniqueBlockSetKeys(keys)
	for start := 0; start < len(unique); start += batchQueryLimit {
		end := start + batchQueryLimit
		if end > len(unique) {
			end = len(unique)
		}
		if err := q.loadBlockSetsByKeys(ctx, unique[start:end], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (q *Queries) loadBlockSetsByKeys(ctx context.Context, keys []BlockSetKey, out map[BlockSetKey]*BlockSet) error {
	var b strings.Builder
	b.WriteString(`SELECT id, length, full_hash FROM blockset WHERE (full_hash, length) IN (`)
	args := make([]any, 0, len(keys)*2)
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?, ?)`)
		args = append(args, k.FullHash, k.Length)
	}
	b.WriteByte(')')

	rows, err := q.q.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return fmt.Errorf("批量查询块序列失败: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		bs, err := scanBlockSet(rows)
		if err != nil {
			return fmt.Errorf("读取批量块序列失败: %w", err)
		}
		out[bs.Key()] = bs
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("读取批量块序列失败: %w", err)
	}
	return nil
}

// uniqueBlockSetKeys 去重并保持首次出现的顺序，便于按批切片。
func uniqueBlockSetKeys(keys []BlockSetKey) []BlockSetKey {
	seen := make(map[BlockSetKey]struct{}, len(keys))
	unique := make([]BlockSetKey, 0, len(keys))
	for _, k := range keys {
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		unique = append(unique, k)
	}
	return unique
}

// GetBlockSet 按 ID 读取块序列；不存在时返回 ErrNotFound。
func (q *Queries) GetBlockSet(ctx context.Context, id int64) (*BlockSet, error) {
	row := q.q.QueryRowContext(ctx, `SELECT id, length, full_hash FROM blockset WHERE id = ?`, id)
	bs, err := scanBlockSet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("块序列 %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("读取块序列 %d 失败: %w", id, err)
	}
	return bs, nil
}

func scanBlockSet(scanner interface{ Scan(dest ...any) error }) (*BlockSet, error) {
	var bs BlockSet
	if err := scanner.Scan(&bs.ID, &bs.Length, &bs.FullHash); err != nil {
		return nil, err
	}
	return &bs, nil
}

// ------------------------------- blocksetentry -------------------------------

// InsertBlockSetEntry 写入块序列中第 idx 个块（idx 从 0 开始）。
func (q *Queries) InsertBlockSetEntry(ctx context.Context, blocksetID int64, idx int, blockID int64) error {
	_, err := q.q.ExecContext(ctx, sqlInsertBlockSetEntry, blocksetID, idx, blockID)
	if err != nil {
		return fmt.Errorf("写入块序列 %d 的第 %d 个块失败: %w", blocksetID, idx, err)
	}
	return nil
}

// InsertBlockSetEntries 批量写入一个 blockset 的全部数据块，每批最多
// batchInsertLimit 组。调用方应保证 entries 已按 idx 升序且无重复 idx。
// 空列表直接返回 nil；需原子性时调用方应先 Begin 事务。
func (q *Queries) InsertBlockSetEntries(ctx context.Context, entries []BlockSetEntry) error {
	for start := 0; start < len(entries); start += batchInsertLimit {
		end := start + batchInsertLimit
		if end > len(entries) {
			end = len(entries)
		}
		batch := entries[start:end]
		values := make([]string, len(batch))
		args := make([]any, 0, len(batch)*3)
		for i, e := range batch {
			values[i] = `(?, ?, ?)`
			args = append(args, e.BlockSetID, e.Idx, e.BlockID)
		}
		query := `INSERT INTO blocksetentry (blockset_id, idx, block_id) VALUES ` + strings.Join(values, ",")
		if _, err := q.q.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("批量写入 %d 个块序列条目失败: %w", len(batch), err)
		}
	}
	return nil
}

// ListBlockSetEntries 返回块序列的全部块，按 idx 升序。
func (q *Queries) ListBlockSetEntries(ctx context.Context, blocksetID int64) ([]BlockSetEntry, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT blockset_id, idx, block_id FROM blocksetentry
		WHERE blockset_id = ? ORDER BY idx`, blocksetID)
	if err != nil {
		return nil, fmt.Errorf("查询块序列 %d 的块失败: %w", blocksetID, err)
	}
	defer func() { _ = rows.Close() }()

	entries := make([]BlockSetEntry, 0)
	for rows.Next() {
		var e BlockSetEntry
		if err := rows.Scan(&e.BlockSetID, &e.Idx, &e.BlockID); err != nil {
			return nil, fmt.Errorf("读取块序列 %d 的块失败: %w", blocksetID, err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取块序列 %d 的块失败: %w", blocksetID, err)
	}
	return entries, nil
}

// ------------------------------- blocklisthash ------------------------------

// InsertBlockListHash 记录 blockset 第 idx 个 blocklist 块的哈希。
func (q *Queries) InsertBlockListHash(ctx context.Context, blocksetID int64, idx int, hash string) error {
	_, err := q.q.ExecContext(ctx, sqlInsertBlockListHash, blocksetID, idx, hash)
	if err != nil {
		return fmt.Errorf("写入块序列 %d 的第 %d 个 blocklist 哈希失败: %w", blocksetID, idx, err)
	}
	return nil
}

// InsertBlockListHashes 批量写入一个 blockset 的全部 blocklist 哈希，每批最多
// batchInsertLimit 组。调用方应保证 hashes 已按 idx 升序且无重复 idx。
// 空列表直接返回 nil；需原子性时调用方应先 Begin 事务。
func (q *Queries) InsertBlockListHashes(ctx context.Context, hashes []BlockListHash) error {
	for start := 0; start < len(hashes); start += batchInsertLimit {
		end := start + batchInsertLimit
		if end > len(hashes) {
			end = len(hashes)
		}
		batch := hashes[start:end]
		values := make([]string, len(batch))
		args := make([]any, 0, len(batch)*3)
		for i, h := range batch {
			values[i] = `(?, ?, ?)`
			args = append(args, h.BlockSetID, h.Idx, h.Hash)
		}
		query := `INSERT INTO blocklisthash (blockset_id, idx, hash) VALUES ` + strings.Join(values, ",")
		if _, err := q.q.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("批量写入 %d 个 blocklist 哈希失败: %w", len(batch), err)
		}
	}
	return nil
}

// ListBlockListHashes 返回块序列的全部 blocklist 哈希，按 idx 升序。
func (q *Queries) ListBlockListHashes(ctx context.Context, blocksetID int64) ([]BlockListHash, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT blockset_id, idx, hash FROM blocklisthash
		WHERE blockset_id = ? ORDER BY idx`, blocksetID)
	if err != nil {
		return nil, fmt.Errorf("查询块序列 %d 的 blocklist 哈希失败: %w", blocksetID, err)
	}
	defer func() { _ = rows.Close() }()

	hashes := make([]BlockListHash, 0)
	for rows.Next() {
		var h BlockListHash
		if err := rows.Scan(&h.BlockSetID, &h.Idx, &h.Hash); err != nil {
			return nil, fmt.Errorf("读取块序列 %d 的 blocklist 哈希失败: %w", blocksetID, err)
		}
		hashes = append(hashes, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取块序列 %d 的 blocklist 哈希失败: %w", blocksetID, err)
	}
	return hashes, nil
}

// ---------------------------------- block -----------------------------------

const blockColumns = `id, hash, size, volume_id`

// InsertBlock 写入块记录并回填 ID。(hash, size) 唯一。
func (q *Queries) InsertBlock(ctx context.Context, b *Block) error {
	if b == nil {
		return errors.New("块记录不能为空")
	}
	res, err := q.q.ExecContext(ctx, `INSERT INTO block (hash, size, volume_id) VALUES (?, ?, ?)`,
		b.Hash, b.Size, b.VolumeID)
	if err != nil {
		return fmt.Errorf("写入块 %q 失败: %w", b.Hash, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("读取块 %q 的 ID 失败: %w", b.Hash, err)
	}
	b.ID = id
	return nil
}

// InsertBlocks 批量写入块记录，每批最多 batchInsertLimit 组，返回与输入
// 顺序一一对应的块 ID 列表，并同时回填 blocks[i].ID。空输入返回空切片。
//
// 实现要点：单条多值 INSERT ... RETURNING id，避免每块一次往返（99 万块
// 时逐条 Exec 是主要瓶颈）。RETURNING 返回的 ID 按 SQLite 实际插入顺序，
// 这里再按升序排列后映射回输入顺序：AUTOINCREMENT 保证后插入的行 rowid
// 严格更大，因此升序即插入顺序，与逐条 InsertBlock 的 ID 分配完全一致。
// 每批内 ID 必须互不相同且数量与输入相等，否则视为异常并报错（正常路径
// 不会触发；block 表没有触发器）。
//
// 唯一键 (hash, size) 冲突时整批失败，与逐条写入一样返回错误；需要跨批
// 原子性时调用方应先 Begin 事务。
func (q *Queries) InsertBlocks(ctx context.Context, blocks []Block) ([]int64, error) {
	ids := make([]int64, len(blocks))
	for start := 0; start < len(blocks); start += batchInsertLimit {
		end := start + batchInsertLimit
		if end > len(blocks) {
			end = len(blocks)
		}
		batch := blocks[start:end]
		values := make([]string, len(batch))
		args := make([]any, 0, len(batch)*3)
		for i := range batch {
			values[i] = `(?, ?, ?)`
			args = append(args, batch[i].Hash, batch[i].Size, batch[i].VolumeID)
		}
		query := `INSERT INTO block (hash, size, volume_id) VALUES ` +
			strings.Join(values, ",") + ` RETURNING id`
		batchIDs, err := q.queryBlockIDs(ctx, query, len(batch), args...)
		if err != nil {
			return nil, fmt.Errorf("批量写入 %d 个块失败: %w", len(batch), err)
		}
		copy(ids[start:end], batchIDs)
		for i := range batch {
			batch[i].ID = batchIDs[i]
		}
	}
	return ids, nil
}

// queryBlockIDs 执行 INSERT ... RETURNING id 并返回按插入顺序排列的 ID。
//
// RETURNING 的行顺序不应用作契约，因此这里排序后再做完整性校验：数量必须
// 等于 want，且没有重复 ID。排序后的顺序就是插入顺序（AUTOINCREMENT 单调
// 递增），从而保证与逐条 InsertBlock 的 ID 分配一一对应。
func (q *Queries) queryBlockIDs(ctx context.Context, query string, want int, args ...any) ([]int64, error) {
	rows, err := q.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, want)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("读取插入块的 ID 失败: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("读取插入块的 ID 失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("关闭插入块的 ID 查询失败: %w", err)
	}

	if len(ids) != want {
		return nil, fmt.Errorf("插入 %d 个块但返回 %d 个 ID", want, len(ids))
	}
	slices.Sort(ids)
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			return nil, fmt.Errorf("插入块的 ID 出现重复 %d", ids[i])
		}
	}
	return ids, nil
}

// findBlockHook 由测试注入，用于统计 FindBlock 的调用次数（确认 pipeline
// 预加载后运行期间不再逐块查询）。生产路径为 nil。
var findBlockHook func()

// SetFindBlockHookForTest 注入 FindBlock 调用钩子，仅供测试使用。
// 传入 nil 可清除钩子。
func SetFindBlockHookForTest(hook func()) { findBlockHook = hook }

// FindBlock 按 (hash, size) 查找块记录；不存在时返回 ErrNotFound。
func (q *Queries) FindBlock(ctx context.Context, hash string, size int64) (*Block, error) {
	if findBlockHook != nil {
		findBlockHook()
	}
	row := q.q.QueryRowContext(ctx, `SELECT `+blockColumns+` FROM block
		WHERE hash = ? AND size = ?`, hash, size)
	b, err := scanBlock(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("块 %q（大小 %d）: %w", hash, size, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("查询块 %q 失败: %w", hash, err)
	}
	return b, nil
}

// GetBlock 按 ID 读取块记录；不存在时返回 ErrNotFound。
func (q *Queries) GetBlock(ctx context.Context, id int64) (*Block, error) {
	row := q.q.QueryRowContext(ctx, `SELECT `+blockColumns+` FROM block WHERE id = ?`, id)
	b, err := scanBlock(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("块 %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("读取块 %d 失败: %w", id, err)
	}
	return b, nil
}

// ListBlocksByIDs 一次 IN 查询批量取回指定 ID 的块记录，返回以块 ID 为键的
// map。与 GetBlock 的 (hash,size) 唯一键语义不同，这里直接按主键查。
//
// 每批最多 batchQueryLimit 个 ID；重复 ID 与非正数 ID 会被去重；ids 为空时
// 返回空 map。未命中的 ID 不会出现在结果中，调用方按 GetBlock 的 ErrNotFound
// 语义处理。结果指针只在本批查询生命周期内有效。
func (q *Queries) ListBlocksByIDs(ctx context.Context, ids []int64) (map[int64]*Block, error) {
	out := make(map[int64]*Block, len(ids))
	unique := uniquePositiveIDs(ids)
	for start := 0; start < len(unique); start += batchQueryLimit {
		end := start + batchQueryLimit
		if end > len(unique) {
			end = len(unique)
		}
		if err := q.loadBlocksByIDs(ctx, unique[start:end], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (q *Queries) loadBlocksByIDs(ctx context.Context, ids []int64, out map[int64]*Block) error {
	placeholders, args := inPlaceholders(ids)
	rows, err := q.q.QueryContext(ctx,
		`SELECT `+blockColumns+` FROM block WHERE id IN (`+placeholders+`)`, args...)
	if err != nil {
		return fmt.Errorf("批量查询块记录失败: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		b, err := scanBlock(rows)
		if err != nil {
			return fmt.Errorf("读取批量块记录失败: %w", err)
		}
		out[b.ID] = b
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("读取批量块记录失败: %w", err)
	}
	return nil
}

// ListBlocksByVolume 返回卷内的全部块，按 id 升序。
func (q *Queries) ListBlocksByVolume(ctx context.Context, volumeID int64) ([]Block, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT `+blockColumns+` FROM block
		WHERE volume_id = ? ORDER BY id`, volumeID)
	if err != nil {
		return nil, fmt.Errorf("查询卷 %d 的块列表失败: %w", volumeID, err)
	}
	defer func() { _ = rows.Close() }()

	blocks := make([]Block, 0)
	for rows.Next() {
		b, err := scanBlock(rows)
		if err != nil {
			return nil, fmt.Errorf("读取卷 %d 的块列表失败: %w", volumeID, err)
		}
		blocks = append(blocks, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取卷 %d 的块列表失败: %w", volumeID, err)
	}
	return blocks, nil
}

// UpdateBlockVolume 把块迁移到新卷（compact 场景）；块不存在时返回 ErrNotFound。
func (q *Queries) UpdateBlockVolume(ctx context.Context, blockID, volumeID int64) error {
	res, err := q.q.ExecContext(ctx, `UPDATE block SET volume_id = ? WHERE id = ?`, volumeID, blockID)
	if err != nil {
		return fmt.Errorf("把块 %d 迁移到卷 %d 失败: %w", blockID, volumeID, err)
	}
	if err := checkAffected(res, fmt.Sprintf("块 %d", blockID)); err != nil {
		return err
	}
	return nil
}

// BlockVolumeUpdate 是一条块→目标卷的映射，供小卷合并时批量改写块归属。
type BlockVolumeUpdate struct {
	BlockID  int64
	VolumeID int64
}

// UpdateBlockVolumes 在当前 Queries/Tx 的上下文中批量迁移块到新卷；updates
// 为空时直接返回 nil。这里不新开事务：需要多条更新原子生效时，调用方应先
// DB.Begin，再在返回的 Tx 上调用本方法。块不存在时按 UpdateBlockVolume 的
// ErrNotFound 语义返回，已执行的更新由调用方决定是否回滚。
func (q *Queries) UpdateBlockVolumes(ctx context.Context, updates []BlockVolumeUpdate) error {
	for _, u := range updates {
		res, err := q.q.ExecContext(ctx, `UPDATE block SET volume_id = ? WHERE id = ?`, u.VolumeID, u.BlockID)
		if err != nil {
			return fmt.Errorf("批量迁移块 %d 到卷 %d 失败: %w", u.BlockID, u.VolumeID, err)
		}
		if err := checkAffected(res, fmt.Sprintf("块 %d", u.BlockID)); err != nil {
			return err
		}
	}
	return nil
}

// DeleteBlock 删除块记录；块不存在时返回 ErrNotFound。仍被 blocksetentry
// 引用时删除会失败。
func (q *Queries) DeleteBlock(ctx context.Context, id int64) error {
	res, err := q.q.ExecContext(ctx, `DELETE FROM block WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("删除块 %d 失败: %w", id, err)
	}
	if err := checkAffected(res, fmt.Sprintf("块 %d", id)); err != nil {
		return err
	}
	return nil
}

// deleteBlocksBatchLimit 是批量删除块时单条 SQL 的最大 ID 数，远低于
// SQLite 参数上限，也避免生成的 SQL 过长。
const deleteBlocksBatchLimit = 500

// DeleteBlocksByIDs 批量删除块记录，返回实际删除的行数。不存在的 ID 会被
// 忽略；仍被 blocksetentry 引用时整批删除失败并回滚。调用方应只传入已确认
// 无引用的块（见 ListUnreferencedBlocksByVolume）。
func (q *Queries) DeleteBlocksByIDs(ctx context.Context, ids []int64) (int64, error) {
	unique := uniquePositiveIDs(ids)
	var affected int64
	for start := 0; start < len(unique); start += deleteBlocksBatchLimit {
		end := start + deleteBlocksBatchLimit
		if end > len(unique) {
			end = len(unique)
		}
		placeholders, args := inPlaceholders(unique[start:end])
		res, err := q.q.ExecContext(ctx,
			`DELETE FROM block WHERE id IN (`+placeholders+`)`, args...)
		if err != nil {
			return affected, fmt.Errorf("批量删除块失败: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return affected, fmt.Errorf("读取批量删除块的结果失败: %w", err)
		}
		affected += n
	}
	return affected, nil
}

// ListBlockVolumeNamesByFileSet 返回版本内文件依赖的 dblock 卷名：数据块
// 经 blocksetentry 关联、blocklist 块经 blocklisthash.hash 关联到 block，
// 再取 block.volume_id 对应的卷名。结果去重并按名称升序；只返回
// type='blocks' 的卷。版本不存在或没有任何块引用时返回空切片。
//
// 用于运行前核对“上一版本依赖的卷是否仍在磁盘上”，不判断块内容是否损坏。
func (q *Queries) ListBlockVolumeNamesByFileSet(ctx context.Context, fileSetID int64) ([]string, error) {
	rows, err := q.q.QueryContext(ctx, `
		SELECT v.name
		FROM filesetentry e
		JOIN filelookup f ON f.id = e.file_id
		JOIN blocksetentry be ON be.blockset_id = f.blockset_id
		JOIN block b ON b.id = be.block_id
		JOIN remotevolume v ON v.id = b.volume_id
		WHERE e.fileset_id = ? AND v.type = 'blocks'
		UNION
		SELECT v.name
		FROM filesetentry e
		JOIN filelookup f ON f.id = e.file_id
		JOIN blocklisthash h ON h.blockset_id = f.blockset_id
		JOIN block b ON b.hash = h.hash
		JOIN remotevolume v ON v.id = b.volume_id
		WHERE e.fileset_id = ? AND v.type = 'blocks'
		ORDER BY name`, fileSetID, fileSetID)
	if err != nil {
		return nil, fmt.Errorf("查询版本 %d 依赖的数据卷失败: %w", fileSetID, err)
	}
	defer func() { _ = rows.Close() }()

	names := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("读取版本 %d 依赖的数据卷失败: %w", fileSetID, err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取版本 %d 依赖的数据卷失败: %w", fileSetID, err)
	}
	return names, nil
}

// ListUnreferencedBlocks 返回既不被任何 blocksetentry 引用、也不匹配任何
// blocklisthash.hash 的块，供启动对账移入 deletedblock。仅按 hash 匹配
// blocklisthash，与第 12 节一致。
func (q *Queries) ListUnreferencedBlocks(ctx context.Context) ([]Block, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT b.id, b.hash, b.size, b.volume_id
		FROM block b
		WHERE NOT EXISTS (SELECT 1 FROM blocksetentry e WHERE e.block_id = b.id)
		  AND NOT EXISTS (SELECT 1 FROM blocklisthash h WHERE h.hash = b.hash)
		ORDER BY b.id`)
	if err != nil {
		return nil, fmt.Errorf("查询未引用块失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	blocks := make([]Block, 0)
	for rows.Next() {
		b, err := scanBlock(rows)
		if err != nil {
			return nil, fmt.Errorf("读取未引用块失败: %w", err)
		}
		blocks = append(blocks, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取未引用块失败: %w", err)
	}
	return blocks, nil
}

func scanBlock(scanner interface{ Scan(dest ...any) error }) (*Block, error) {
	var b Block
	if err := scanner.Scan(&b.ID, &b.Hash, &b.Size, &b.VolumeID); err != nil {
		return nil, err
	}
	return &b, nil
}

// ---------------------------- 批量读取块序列内容 ----------------------------

// blockSetBatchLimit 是 IN 查询单批的最大 ID 数，远低于 SQLite 的参数上限，
// 同时避免生成的 SQL 过长。
const blockSetBatchLimit = 500

// GetBlockSetContents 批量读取一组 blockset 的完整块信息，返回以 blockset ID
// 为键的 map。ids 为空时直接返回空 map；非正数 ID 与重复 ID 会被忽略；不存在
// 的 ID 不会出现在结果中，调用方按 GetBlockSet 的 ErrNotFound 语义处理。
//
// 查询次数只与批次数量有关：每批固定执行 blockset、blocklisthash、blocksetentry
// 三条查询，不会随文件数量增长。空块序列没有数据块，跳过 blocksetentry 查询。
func (q *Queries) GetBlockSetContents(ctx context.Context, ids []int64) (map[int64]*BlockSetContent, error) {
	contents := make(map[int64]*BlockSetContent)
	unique := uniquePositiveIDs(ids)
	if len(unique) == 0 {
		return contents, nil
	}

	for start := 0; start < len(unique); start += blockSetBatchLimit {
		end := start + blockSetBatchLimit
		if end > len(unique) {
			end = len(unique)
		}
		if err := q.loadBlockSetContents(ctx, unique[start:end], contents); err != nil {
			return nil, err
		}
	}
	return contents, nil
}

// loadBlockSetContents 读取一批（不超过 blockSetBatchLimit 个）blockset。
func (q *Queries) loadBlockSetContents(ctx context.Context, ids []int64, contents map[int64]*BlockSetContent) error {
	placeholders, args := inPlaceholders(ids)

	rows, err := q.q.QueryContext(ctx,
		`SELECT id, length, full_hash FROM blockset WHERE id IN (`+placeholders+`)`, args...)
	if err != nil {
		return fmt.Errorf("批量读取块序列失败: %w", err)
	}
	for rows.Next() {
		var bs BlockSet
		if err := rows.Scan(&bs.ID, &bs.Length, &bs.FullHash); err != nil {
			_ = rows.Close()
			return fmt.Errorf("批量读取块序列失败: %w", err)
		}
		contents[bs.ID] = &BlockSetContent{BlockSet: bs}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("批量读取块序列失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("关闭块序列批量查询失败: %w", err)
	}

	rows, err = q.q.QueryContext(ctx,
		`SELECT blockset_id, idx, hash FROM blocklisthash
		 WHERE blockset_id IN (`+placeholders+`) ORDER BY blockset_id, idx`, args...)
	if err != nil {
		return fmt.Errorf("批量读取 blocklist 哈希失败: %w", err)
	}
	for rows.Next() {
		var (
			blockSetID int64
			idx        int
			hash       string
		)
		if err := rows.Scan(&blockSetID, &idx, &hash); err != nil {
			_ = rows.Close()
			return fmt.Errorf("批量读取 blocklist 哈希失败: %w", err)
		}
		if content := contents[blockSetID]; content != nil {
			content.ListHashes = append(content.ListHashes, hash)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("批量读取 blocklist 哈希失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("关闭 blocklist 哈希批量查询失败: %w", err)
	}

	// 空块序列没有数据块，不需要查询 blocksetentry。
	entryIDs := make([]int64, 0, len(ids))
	for _, id := range ids {
		if content := contents[id]; content != nil && content.BlockSet.Length > 0 {
			entryIDs = append(entryIDs, id)
		}
	}
	if len(entryIDs) == 0 {
		return nil
	}

	entryPlaceholders, entryArgs := inPlaceholders(entryIDs)
	rows, err = q.q.QueryContext(ctx,
		`SELECT e.blockset_id, e.idx, b.id, b.hash, b.size, b.volume_id
		 FROM blocksetentry e
		 JOIN block b ON b.id = e.block_id
		 WHERE e.blockset_id IN (`+entryPlaceholders+`)
		 ORDER BY e.blockset_id, e.idx`, entryArgs...)
	if err != nil {
		return fmt.Errorf("批量读取块序列条目失败: %w", err)
	}
	for rows.Next() {
		var (
			blockSetID int64
			idx        int
			block      Block
		)
		if err := rows.Scan(&blockSetID, &idx, &block.ID, &block.Hash, &block.Size, &block.VolumeID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("批量读取块序列条目失败: %w", err)
		}
		if content := contents[blockSetID]; content != nil {
			content.Entries = append(content.Entries, BlockSetBlock{Idx: idx, Block: block})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("批量读取块序列条目失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("关闭块序列条目批量查询失败: %w", err)
	}
	return nil
}

// uniquePositiveIDs 过滤非正数 ID 并去重，保持首次出现的顺序。
func uniquePositiveIDs(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique
}

// inPlaceholders 生成 n 个逗号分隔的 ? 以及对应参数。
func inPlaceholders(ids []int64) (string, []any) {
	args := make([]any, len(ids))
	var b strings.Builder
	b.Grow(len(ids) * 2)
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		args[i] = id
	}
	return b.String(), args
}
