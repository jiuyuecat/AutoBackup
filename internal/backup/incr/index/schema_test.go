package index

import (
	"context"
	"strings"
	"testing"
)

func TestSchemaV2IndexesExist(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	want := []string{
		"ix_block_volume",
		"ix_blocksetentry_block",
		"ix_blocklisthash_hash",
		"ix_filesetentry_file",
		"ix_filelookup_blockset",
		"ix_deletedblock_volume",
	}
	for _, name := range want {
		var got string
		if err := d.db.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, name,
		).Scan(&got); err != nil {
			t.Errorf("缺少索引 %q: %v", name, err)
		}
	}
}

func TestSchemaV2IndexesUsedByHotQueries(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	tests := []struct {
		name  string
		query string
		index string
	}{
		{"block.volume_id", `SELECT 1 FROM block WHERE volume_id = 1`, "ix_block_volume"},
		{"blocksetentry.block_id", `SELECT 1 FROM blocksetentry WHERE block_id = 1`, "ix_blocksetentry_block"},
		{"blocklisthash.hash", `SELECT 1 FROM blocklisthash WHERE hash = 'x'`, "ix_blocklisthash_hash"},
		{"filesetentry.file_id", `SELECT 1 FROM filesetentry WHERE file_id = 1`, "ix_filesetentry_file"},
		{"filelookup.blockset_id", `SELECT 1 FROM filelookup WHERE blockset_id = 1`, "ix_filelookup_blockset"},
		{"deletedblock.volume_id", `SELECT 1 FROM deletedblock WHERE volume_id = 1`, "ix_deletedblock_volume"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := d.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+tt.query)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN 失败: %v", err)
			}
			defer func() { _ = rows.Close() }()

			var plans []string
			for rows.Next() {
				var (
					id, parent, notUsed int
					detail              string
				)
				if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
					t.Fatalf("读取查询计划失败: %v", err)
				}
				plans = append(plans, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("读取查询计划失败: %v", err)
			}
			plan := strings.Join(plans, "\n")
			if !strings.Contains(plan, tt.index) {
				t.Fatalf("查询计划未使用索引 %s:\n%s", tt.index, plan)
			}
		})
	}
}
