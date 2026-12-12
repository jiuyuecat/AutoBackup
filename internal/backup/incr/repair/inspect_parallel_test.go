package repair

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/config"
)

// parallelFixture 是一份自包含的校验结果：任务、报告、进度事件与落盘的
// verify plan。对拍测试先构造一份基准备份，整目录复制成两份，保证卷名、
// 卷 ID、哈希与修改时间完全一致，只在 inspectParallel 开关上不同。
type parallelFixture struct {
	report   Report
	progress []Progress
	plan     index.VerifyPlan
}

// cloneTree 递归复制目录树，保留文件内容、权限与修改时间，使两份 fixture
// 的 stat 签名一致。
func cloneTree(t *testing.T, src, dst string) {
	t.Helper()
	info, err := os.Stat(src)
	if err != nil {
		t.Fatalf("stat %s: %v", src, err)
	}
	if !info.IsDir() {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		if err := os.WriteFile(dst, data, info.Mode()); err != nil {
			t.Fatalf("write %s: %v", dst, err)
		}
		if err := os.Chtimes(dst, info.ModTime(), info.ModTime()); err != nil {
			t.Fatalf("chtimes %s: %v", dst, err)
		}
		return
	}
	if err := os.MkdirAll(dst, info.Mode()); err != nil {
		t.Fatalf("mkdir %s: %v", dst, err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("readdir %s: %v", src, err)
	}
	for _, e := range entries {
		cloneTree(t, filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()))
	}
}

// buildSeedFixture 在 root 下构造备份数据与索引库，不跑 verify。
func buildSeedFixture(t *testing.T, root string) config.Task {
	t.Helper()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	indexDir := filepath.Join(root, "data", "index")
	lockDir := filepath.Join(root, "data", "locks")
	for _, dir := range []string{source, target, indexDir, lockDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	// 多个不同大小的文件让 pipeline 产生多个块、多个 dblock 卷，
	// 同时触发块级与卷级并行路径。
	repairTestWrite(t, source, "a.bin", repairTestRandom(t, (1<<20)+13))
	repairTestWrite(t, source, "b.bin", repairTestRandom(t, (1<<20)+257))
	repairTestWrite(t, source, "sub/c.bin", repairTestRandom(t, (1<<20)+1021))
	task := repairTestTask(root, source, target)
	// 小块 + 小卷：每卷约 4 个块，既保证多个 dblock（卷级并行），又保证
	// 单卷内多个块（块级并行）。
	task.Blocksize = 256 << 10
	task.DblockSize = 1 << 20
	pipeline := incr.New(incr.Options{IndexDir: indexDir, LockDir: lockDir})
	if _, err := pipeline.Run(context.Background(), task); err != nil {
		t.Fatalf("构造增量备份失败: %v", err)
	}
	return task
}

// runFixtureVerify 在已克隆好的 fixture 根目录上跑一次只读 verify，收集报告、
// 进度快照与落盘的 verify plan。
func runFixtureVerify(t *testing.T, root string, parallel bool) parallelFixture {
	t.Helper()
	source := filepath.Join(root, "source")
	task := repairTestTask(root, source, filepath.Join(root, "target"))
	task.Blocksize = 256 << 10
	task.DblockSize = 1 << 20
	indexPath := filepath.Join(root, "data", "index", task.ID+".db")

	var seen []Progress
	oldParallel := inspectParallel
	oldWorkers := inspectBlockWorkers
	inspectParallel = parallel
	// 固定 worker 数为 4，确保确实进入并行分支；串行分支忽略该值。
	inspectBlockWorkers = 4
	t.Cleanup(func() {
		inspectParallel = oldParallel
		inspectBlockWorkers = oldWorkers
	})

	report, err := Run(context.Background(), Options{
		Task:       task,
		IndexPath:  indexPath,
		VerifyOnly: true,
		Now:        func() time.Time { return time.Date(2026, 12, 11, 3, 4, 5, 0, time.UTC) },
		Progress:   func(p Progress) { seen = append(seen, p) },
	})
	if err != nil {
		t.Fatalf("verify 失败: %v", err)
	}
	db, err := index.Open(indexPath)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	plan, err := db.GetVerifyPlan(context.Background())
	if err != nil {
		t.Fatalf("读取 verify plan 失败: %v", err)
	}
	return parallelFixture{report: report, progress: seen, plan: plan}
}

// TestInspectParallelMatchesSerial 是块级/卷级并行化的对拍测试：同一批卷
// 分别用串行与并行跑 verify，报告、进度事件与落盘的 verify plan 必须逐字段
// 一致。该测试在 -race 下也必须稳定通过。
func TestInspectParallelMatchesSerial(t *testing.T) {
	base := t.TempDir()
	seed := filepath.Join(base, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	seedTask := buildSeedFixture(t, seed)
	// 确认 fixture 确实同时触发两层并行：至少两个 dblock 卷，且至少一个卷
	// 含多个块。否则对拍测试会退化为串行退化路径，失去意义。
	seedDB, err := index.Open(filepath.Join(seed, "data", "index", seedTask.ID+".db"))
	if err != nil {
		t.Fatalf("打开 seed 索引库失败: %v", err)
	}
	seedVols, err := seedDB.ListVolumes(context.Background(), "blocks")
	if err != nil {
		_ = seedDB.Close()
		t.Fatalf("读取 seed 块卷失败: %v", err)
	}
	if len(seedVols) < 2 {
		_ = seedDB.Close()
		t.Fatalf("fixture 只有 %d 个 dblock，无法触发卷级并行", len(seedVols))
	}
	multiBlock := false
	for _, vol := range seedVols {
		blocks, err := seedDB.ListBlocksByVolume(context.Background(), vol.ID)
		if err != nil {
			_ = seedDB.Close()
			t.Fatalf("读取卷 %s 的块失败: %v", vol.Name, err)
		}
		if len(blocks) > 1 {
			multiBlock = true
		}
	}
	_ = seedDB.Close()
	if !multiBlock {
		t.Fatal("fixture 没有含多个块的 dblock，无法触发块级并行")
	}

	serialRoot := filepath.Join(base, "serial")
	parallelRoot := filepath.Join(base, "parallel")
	cloneTree(t, seed, serialRoot)
	cloneTree(t, seed, parallelRoot)

	serial := runFixtureVerify(t, serialRoot, false)
	parallel := runFixtureVerify(t, parallelRoot, true)

	if !reflect.DeepEqual(serial.report, parallel.report) {
		t.Fatalf("报告不一致\nserial:   %+v\nparallel: %+v", serial.report, parallel.report)
	}
	if !reflect.DeepEqual(serial.progress, parallel.progress) {
		t.Fatalf("进度事件不一致\nserial:   %+v\nparallel: %+v", serial.progress, parallel.progress)
	}
	if serial.plan.Signature != parallel.plan.Signature {
		t.Fatalf("verify plan 签名不一致: %s vs %s", serial.plan.Signature, parallel.plan.Signature)
	}
	var serialPlan, parallelPlan verifyPlanData
	if err := json.Unmarshal([]byte(serial.plan.Payload), &serialPlan); err != nil {
		t.Fatalf("解析串行 verify plan 失败: %v", err)
	}
	if err := json.Unmarshal([]byte(parallel.plan.Payload), &parallelPlan); err != nil {
		t.Fatalf("解析并行 verify plan 失败: %v", err)
	}
	if !reflect.DeepEqual(serialPlan, parallelPlan) {
		t.Fatalf("verify plan 内容不一致\nserial:   %+v\nparallel: %+v", serialPlan, parallelPlan)
	}
}
