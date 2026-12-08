package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// --------------------------------- blockset ---------------------------------

// InsertBlockSet 写入块序列并回填 ID。(full_hash, length) 唯一。
func (q *Queries) InsertBlockSet(ctx context.Context, bs *BlockSet) error {
	if bs == nil {
		return errors.New("块序列记录不能为空")
	}
	res, err := q.q.ExecContext(ctx, `INSERT INTO blockset (length, full_hash) VALUES (?, ?)`,
		bs.Length, bs.FullHash)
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
	row := q.q.QueryRowContext(ctx, `SELECT id, length, full_hash FROM blockset
		WHERE full_hash = ? AND length = ?`, fullHash, length)
	bs, err := scanBlockSet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("块序列 %q（长度 %d）: %w", fullHash, length, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("查询块序列 %q 失败: %w", fullHash, err)
	}
	return bs, nil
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

// DeleteBlockSet 删除块序列；blocksetentry 与 blocklisthash 依赖外键级联
// 删除。块序列不存在时返回 ErrNotFound。
func (q *Queries) DeleteBlockSet(ctx context.Context, id int64) error {
	res, err := q.q.ExecContext(ctx, `DELETE FROM blockset WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("删除块序列 %d 失败: %w", id, err)
	}
	if err := checkAffected(res, fmt.Sprintf("块序列 %d", id)); err != nil {
		return err
	}
	return nil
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
	_, err := q.q.ExecContext(ctx, `INSERT INTO blocksetentry (blockset_id, idx, block_id)
		VALUES (?, ?, ?)`, blocksetID, idx, blockID)
	if err != nil {
		return fmt.Errorf("写入块序列 %d 的第 %d 个块失败: %w", blocksetID, idx, err)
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
	_, err := q.q.ExecContext(ctx, `INSERT INTO blocklisthash (blockset_id, idx, hash)
		VALUES (?, ?, ?)`, blocksetID, idx, hash)
	if err != nil {
		return fmt.Errorf("写入块序列 %d 的第 %d 个 blocklist 哈希失败: %w", blocksetID, idx, err)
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

// FindBlock 按 (hash, size) 查找块记录；不存在时返回 ErrNotFound。
func (q *Queries) FindBlock(ctx context.Context, hash string, size int64) (*Block, error) {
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
