package repair

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/index"
)

// TestProgressDenominatorFixed 验证进度分母在校验开始前固定，且整个运行期间
// done <= total；完成后进度条到 100%（done == total）。
func TestProgressDenominatorFixed(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	// 删除一个 dblock 触发坏卷与源目录补块阶段，确保收尾阶段存在。
	dblocks := repairTestDBlocks(t, target)
	if len(dblocks) == 0 {
		t.Fatal("没有 dblock")
	}
	if err := os.Remove(dblocks[0]); err != nil {
		t.Fatalf("删除 dblock 失败: %v", err)
	}

	ctx := context.Background()
	var seen []Progress
	_, err := Run(ctx, Options{
		Task: task, IndexPath: indexPath,
		Progress: func(p Progress) { seen = append(seen, p) },
	})
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if len(seen) < 2 {
		t.Fatalf("进度事件过少: %d", len(seen))
	}
	total := seen[0].VolumesTotal
	if total <= 0 {
		t.Fatalf("分母应大于 0: %+v", seen[0])
	}
	for _, p := range seen {
		if p.VolumesTotal != total {
			t.Fatalf("分母发生变化：%d → %d", total, p.VolumesTotal)
		}
		if p.VolumesChecked > p.VolumesTotal {
			t.Fatalf("done(%d) > total(%d)，进度条会溢出: %+v", p.VolumesChecked, p.VolumesTotal, p)
		}
		if p.BlocksChecked > p.BlocksTotal {
			t.Fatalf("块 done(%d) > total(%d): %+v", p.BlocksChecked, p.BlocksTotal, p)
		}
	}
	last := seen[len(seen)-1]
	if last.Phase != "完成" || last.VolumesChecked != total {
		t.Fatalf("完成时进度应满格: %+v", last)
	}
	// 扫描完成但尚未收尾时，进度条不应满格。
	sawIncomplete := false
	for _, p := range seen {
		if p.Phase == "校验数据卷" && p.VolumesChecked < p.VolumesTotal {
			sawIncomplete = true
		}
	}
	if !sawIncomplete {
		t.Fatal("没有观察到未到满格的校验中进度快照")
	}
}

