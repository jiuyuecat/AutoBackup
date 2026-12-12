package index

import (
	"context"
	"database/sql"
	"fmt"
)

// VerifyPlan 是一次 verify 落盘的修复计划。signature 绑定卷文件签名，
// payload 是 repair 包定义的 JSON 明细（块键、goodKeys、卷元信息等）。
type VerifyPlan struct {
	Signature string
	CreatedAt string
	Payload   string
}

// SaveVerifyPlan 覆盖写入唯一的修复计划行（singleton id=1）。
func (q *Queries) SaveVerifyPlan(ctx context.Context, plan VerifyPlan) error {
	_, err := q.q.ExecContext(ctx, `INSERT INTO repair_verify_plan (id, signature, created_at, payload)
		VALUES (1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET signature=excluded.signature,
			created_at=excluded.created_at, payload=excluded.payload`,
		plan.Signature, plan.CreatedAt, plan.Payload)
	if err != nil {
		return fmt.Errorf("保存校验修复计划失败: %w", err)
	}
	return nil
}

// GetVerifyPlan 读取修复计划；不存在时返回 ErrNotFound。
func (q *Queries) GetVerifyPlan(ctx context.Context) (VerifyPlan, error) {
	var plan VerifyPlan
	err := q.q.QueryRowContext(ctx,
		`SELECT signature, created_at, payload FROM repair_verify_plan WHERE id = 1`,
	).Scan(&plan.Signature, &plan.CreatedAt, &plan.Payload)
	if err == sql.ErrNoRows {
		return VerifyPlan{}, ErrNotFound
	}
	if err != nil {
		return VerifyPlan{}, fmt.Errorf("读取校验修复计划失败: %w", err)
	}
	return plan, nil
}

// DeleteVerifyPlan 删除修复计划；不存在视为成功。
func (q *Queries) DeleteVerifyPlan(ctx context.Context) error {
	if _, err := q.q.ExecContext(ctx, `DELETE FROM repair_verify_plan WHERE id = 1`); err != nil {
		return fmt.Errorf("删除校验修复计划失败: %w", err)
	}
	return nil
}
