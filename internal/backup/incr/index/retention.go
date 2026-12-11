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
// 已存在时忽略，保证重复对账/删除是幂等的。
func (q *Queries) InsertDeletedBlockIgnore(ctx context.Context, b *DeletedBlock) error {
	if b == nil {
		return errors.New("已删除块记录不能为空")
	}
	_, err := q.q.ExecContext(ctx, `INSERT INTO deletedblock (hash, size, volume_id)
		VALUES (?, ?, ?)
		ON CONFLICT(hash, size, volume_id) DO NOTHING`, b.Hash, b.Size, b.VolumeID)
	if err != nil {
		return fmt.Errorf("写入已删除块 %q 失败: %w", b.Hash, err)
	}
	return nil
}

// MoveUnreferencedBlocksToDeleted 用两条集合语句把全部未被 blocksetentry
// 或 blocklisthash 引用的块移入 deletedblock 并从 block 表删除，返回删除
// 的块行数。调用方应放在事务中执行以保证两条语句原子生效。
func (q *Queries) MoveUnreferencedBlocksToDeleted(ctx context.Context) (int64, error) {
	if _, err := q.q.ExecContext(ctx, `INSERT OR IGNORE INTO deletedblock (hash, size, volume_id)
		SELECT b.hash, b.size, b.volume_id FROM block b
		WHERE NOT EXISTS (SELECT 1 FROM blocksetentry e WHERE e.block_id = b.id)
		  AND NOT EXISTS (SELECT 1 FROM blocklisthash h WHERE h.hash = b.hash)`); err != nil {
		return 0, fmt.Errorf("写入已删除块失败: %w", err)
	}
	res, err := q.q.ExecContext(ctx, `DELETE FROM block WHERE id IN (
		SELECT b.id FROM block b
		WHERE NOT EXISTS (SELECT 1 FROM blocksetentry e WHERE e.block_id = b.id)
		  AND NOT EXISTS (SELECT 1 FROM blocklisthash h WHERE h.hash = b.hash))`)
	if err != nil {
		return 0, fmt.Errorf("删除未引用块失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取未引用块删除结果失败: %w", err)
	}
	return affected, nil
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

// StreamAllBlocks 逐行回调全部块记录，按 id 升序。
//
// 与 ListAllBlocks 相比，它不在内存中累积 []Block：调用方可以在回调中边读
// 边填充自己的结构（例如预加载用的 map），消除“先建大 slice 再建 map”造成
// 的瞬时内存翻倍。fn 返回的 error 会原样中止遍历并向上传递；回调期间不要
// 在同一连接池上发起其它查询（本库限制为单连接，事务期间尤其如此）。
func (q *Queries) StreamAllBlocks(ctx context.Context, fn func(*Block) error) error {
	rows, err := q.q.QueryContext(ctx, `SELECT `+blockColumns+` FROM block ORDER BY id`)
	if err != nil {
		return fmt.Errorf("查询全部块记录失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		b, err := scanBlock(rows)
		if err != nil {
			return fmt.Errorf("读取全部块记录失败: %w", err)
		}
		if err := fn(b); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("读取全部块记录失败: %w", err)
	}
	return nil
}

// ListAllBlocks 返回全部块记录，按 id 升序。
//
// 保留给需要完整切片的调用方；追求低内存峰值时改用 StreamAllBlocks。
func (q *Queries) ListAllBlocks(ctx context.Context) ([]Block, error) {
	blocks := make([]Block, 0)
	if err := q.StreamAllBlocks(ctx, func(b *Block) error {
		blocks = append(blocks, *b)
		return nil
	}); err != nil {
		return nil, err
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
