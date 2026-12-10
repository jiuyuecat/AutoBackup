package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ------------------------------- remotevolume -------------------------------

const volumeColumns = `id, name, type, size, hash, state, created_at`

// InsertVolume 写入卷记录并回填 ID。name 唯一。
func (q *Queries) InsertVolume(ctx context.Context, v *RemoteVolume) error {
	if v == nil {
		return errors.New("卷记录不能为空")
	}
	res, err := q.q.ExecContext(ctx, `INSERT INTO remotevolume (name, type, size, hash, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		v.Name, v.Type, v.Size, v.Hash, v.State, v.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("写入卷 %q 失败: %w", v.Name, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("读取卷 %q 的 ID 失败: %w", v.Name, err)
	}
	v.ID = id
	return nil
}

// GetVolume 按 ID 读取卷记录；不存在时返回 ErrNotFound。
func (q *Queries) GetVolume(ctx context.Context, id int64) (*RemoteVolume, error) {
	row := q.q.QueryRowContext(ctx, `SELECT `+volumeColumns+` FROM remotevolume WHERE id = ?`, id)
	v, err := scanVolume(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("卷 %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("读取卷 %d 失败: %w", id, err)
	}
	return v, nil
}

// GetVolumeByName 按文件名读取卷记录；不存在时返回 ErrNotFound。
func (q *Queries) GetVolumeByName(ctx context.Context, name string) (*RemoteVolume, error) {
	row := q.q.QueryRowContext(ctx, `SELECT `+volumeColumns+` FROM remotevolume WHERE name = ?`, name)
	v, err := scanVolume(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("卷 %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("读取卷 %q 失败: %w", name, err)
	}
	return v, nil
}

// ListVolumes 返回指定类型的卷（volumeType 为空返回全部），按 id 升序。
func (q *Queries) ListVolumes(ctx context.Context, volumeType string) ([]RemoteVolume, error) {
	query := `SELECT ` + volumeColumns + ` FROM remotevolume`
	args := make([]any, 0, 1)
	if volumeType != "" {
		query += ` WHERE type = ?`
		args = append(args, volumeType)
	}
	query += ` ORDER BY id`

	rows, err := q.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询卷列表失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	volumes := make([]RemoteVolume, 0)
	for rows.Next() {
		v, err := scanVolume(rows)
		if err != nil {
			return nil, fmt.Errorf("读取卷列表失败: %w", err)
		}
		volumes = append(volumes, *v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取卷列表失败: %w", err)
	}
	return volumes, nil
}

// UpdateVolumeName 修改卷记录的文件名；用于修复时给即将替换的旧卷让出原名。
func (q *Queries) UpdateVolumeName(ctx context.Context, id int64, name string) error {
	res, err := q.q.ExecContext(ctx, `UPDATE remotevolume SET name = ? WHERE id = ?`, name, id)
	if err != nil {
		return fmt.Errorf("更新卷 %d 的文件名失败: %w", id, err)
	}
	return checkAffected(res, fmt.Sprintf("卷 %d", id))
}

// UpdateVolumeState 更新卷状态；卷不存在时返回 ErrNotFound。
func (q *Queries) UpdateVolumeState(ctx context.Context, id int64, state string) error {
	res, err := q.q.ExecContext(ctx, `UPDATE remotevolume SET state = ? WHERE id = ?`, state, id)
	if err != nil {
		return fmt.Errorf("更新卷 %d 状态失败: %w", id, err)
	}
	if err := checkAffected(res, fmt.Sprintf("卷 %d", id)); err != nil {
		return err
	}
	return nil
}

// DeleteVolume 删除卷记录；卷不存在时返回 ErrNotFound。仍被外键引用时
// 删除会失败。
func (q *Queries) DeleteVolume(ctx context.Context, id int64) error {
	res, err := q.q.ExecContext(ctx, `DELETE FROM remotevolume WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("删除卷 %d 失败: %w", id, err)
	}
	if err := checkAffected(res, fmt.Sprintf("卷 %d", id)); err != nil {
		return err
	}
	return nil
}

func scanVolume(scanner interface{ Scan(dest ...any) error }) (*RemoteVolume, error) {
	var v RemoteVolume
	if err := scanner.Scan(
		&v.ID, &v.Name, &v.Type, &v.Size, &v.Hash, &v.State, &v.CreatedAt,
	); err != nil {
		return nil, err
	}
	return &v, nil
}

