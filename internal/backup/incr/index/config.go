package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ---------------------------------- config ----------------------------------

// GetConfig 读取单个配置项；不存在时返回 ErrNotFound。
func (q *Queries) GetConfig(ctx context.Context, key string) (string, error) {
	var value string
	err := q.q.QueryRowContext(ctx, `SELECT value FROM config WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("配置项 %q: %w", key, ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("读取配置项 %q 失败: %w", key, err)
	}
	return value, nil
}

// SetConfig 写入或更新配置项。
func (q *Queries) SetConfig(ctx context.Context, key, value string) error {
	_, err := q.q.ExecContext(ctx, `INSERT INTO config (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("写入配置项 %q 失败: %w", key, err)
	}
	return nil
}

// GetConfigMap 返回全部配置项，键为 config.key。
func (q *Queries) GetConfigMap(ctx context.Context) (map[string]string, error) {
	rows, err := q.q.QueryContext(ctx, `SELECT key, value FROM config`)
	if err != nil {
		return nil, fmt.Errorf("查询配置项列表失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	values := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("读取配置项列表失败: %w", err)
		}
		values[key] = value
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取配置项列表失败: %w", err)
	}
	return values, nil
}

// --------------------------------- helpers ---------------------------------

// boolToInt 把 Go bool 转成 SQLite 的 0/1。
func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// nullableID 把 0 映射为 SQL NULL，用于 filelookup.blockset_id。
func nullableID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// updateNotFound 把受影响行数为 0 的更新/删除映射为 ErrNotFound。
func checkAffected(res sql.Result, what string) error {
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取%s操作结果失败: %w", what, err)
	}
	if affected == 0 {
		return fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return nil
}
