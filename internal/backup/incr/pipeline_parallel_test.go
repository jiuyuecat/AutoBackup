package incr

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"autobackup/internal/backup/incr/volume"
)

// withChunkWorkers 在测试期间替换默认 worker 数与 CPU 数，结束时恢复。
// 用于显式覆盖串行（1 worker）与多 worker 两条路径。
func withChunkWorkers(t *testing.T, defaultWorkers, cpuValue int) {
	t.Helper()
	oldDefault, oldCPU := chunkDefaultWorkers, chunkWorkerCPU
	chunkDefaultWorkers = defaultWorkers
	chunkWorkerCPU = func() int { return cpuValue }
	t.Cleanup(func() {
		chunkDefaultWorkers = oldDefault
		chunkWorkerCPU = oldCPU
	})
}

// TestChunkWorkerCount 验证 worker 数按 CPU 核数开启、CPU 读不到时取默认值、
// 以及按文件数裁剪；多核机器不再被固定上限截断。
func TestChunkWorkerCount(t *testing.T) {
	// files<=1 固定返回 1。
	withChunkWorkers(t, 4, 8)
	if got := chunkWorkerCount(0); got != 1 {
		t.Fatalf("无文件时 worker 数 = %d, want 1", got)
	}
	if got := chunkWorkerCount(1); got != 1 {
		t.Fatalf("单文件时 worker 数 = %d, want 1", got)
	}

	// CPU=8：按核数开启，文件数足够时不再被 16 之类的固定上限截断。
	if got := chunkWorkerCount(100); got != 8 {
		t.Fatalf("CPU=8 多文件时 worker 数 = %d, want 8", got)
	}
	// CPU=64：验证 64 核机器按 64 开 worker，不被截断到 16。
	withChunkWorkers(t, 4, 64)
	if got := chunkWorkerCount(100); got != 64 {
		t.Fatalf("CPU=64 多文件时 worker 数 = %d, want 64", got)
	}
	// CPU 数大于文件数时按文件数裁剪。
	if got := chunkWorkerCount(3); got != 3 {
		t.Fatalf("CPU=64、3 文件时 worker 数 = %d, want 3", got)
	}

	// CPU 读不到（0 或负数）时取默认值 4。
	withChunkWorkers(t, 4, 0)
	if got := chunkWorkerCount(100); got != 4 {
		t.Fatalf("CPU=0 时 worker 数 = %d, want 默认 4", got)
	}
	withChunkWorkers(t, 4, -1)
	if got := chunkWorkerCount(100); got != 4 {
		t.Fatalf("CPU=-1 时 worker 数 = %d, want 默认 4", got)
	}
}