// ------------------------------- deletedblock -------------------------------

// InsertDeletedBlock 写入已删除块记录并回填 ID。
// 不设外键：记录允许指向已被删除的卷。
func (q *Queries) InsertDeletedBlock(ctx context.Context, b *DeletedBlock) error {
	if b == nil {
		return errors.New("已删除块记录不能为空")
	}
	res, err := q.q.ExecContext(ctx, `INSERT INTO deletedblock (hash, size, volume_id)
		VALUES (?, ?, ?)`, b.Hash, b.Size, b.VolumeID)
	if err != nil {
		return fmt.Errorf("写入已删除块 %q 失败: %w", b.Hash, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("读取已删除块 %q 的 ID 失败: %w", b.Hash, err)
	}
	b.ID = id
	return nil
}

// ------------------------------ indexblocklink ------------------------------

// InsertIndexBlockLink 记录 dindex 卷与 dblock 卷的对应关系。
func (q *Queries) InsertIndexBlockLink(ctx context.Context, indexVolumeID, blockVolumeID int64) error {
	_, err := q.q.ExecContext(ctx, `INSERT INTO indexblocklink (index_volume_id, block_volume_id)
		VALUES (?, ?)`, indexVolumeID, blockVolumeID)
	if err != nil {
		return fmt.Errorf("记录索引卷 %d 与块卷 %d 的关联失败: %w", indexVolumeID, blockVolumeID, err)
	}
	return nil
}

// ListIndexBlockLinks 返回某个 dindex 卷关联的全部 dblock 卷，按块卷 ID 升序。
func (q *Queries) ListIndexBlockLinks(ctx context.Context, indexVolumeID int64) ([]IndexBlockLink, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT index_volume_id, block_volume_id
		FROM indexblocklink WHERE index_volume_id = ? ORDER BY block_volume_id`, indexVolumeID)
	if err != nil {
		return nil, fmt.Errorf("查询索引卷 %d 的关联失败: %w", indexVolumeID, err)
	}
	defer func() { _ = rows.Close() }()

	links := make([]IndexBlockLink, 0)
	for rows.Next() {
		var link IndexBlockLink
		if err := rows.Scan(&link.IndexVolumeID, &link.BlockVolumeID); err != nil {
			return nil, fmt.Errorf("读取索引卷 %d 的关联失败: %w", indexVolumeID, err)
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取索引卷 %d 的关联失败: %w", indexVolumeID, err)
	}
	return links, nil
}

// DeleteIndexBlockLink 删除一对索引卷/块卷关联；不存在时返回 ErrNotFound。
func (q *Queries) DeleteIndexBlockLink(ctx context.Context, indexVolumeID, blockVolumeID int64) error {
	res, err := q.q.ExecContext(ctx, `DELETE FROM indexblocklink
		WHERE index_volume_id = ? AND block_volume_id = ?`, indexVolumeID, blockVolumeID)
	if err != nil {
		return fmt.Errorf("删除索引卷 %d 与块卷 %d 的关联失败: %w", indexVolumeID, blockVolumeID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取索引卷 %d 与块卷 %d 的删除结果失败: %w", indexVolumeID, blockVolumeID, err)
	}
	if affected == 0 {
		return fmt.Errorf("索引卷 %d 与块卷 %d 的关联: %w", indexVolumeID, blockVolumeID, ErrNotFound)
	}
	return nil
}

// DeleteIndexBlockLinksByVolume 删除所有涉及指定卷的关联（作为索引卷或块卷），
// 返回删除的行数。用于对账/compact 清理孤立卷。
func (q *Queries) DeleteIndexBlockLinksByVolume(ctx context.Context, volumeID int64) (int64, error) {
	res, err := q.q.ExecContext(ctx, `DELETE FROM indexblocklink
		WHERE index_volume_id = ? OR block_volume_id = ?`, volumeID, volumeID)
	if err != nil {
		return 0, fmt.Errorf("删除卷 %d 的索引关联失败: %w", volumeID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取卷 %d 的关联删除结果失败: %w", volumeID, err)
	}
	return affected, nil
}
