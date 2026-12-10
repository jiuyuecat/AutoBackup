package index

import (
	"context"
	"fmt"
)

// BlockFileRef 描述一个数据块被某个版本中的文件引用。
type BlockFileRef struct {
	BlockID   int64
	BlockHash string
	BlockSize int64
	FileSetID int64
	Timestamp string
	Path      string
}

// ListFilesByVolume 返回引用了指定数据卷中任意块的文件条目（按版本时间
// 从新到旧）。同一文件在一个版本中只出现一次；不同版本会分别返回。
func (q *Queries) ListFilesByVolume(ctx context.Context, volumeID int64) ([]BlockFileRef, error) {
	return q.listBlockFiles(ctx, `b.volume_id = ?`, volumeID)
}

// ListFilesByBlock 返回引用了指定块的文件条目（不同版本分别返回）。
func (q *Queries) ListFilesByBlock(ctx context.Context, blockID int64) ([]BlockFileRef, error) {
	return q.listBlockFiles(ctx, `b.id = ?`, blockID)
}

func (q *Queries) listBlockFiles(ctx context.Context, where string, arg int64) ([]BlockFileRef, error) {
	query := `SELECT DISTINCT b.id, b.hash, b.size, fs.id, fs.timestamp, f.path
		FROM block b
		JOIN blocksetentry bse ON bse.block_id = b.id
		JOIN filelookup f ON f.blockset_id = bse.blockset_id
		JOIN filesetentry fse ON fse.file_id = f.id
		JOIN fileset fs ON fs.id = fse.fileset_id
		WHERE ` + where + `
		ORDER BY fs.timestamp DESC, fs.id DESC, f.path`
	rows, err := q.q.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, fmt.Errorf("查询块关联文件失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]BlockFileRef, 0)
	for rows.Next() {
		var ref BlockFileRef
		if err := rows.Scan(&ref.BlockID, &ref.BlockHash, &ref.BlockSize,
			&ref.FileSetID, &ref.Timestamp, &ref.Path); err != nil {
			return nil, fmt.Errorf("读取块关联文件失败: %w", err)
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取块关联文件失败: %w", err)
	}
	return out, nil
}