// TestDedupIndexVolumeCountedOnce 让两个 dblock 共用同一个 dindex，验证该
// dindex 只在分母中计数一次，且只被实际校验一次（volumesChecked 同步）。
func TestDedupIndexVolumeCountedOnce(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	indexDir := filepath.Join(root, "data", "index")
	lockDir := filepath.Join(root, "data", "locks")
	for _, dir := range []string{source, target} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建目录失败: %v", err)
		}
	}
	repairTestWrite(t, source, "a.bin", repairTestRandom(t, (1<<20)+1000))
	repairTestWrite(t, source, "b.bin", repairTestRandom(t, (1<<20)+2000))
	task := repairTestTask(root, source, target)
	task.DblockSize = 1 << 20 // 每块一个卷，保证至少两个 dblock
	pipeline := incr.New(incr.Options{IndexDir: indexDir, LockDir: lockDir})
	if _, err := pipeline.Run(context.Background(), task); err != nil {
		t.Fatalf("创建增量备份失败: %v", err)
	}
	indexPath := filepath.Join(indexDir, task.ID+".db")
	ctx := context.Background()
	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}

	blocks, err := db.ListVolumes(ctx, "blocks")
	if err != nil || len(blocks) < 2 {
		_ = db.Close()
		t.Fatalf("至少需要两个 dblock: %v, n=%d", err, len(blocks))
	}
	indexes, err := db.ListVolumes(ctx, "index")
	if err != nil || len(indexes) == 0 {
		_ = db.Close()
		t.Fatalf("需要 dindex: %v", err)
	}
	// 把第一个 dindex 关联到全部 dblock：修复中每个 dblock 都会引用它。
	for _, bv := range blocks {
		existing, err := db.ListIndexBlockLinksByBlockVolume(ctx, bv.ID)
		if err != nil {
			_ = db.Close()
			t.Fatalf("读取索引关联失败: %v", err)
		}
		for _, link := range existing {
			if link.IndexVolumeID == indexes[0].ID {
				continue
			}
			if err := db.DeleteIndexBlockLink(ctx, link.IndexVolumeID, link.BlockVolumeID); err != nil {
				_ = db.Close()
				t.Fatalf("清理旧索引关联失败: %v", err)
			}
		}
		// 关联已存在则跳过。
		already := false
		for _, link := range existing {
			if link.IndexVolumeID == indexes[0].ID {
				already = true
			}
		}
		if already {
			continue
		}
		if err := db.InsertIndexBlockLink(ctx, indexes[0].ID, bv.ID); err != nil {
			_ = db.Close()
			t.Fatalf("插入索引关联失败: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	// 用只含一个块卷的备份集合构建 runner，直接观察 inspect 的分母与计数。
	// 通过修改任务使 dblock 必然有块：repairTestSetup 已经满足。
	db2, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("重新打开索引库失败: %v", err)
	}
	defer func() { _ = db2.Close() }()
	r := &runner{
		ctx: ctx, task: task, db: db2, now: time.Now,
		report:          &Report{Mode: ModeRepair},
		volumeByID:      make(map[int64]index.RemoteVolume),
		blocklistHashes: make(map[string]bool),
	}
	if err := r.init(ctx); err != nil {
		t.Fatalf("初始化 runner 失败: %v", err)
	}
	if err := r.inspect(ctx); err != nil {
		t.Fatalf("inspect 失败: %v", err)
	}
	if r.volumesChecked > r.volumesTotal {
		t.Fatalf("done(%d) > total(%d)", r.volumesChecked, r.volumesTotal)
	}
	if len(r.indexVolumes) != 1 {
		t.Fatalf("共享 dindex 应只校验一次，indexVolumes=%d", len(r.indexVolumes))
	}
	// 分母 = 文件卷 + 块卷 + 去重后的 dindex(1) + 收尾(1)。
	if want := len(r.fileVolumes) + len(r.blockVolumes) + 1 + 1; r.volumesTotal != want {
		t.Fatalf("分母 = %d，期望 %d（去重后 dindex 只算 1）", r.volumesTotal, want)
	}
	if r.volumesChecked != r.volumesTotal-1 {
		t.Fatalf("校验完成后应停在收尾名额上：checked=%d total=%d", r.volumesChecked, r.volumesTotal)
	}
}

// TestVerifyPlanReuseSkipsInspect verify 落盘后，带 reuse 意图的 repair 应命中
// 计划并跳过 inspect（PlanHook(true)），且修复结果仍可恢复。
func TestVerifyPlanReuseSkipsInspect(t *testing.T) {
	task, _, target, indexPath, aData, bData := repairTestSetup(t)
	dblocks := repairTestDBlocks(t, target)
	if len(dblocks) == 0 {
		t.Fatal("没有 dblock")
	}
	if err := os.Remove(dblocks[0]); err != nil {
		t.Fatalf("删除 dblock 失败: %v", err)
	}
	ctx := context.Background()

	verifyReport, err := Run(ctx, Options{Task: task, IndexPath: indexPath, VerifyOnly: true})
	if err != nil {
		t.Fatalf("verify 失败: %v", err)
	}
	if len(verifyReport.BadVolumes) == 0 {
		t.Fatal("verify 应报告坏卷")
	}
	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	if _, err := db.GetVerifyPlan(ctx); err != nil {
		_ = db.Close()
		t.Fatalf("verify 未落盘修复计划: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	used := false
	report, err := Run(ctx, Options{
		Task: task, IndexPath: indexPath, ReuseVerifyPlan: true,
		PlanHook: func(hit bool) { used = hit },
	})
	if err != nil {
		t.Fatalf("复用计划修复失败: %v", err)
	}
	if !used {
		t.Fatal("repair 未命中 verify 计划，回退了完整扫描")
	}
	if report.UnrecoveredBlocks != 0 {
		t.Fatalf("复用计划后仍有未恢复块: %+v", report.Errors)
	}

	restoreDir, restoreReport := repairTestRestore(t, task, filepath.Dir(indexPath), target)
	if len(restoreReport.Errors) > 0 {
		t.Fatalf("修复后恢复失败: %v", restoreReport.Errors)
	}
	gotA, _ := os.ReadFile(filepath.Join(restoreDir, "a.txt"))
	gotB, _ := os.ReadFile(filepath.Join(restoreDir, "sub", "b.bin"))
	if string(gotA) != string(aData) || string(gotB) != string(bData) {
		t.Fatal("复用计划修复后恢复内容与源不一致")
	}

	db2, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("重新打开索引库失败: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.GetVerifyPlan(ctx); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("修复成功后应删除计划，err=%v", err)
	}
}

// TestVerifyPlanMalformedCreatedAtFallsBack 验证 created_at 无法解析时不能被
// 当作“无 TTL 限制”而继续复用计划：应删除计划并回退完整 inspect。
func TestVerifyPlanMalformedCreatedAtFallsBack(t *testing.T) {
	task, _, _, indexPath, _, _ := repairTestSetup(t)
	ctx := context.Background()
	if _, err := Run(ctx, Options{Task: task, IndexPath: indexPath, VerifyOnly: true}); err != nil {
		t.Fatalf("verify 失败: %v", err)
	}

	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	plan, err := db.GetVerifyPlan(ctx)
	if err != nil {
		_ = db.Close()
		t.Fatalf("读取计划失败: %v", err)
	}
	plan.CreatedAt = "not-a-rfc3339-timestamp"
	if err := db.SaveVerifyPlan(ctx, plan); err != nil {
		_ = db.Close()
		t.Fatalf("篡改计划时间戳失败: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	used := true
	if _, err := Run(ctx, Options{
		Task: task, IndexPath: indexPath, ReuseVerifyPlan: true,
		PlanHook: func(hit bool) { used = hit },
	}); err != nil {
		t.Fatalf("回退完整修复失败: %v", err)
	}
	if used {
		t.Fatal("created_at 畸形时不应复用计划")
	}

	db2, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("重新打开索引库失败: %v", err)
	}
	defer func() { _ = db2.Close() }()
	if _, err := db2.GetVerifyPlan(ctx); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("畸形时间戳的计划应被删除，err=%v", err)
	}
}

// TestVerifyPlanMissingStatBaselineFallsBack 验证计划里存在卷缺少 StatOK 基线
// （模拟旧计划或 verify 时 stat 失败）时，不得跳过大小/时间比对，必须回退。
func TestVerifyPlanMissingStatBaselineFallsBack(t *testing.T) {
	task, _, _, indexPath, _, _ := repairTestSetup(t)
	ctx := context.Background()
	if _, err := Run(ctx, Options{Task: task, IndexPath: indexPath, VerifyOnly: true}); err != nil {
		t.Fatalf("verify 失败: %v", err)
	}

	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	row, err := db.GetVerifyPlan(ctx)
	if err != nil {
		_ = db.Close()
		t.Fatalf("读取计划失败: %v", err)
	}
	var plan verifyPlanData
	if err := json.Unmarshal([]byte(row.Payload), &plan); err != nil {
		_ = db.Close()
		t.Fatalf("解析计划失败: %v", err)
	}
	if len(plan.Blocks) == 0 || !plan.Blocks[0].Volume.Exists || !plan.Blocks[0].Volume.StatOK {
		_ = db.Close()
		t.Fatalf("测试前提不成立：需要一个存在且 StatOK 的块卷: %+v", plan.Blocks)
	}
	plan.Blocks[0].Volume.StatOK = false
	payload, err := json.Marshal(plan)
	if err != nil {
		_ = db.Close()
		t.Fatalf("序列化计划失败: %v", err)
	}
	row.Payload = string(payload)
	if err := db.SaveVerifyPlan(ctx, row); err != nil {
		_ = db.Close()
		t.Fatalf("写回计划失败: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	used := true
	if _, err := Run(ctx, Options{
		Task: task, IndexPath: indexPath, ReuseVerifyPlan: true,
		PlanHook: func(hit bool) { used = hit },
	}); err != nil {
		t.Fatalf("回退完整修复失败: %v", err)
	}
	if used {
		t.Fatal("存在卷缺少 StatOK 基线时不应复用计划")
	}
}

// TestVerifyPlanMTimeChangeDetected 验证卷大小不变但修改时间变化时，计划被判为
// 陈旧并回退完整 inspect（覆盖“原地改写但大小不变”的盲区）。
func TestVerifyPlanMTimeChangeDetected(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	ctx := context.Background()
	if _, err := Run(ctx, Options{Task: task, IndexPath: indexPath, VerifyOnly: true}); err != nil {
		t.Fatalf("verify 失败: %v", err)
	}

	dblocks := repairTestDBlocks(t, target)
	if len(dblocks) == 0 {
		t.Fatal("没有 dblock")
	}
	info, err := os.Stat(dblocks[0])
	if err != nil {
		t.Fatalf("stat dblock 失败: %v", err)
	}
	changed := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(dblocks[0], changed, changed); err != nil {
		t.Fatalf("修改 dblock 时间失败: %v", err)
	}
	if info2, err := os.Stat(dblocks[0]); err != nil || info2.Size() != info.Size() {
		t.Fatalf("测试前提：应只改时间不改大小: err=%v", err)
	}

	used := true
	if _, err := Run(ctx, Options{
		Task: task, IndexPath: indexPath, ReuseVerifyPlan: true,
		PlanHook: func(hit bool) { used = hit },
	}); err != nil {
		t.Fatalf("回退完整修复失败: %v", err)
	}
	if used {
		t.Fatal("卷修改时间变化时不应复用计划")
	}
}

func TestVerifyPlanStaleFallsBackToInspect(t *testing.T) {
	task, _, target, indexPath, _, _ := repairTestSetup(t)
	dblocks := repairTestDBlocks(t, target)
	if len(dblocks) == 0 {
		t.Fatal("没有 dblock")
	}
	if err := os.Remove(dblocks[0]); err != nil {
		t.Fatalf("删除 dblock 失败: %v", err)
	}
	ctx := context.Background()
	if _, err := Run(ctx, Options{Task: task, IndexPath: indexPath, VerifyOnly: true}); err != nil {
		t.Fatalf("verify 失败: %v", err)
	}

	// 篡改计划签名字段，模拟卷集合/文件发生变化。
	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	plan, err := db.GetVerifyPlan(ctx)
	if err != nil {
		_ = db.Close()
		t.Fatalf("读取计划失败: %v", err)
	}
	plan.Signature = strings.Repeat("x", 64)
	if err := db.SaveVerifyPlan(ctx, plan); err != nil {
		_ = db.Close()
		t.Fatalf("篡改计划失败: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭索引库失败: %v", err)
	}

	used := true
	if _, err := Run(ctx, Options{
		Task: task, IndexPath: indexPath, ReuseVerifyPlan: true,
		PlanHook: func(hit bool) { used = hit },
	}); err != nil {
		t.Fatalf("回退完整修复失败: %v", err)
	}
	if used {
		t.Fatal("签名不匹配时不应复用计划")
	}
}
