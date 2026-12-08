package index

// 本文件提供 P4 保留（retention）与 compact 需要的查询/删除辅助。
//
// 这些方法不改变 schema，也不包含任何业务策略：保留计算在
// internal/backup/incr/retention，卷重写在 internal/backup/incr/compact。
// 与其它 DAO 一样，每个方法同时可用于 *DB 与 *Tx（通过 Queries 内嵌），
// 调用方需要多条语句原子生效时应放在同一个事务中。

import (
	"context"
	"errors"
	"fmt"
)

// ------------------------------ 单行删除辅助 ------------------------------

// DeleteFileLookup 删除一个文件记录；不存在时返回 ErrNotFound。
func (q *Queries) DeleteFileLookup(ctx context.Context, id int64) error {
	res, err := q.q.ExecContext(ctx, `DELETE FROM filelookup WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("删除文件记录 %d 失败: %w", id, err)
	}
	return checkAffected(res, fmt.Sprintf("文件记录 %d", id))
}

// DeleteFileSetEntry 删除版本中的一个文件条目；不存在时返回 ErrNotFound。
func (q *Queries) DeleteFileSetEntry(ctx context.Context, filesetID, fileID int64) error {
	res, err := q.q.ExecContext(ctx, `DELETE FROM filesetentry WHERE fileset_id = ? AND file_id = ?`,
		filesetID, fileID)
	if err != nil {
		return fmt.Errorf("删除版本 %d 的文件条目 %d 失败: %w", filesetID, fileID, err)
	}
	return checkAffected(res, fmt.Sprintf("版本 %d 的文件条目 %d", filesetID, fileID))
}

// DeleteBlockSetEntry 删除块序列中的一个块条目；不存在时返回 ErrNotFound。
func (q *Queries) DeleteBlockSetEntry(ctx context.Context, blocksetID int64, idx int) error {
	res, err := q.q.ExecContext(ctx, `DELETE FROM blocksetentry WHERE blockset_id = ? AND idx = ?`,
		blocksetID, idx)
	if err != nil {
		return fmt.Errorf("删除块序列 %d 的第 %d 个块失败: %w", blocksetID, idx, err)
	}
	return checkAffected(res, fmt.Sprintf("块序列 %d 的第 %d 个块", blocksetID, idx))
}

// DeleteBlockListHash 删除块序列中的一个 blocklist 哈希；不存在时返回 ErrNotFound。
func (q *Queries) DeleteBlockListHash(ctx context.Context, blocksetID int64, idx int) error {
	res, err := q.q.ExecContext(ctx, `DELETE FROM blocklisthash WHERE blockset_id = ? AND idx = ?`,
		blocksetID, idx)
	if err != nil {
		return fmt.Errorf("删除块序列 %d 的第 %d 个 blocklist 哈希失败: %w", blocksetID, idx, err)
	}
	return checkAffected(res, fmt.Sprintf("块序列 %d 的第 %d 个 blocklist 哈希", blocksetID, idx))
}

// DeleteBlocksByVolume 删除卷内全部块记录，返回删除的行数。
//
// 仍被 blocksetentry 引用的块会因外键失败；调用方应先确认这些块都是
// 未引用块（compact 的死亡块）。没有任何块时返回 0 与 nil。
func (q *Queries) DeleteBlocksByVolume(ctx context.Context, volumeID int64) (int64, error) {
	res, err := q.q.ExecContext(ctx, `DELETE FROM block WHERE volume_id = ?`, volumeID)
	if err != nil {
		return 0, fmt.Errorf("删除卷 %d 的块记录失败: %w", volumeID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取卷 %d 的块删除结果失败: %w", volumeID, err)
	}
	return affected, nil
}

// DeleteDeletedBlocksByVolume 删除 deletedblock 中指向指定卷的记录，
// 返回删除的行数。deletedblock 没有外键，卷记录删除后仍可能残留。
func (q *Queries) DeleteDeletedBlocksByVolume(ctx context.Context, volumeID int64) (int64, error) {
	res, err := q.q.ExecContext(ctx, `DELETE FROM deletedblock WHERE volume_id = ?`, volumeID)
	if err != nil {
		return 0, fmt.Errorf("删除已删除块中卷 %d 的记录失败: %w", volumeID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取卷 %d 的已删除块清理结果失败: %w", volumeID, err)
	}
	return affected, nil
}

// InsertDeletedBlockIgnore 写入 deletedblock；相同 (hash,size,volume_id)
// 已存在时忽略，保证重复对账/删除是幂等的。成功写入时回填 ID。
func (q *Queries) InsertDeletedBlockIgnore(ctx context.Context, b *DeletedBlock) error {
	if b == nil {
		return errors.New("已删除块记录不能为空")
	}
	res, err := q.q.ExecContext(ctx, `INSERT INTO deletedblock (hash, size, volume_id)
		VALUES (?, ?, ?)
		ON CONFLICT(hash, size, volume_id) DO NOTHING`, b.Hash, b.Size, b.VolumeID)
	if err != nil {
		return fmt.Errorf("写入已删除块 %q 失败: %w", b.Hash, err)
	}
	if id, err := res.LastInsertId(); err == nil {
		b.ID = id
	}
	return nil
}

// --------------------------------- 引用计数 --------------------------------

// CountFileLookupRefs 返回引用该文件记录的 filesetentry 数量。
func (q *Queries) CountFileLookupRefs(ctx context.Context, fileID int64) (int64, error) {
	return q.count(ctx, `SELECT COUNT(*) FROM filesetentry WHERE file_id = ?`, fileID,
		fmt.Sprintf("文件记录 %d 的版本引用", fileID))
}

// CountBlockSetRefs 返回引用该块序列的 filelookup 数量。
func (q *Queries) CountBlockSetRefs(ctx context.Context, blocksetID int64) (int64, error) {
	return q.count(ctx, `SELECT COUNT(*) FROM filelookup WHERE blockset_id = ?`, blocksetID,
		fmt.Sprintf("块序列 %d 的文件引用", blocksetID))
}

// CountBlockRefs 返回引用该块记录的 blocksetentry 数量。blocklisthash 按
// 哈希而非块 ID 引用，需用 CountBlockListHashRefs 单独统计。
func (q *Queries) CountBlockRefs(ctx context.Context, blockID int64) (int64, error) {
	return q.count(ctx, `SELECT COUNT(*) FROM blocksetentry WHERE block_id = ?`, blockID,
		fmt.Sprintf("块 %d 的块序列引用", blockID))
}

// CountBlockListHashRefs 返回按哈希引用该块的 blocklisthash 数量。
func (q *Queries) CountBlockListHashRefs(ctx context.Context, hash string) (int64, error) {
	return q.count(ctx, `SELECT COUNT(*) FROM blocklisthash WHERE hash = ?`, hash,
		fmt.Sprintf("块 %q 的 blocklist 引用", hash))
}

// CountFileSetRefsByVolume 返回引用指定 dlist 卷的版本数量。删除 dlist 卷
// 记录前用它确认没有其它版本仍在使用同名清单。
func (q *Queries) CountFileSetRefsByVolume(ctx context.Context, volumeID int64) (int64, error) {
	return q.count(ctx, `SELECT COUNT(*) FROM fileset WHERE volume_id = ?`, volumeID,
		fmt.Sprintf("卷 %d 的版本引用", volumeID))
}

// count 执行单值 COUNT 查询并补充中文上下文。
func (q *Queries) count(ctx context.Context, query string, arg any, what string) (int64, error) {
	var n int64
	if err := q.q.QueryRowContext(ctx, query, arg).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计%s失败: %w", what, err)
	}
	return n, nil
}

// -------------------------------- 全量列表 ---------------------------------

// ListAllFileLookups 返回全部文件记录，按 id 升序。
func (q *Queries) ListAllFileLookups(ctx context.Context) ([]FileLookup, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT `+fileLookupColumns+` FROM filelookup ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("查询全部文件记录失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	files := make([]FileLookup, 0)
	for rows.Next() {
		f, err := scanFileLookup(rows)
		if err != nil {
			return nil, fmt.Errorf("读取全部文件记录失败: %w", err)
		}
		files = append(files, *f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取全部文件记录失败: %w", err)
	}
	return files, nil
}

// ListAllBlockSets 返回全部块序列，按 id 升序。
func (q *Queries) ListAllBlockSets(ctx context.Context) ([]BlockSet, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT id, length, full_hash FROM blockset ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("查询全部块序列失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	sets := make([]BlockSet, 0)
	for rows.Next() {
		bs, err := scanBlockSet(rows)
		if err != nil {
			return nil, fmt.Errorf("读取全部块序列失败: %w", err)
		}
		sets = append(sets, *bs)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取全部块序列失败: %w", err)
	}
	return sets, nil
}

// ListAllBlocks 返回全部块记录，按 id 升序。
func (q *Queries) ListAllBlocks(ctx context.Context) ([]Block, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT `+blockColumns+` FROM block ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("查询全部块记录失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	blocks := make([]Block, 0)
	for rows.Next() {
		b, err := scanBlock(rows)
		if err != nil {
			return nil, fmt.Errorf("读取全部块记录失败: %w", err)
		}
		blocks = append(blocks, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取全部块记录失败: %w", err)
	}
	return blocks, nil
}

// ListAllBlockListHashes 返回全部 blocklist 哈希，按 (blockset_id, idx) 升序。
func (q *Queries) ListAllBlockListHashes(ctx context.Context) ([]BlockListHash, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT blockset_id, idx, hash FROM blocklisthash
		ORDER BY blockset_id, idx`)
	if err != nil {
		return nil, fmt.Errorf("查询全部 blocklist 哈希失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	hashes := make([]BlockListHash, 0)
	for rows.Next() {
		var h BlockListHash
		if err := rows.Scan(&h.BlockSetID, &h.Idx, &h.Hash); err != nil {
			return nil, fmt.Errorf("读取全部 blocklist 哈希失败: %w", err)
		}
		hashes = append(hashes, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取全部 blocklist 哈希失败: %w", err)
	}
	return hashes, nil
}

// ListDeletedBlocksByVolume 返回 deletedblock 中指向指定卷的记录，按 id 升序。
func (q *Queries) ListDeletedBlocksByVolume(ctx context.Context, volumeID int64) ([]DeletedBlock, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT id, hash, size, volume_id FROM deletedblock
		WHERE volume_id = ? ORDER BY id`, volumeID)
	if err != nil {
		return nil, fmt.Errorf("查询卷 %d 的已删除块失败: %w", volumeID, err)
	}
	defer func() { _ = rows.Close() }()

	blocks := make([]DeletedBlock, 0)
	for rows.Next() {
		var b DeletedBlock
		if err := rows.Scan(&b.ID, &b.Hash, &b.Size, &b.VolumeID); err != nil {
			return nil, fmt.Errorf("读取卷 %d 的已删除块失败: %w", volumeID, err)
		}
		blocks = append(blocks, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取卷 %d 的已删除块失败: %w", volumeID, err)
	}
	return blocks, nil
}

// ListIndexBlockLinksByBlockVolume 返回覆盖指定 dblock 的全部 dindex 关联，
// 按索引卷 ID 升序。ListIndexBlockLinks 只支持按 dindex 查询，compact
// 需要反向定位某个 dblock 的索引卷。
func (q *Queries) ListIndexBlockLinksByBlockVolume(ctx context.Context, blockVolumeID int64) ([]IndexBlockLink, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT index_volume_id, block_volume_id
		FROM indexblocklink WHERE block_volume_id = ? ORDER BY index_volume_id`, blockVolumeID)
	if err != nil {
		return nil, fmt.Errorf("查询块卷 %d 的索引关联失败: %w", blockVolumeID, err)
	}
	defer func() { _ = rows.Close() }()

	links := make([]IndexBlockLink, 0)
	for rows.Next() {
		var link IndexBlockLink
		if err := rows.Scan(&link.IndexVolumeID, &link.BlockVolumeID); err != nil {
			return nil, fmt.Errorf("读取块卷 %d 的索引关联失败: %w", blockVolumeID, err)
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取块卷 %d 的索引关联失败: %w", blockVolumeID, err)
	}
	return links, nil
}

// ------------------------------- 引用状态查询 -------------------------------

// ListReferencedBlockIDs 返回被 blocksetentry 引用的块 ID（去重、升序）。
// blocklisthash 按哈希引用块，不在本结果中；调用方需结合
// ListAllBlockListHashes 判断块是否存活。
func (q *Queries) ListReferencedBlockIDs(ctx context.Context) ([]int64, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT DISTINCT block_id FROM blocksetentry ORDER BY block_id`)
	if err != nil {
		return nil, fmt.Errorf("查询被引用的块 ID 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("读取被引用的块 ID 失败: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取被引用的块 ID 失败: %w", err)
	}
	return ids, nil
}

const referencedBlockPredicate = `NOT EXISTS (SELECT 1 FROM blocksetentry e WHERE e.block_id = b.id)
	AND NOT EXISTS (SELECT 1 FROM blocklisthash h WHERE h.hash = b.hash)`

// ListUnreferencedBlocksByVolume 返回指定卷内既不被 blocksetentry 引用、
// 也不匹配任何 blocklisthash.hash 的块（compact 的“死亡块”），按 id 升序。
func (q *Queries) ListUnreferencedBlocksByVolume(ctx context.Context, volumeID int64) ([]Block, error) {
	return q.listBlocksByVolumeWhere(ctx, volumeID, referencedBlockPredicate,
		fmt.Sprintf("卷 %d 的未引用块", volumeID))
}

// ListReferencedBlocksByVolume 返回指定卷内仍被版本引用的块（blocksetentry
// 按块 ID 引用，blocklisthash 按哈希引用），按 id 升序。
func (q *Queries) ListReferencedBlocksByVolume(ctx context.Context, volumeID int64) ([]Block, error) {
	const predicate = `(EXISTS (SELECT 1 FROM blocksetentry e WHERE e.block_id = b.id)
		OR EXISTS (SELECT 1 FROM blocklisthash h WHERE h.hash = b.hash))`
	return q.listBlocksByVolumeWhere(ctx, volumeID, predicate,
		fmt.Sprintf("卷 %d 的引用块", volumeID))
}

// listBlocksByVolumeWhere 按卷与附加谓词查询块列表。
func (q *Queries) listBlocksByVolumeWhere(ctx context.Context, volumeID int64, predicate, what string) ([]Block, error) {
	query := `SELECT b.id, b.hash, b.size, b.volume_id FROM block b
		WHERE b.volume_id = ? AND ` + predicate + ` ORDER BY b.id`
	rows, err := q.q.QueryContext(ctx, query, volumeID)
	if err != nil {
		return nil, fmt.Errorf("查询%s失败: %w", what, err)
	}
	defer func() { _ = rows.Close() }()

	blocks := make([]Block, 0)
	for rows.Next() {
		b, err := scanBlock(rows)
		if err != nil {
			return nil, fmt.Errorf("读取%s失败: %w", what, err)
		}
		blocks = append(blocks, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取%s失败: %w", what, err)
	}
	return blocks, nil
}

// ListOrphanFileLookups 返回不再被任何 filesetentry 引用的文件记录，按 id 升序。
func (q *Queries) ListOrphanFileLookups(ctx context.Context) ([]FileLookup, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT `+fileLookupColumns+` FROM filelookup f
		WHERE NOT EXISTS (SELECT 1 FROM filesetentry e WHERE e.file_id = f.id)
		ORDER BY f.id`)
	if err != nil {
		return nil, fmt.Errorf("查询孤儿文件记录失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	files := make([]FileLookup, 0)
	for rows.Next() {
		f, err := scanFileLookup(rows)
		if err != nil {
			return nil, fmt.Errorf("读取孤儿文件记录失败: %w", err)
		}
		files = append(files, *f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取孤儿文件记录失败: %w", err)
	}
	return files, nil
}

// ListOrphanBlockSets 返回不再被任何 filelookup 引用的块序列，按 id 升序。
func (q *Queries) ListOrphanBlockSets(ctx context.Context) ([]BlockSet, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT bs.id, bs.length, bs.full_hash FROM blockset bs
		WHERE NOT EXISTS (SELECT 1 FROM filelookup f WHERE f.blockset_id = bs.id)
		ORDER BY bs.id`)
	if err != nil {
		return nil, fmt.Errorf("查询孤儿块序列失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	sets := make([]BlockSet, 0)
	for rows.Next() {
		bs, err := scanBlockSet(rows)
		if err != nil {
			return nil, fmt.Errorf("读取孤儿块序列失败: %w", err)
		}
		sets = append(sets, *bs)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取孤儿块序列失败: %w", err)
	}
	return sets, nil
}

// DeleteOrphanBlockSets 删除不再被任何 filelookup 引用的块序列，返回删除
// 行数；blocksetentry 与 blocklisthash 由外键级联删除。
func (q *Queries) DeleteOrphanBlockSets(ctx context.Context) (int64, error) {
	res, err := q.q.ExecContext(ctx, `DELETE FROM blockset
		WHERE NOT EXISTS (SELECT 1 FROM filelookup f WHERE f.blockset_id = blockset.id)`)
	if err != nil {
		return 0, fmt.Errorf("删除孤儿块序列失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取孤儿块序列删除结果失败: %w", err)
	}
	return affected, nil
}