// TestChunkBudget 验证字节预算的申请/归还与取消唤醒语义。
func TestChunkBudget(t *testing.T) {
	b := newChunkBudget(5)
	if err := b.acquire(context.Background(), 3); err != nil {
		t.Fatalf("第一次申请失败: %v", err)
	}
	if err := b.acquire(context.Background(), 2); err != nil {
		t.Fatalf("第二次申请失败: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.acquire(ctx, 1) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消后申请错误 = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("取消未唤醒等待者")
	}

	b.release(3)
	if err := b.acquire(context.Background(), 3); err != nil {
		t.Fatalf("归还后申请失败: %v", err)
	}
}

// TestPipelineParallelDeterministic 验证并行切块后的产物确定性：同样输入
// 在 1 worker 与 8 worker 下分别运行，dblock 的块顺序（由 dindex 的块哈希
// 序列体现）与 dlist 的块引用必须完全一致，文件内容逐字节一致。
func TestPipelineParallelDeterministic(t *testing.T) {
	// 构造多个文件、多块文件与 blocklist，覆盖并行与串行混合路径。
	build := func(h *pipelineHarness) {
		h.write("a.bin", pipelinePattern(2*1024*1024+123, 1)) // 3 块 + blocklist
		h.write("b.bin", pipelinePattern(1024*1024+77, 2))    // 2 块 + blocklist
		h.write("c.txt", []byte("small-c"))
		h.write("d.txt", []byte("small-d"))
		h.write("e.bin", pipelinePattern(3*1024*1024+999, 7))
	}

	// 在两个独立 harness 上运行并比较 dlist 与 dindex 块顺序。
	compare := func(workersA, workersB int) {
		collect := func(workers int) ([]string, []string, map[string][]byte) {
			h := pipelineNewHarness(t)
			withChunkWorkers(t, workers, workers)
			task := h.task("parallel-det")
			task.Blocksize = 512 << 10
			task.DblockSize = 1 << 20
			build(h)
			if _, err := h.run(task); err != nil {
				t.Fatalf("workers=%d 运行失败: %v", workers, err)
			}

			db := h.openIndex(task.ID)
			sets, err := db.ListFileSets(context.Background())
			if err != nil || len(sets) != 1 {
				t.Fatalf("workers=%d 版本列表异常", workers)
			}
			dlistVol, err := db.GetVolume(context.Background(), sets[0].VolumeID)
			if err != nil {
				t.Fatal(err)
			}
			dlist, err := volume.ReadFileList(volume.Path(h.target, dlistVol.Name))
			if err != nil {
				t.Fatal(err)
			}
			var blockHashes, listHashes []string
			for _, rec := range dlist.Files {
				if rec.BlockHash != "" {
					blockHashes = append(blockHashes, rec.BlockHash)
				}
				listHashes = append(listHashes, rec.BlockLists...)
			}

			// dindex 中的块顺序（按卷名排序后拼接，跨卷顺序随封卷顺序确定）。
			var idxFiles []string
			for _, entry := range mustScanLayout(t, h.target) {
				if bytes.HasSuffix([]byte(entry), []byte(".dindex.zip")) {
					idxFiles = append(idxFiles, entry)
				}
			}
			sort.Strings(idxFiles)
			var dindexOrder []string
			for _, name := range idxFiles {
				idx, err := volume.ReadIndexVolume(volume.Path(h.target, name))
				if err != nil {
					t.Fatal(err)
				}
				for _, ref := range idx.Volume.Blocks {
					dindexOrder = append(dindexOrder, ref.Hash)
				}
			}

			contents := map[string][]byte{}
			for _, rec := range dlist.Files {
				contents[rec.Path] = pipelineReadRecord(t, db, h.target, rec, task.Blocksize)
			}
			return dindexOrder, append(append([]string{}, blockHashes...), listHashes...), contents
		}

		idxA, refsA, contentA := collect(workersA)
		idxB, refsB, contentB := collect(workersB)
		if len(idxA) != len(idxB) {
			t.Fatalf("dindex 块数不同: workers=%d 得到 %d, workers=%d 得到 %d",
				workersA, len(idxA), workersB, len(idxB))
		}
		for i := range idxA {
			if idxA[i] != idxB[i] {
				t.Fatalf("dindex 块顺序在第 %d 项不同: %s vs %s", i, idxA[i], idxB[i])
			}
		}
		if len(refsA) != len(refsB) {
			t.Fatalf("dlist 块引用数不同: %d vs %d", len(refsA), len(refsB))
		}
		for i := range refsA {
			if refsA[i] != refsB[i] {
				t.Fatalf("dlist 块引用第 %d 项不同: %s vs %s", i, refsA[i], refsB[i])
			}
		}
		for path, want := range contentA {
			got, ok := contentB[path]
			if !ok || !bytes.Equal(got, want) {
				t.Fatalf("文件 %s 内容不一致（workers=%d vs %d）", path, workersA, workersB)
			}
		}
	}

	compare(1, 8)
	compare(4, 2)
}

// mustScanLayout 返回目标目录中所有卷文件名。
func mustScanLayout(t *testing.T, target string) []string {
	t.Helper()
	files, err := volume.ScanLayout(target)
	if err != nil {
		t.Fatalf("扫描目标布局失败: %v", err)
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Name)
	}
	return names
}

// TestPipelineParallelCancellation 验证取消能快速中断所有 worker：取消后
// 立即返回 context.Canceled，不留临时卷，旧版本不受影响。
func TestPipelineParallelCancellation(t *testing.T) {
	withChunkWorkers(t, 8, 8)
	h := pipelineNewHarness(t)
	task := h.task("parallel-cancel")
	task.Blocksize = 32 << 10
	task.DblockSize = 128 << 10
	// 初始版本，用于验证取消后旧版本仍可读。
	for i := 0; i < 8; i++ {
		h.write(pipelineCancelName("old", i), pipelinePattern(2048, i))
	}
	h.mustRun(task)

	// 大量不可压缩文件，保证处理阶段有足够多任务在并行。
	for i := 0; i < 400; i++ {
		h.write(pipelineCancelName("new", i), pipelineRandomBytes(t, 4096))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var canceledFiles int64
	go func() {
		deadline := time.After(15 * time.Second)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-deadline:
				return
			case <-ticker.C:
				for _, active := range h.bus.Snapshot().Active {
					if active.TaskID == task.ID && active.Phase == "processing" && active.FilesDone >= 40 {
						atomic.StoreInt64(&canceledFiles, active.FilesDone)
						cancel()
						return
					}
				}
			}
		}
	}()

	start := time.Now()
	result, err := h.p.Run(ctx, task)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后错误 = %v, want context.Canceled", err)
	}
	if result.NewVersion {
		t.Fatal("取消的运行不应创建新版本")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("取消后耗时过长: %s", elapsed)
	}
	if got := atomic.LoadInt64(&canceledFiles); got < 40 {
		t.Fatalf("取消前已处理文件数 = %d, want >= 40", got)
	}
	if residue := pipelineTmpResidue(t, h.target, task.ID); len(residue) != 0 {
		t.Fatalf("取消后仍有临时文件残留: %v", residue)
	}
}
