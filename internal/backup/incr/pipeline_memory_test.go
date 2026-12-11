package incr

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/logfile"
)

// TestSealTaskLogReleasedAfterFlush 验证多卷封卷并 flush 后，sealTaskLog 本身
// 被释放；块 ID 回填结果仍然正确。不再持有任务引用意味着 GC 可以回收这些
// 临时快照，避免多卷运行期间内存随卷数线性增长。
func TestSealTaskLogReleasedAfterFlush(t *testing.T) {
	withChunkWorkers(t, 1, 1)
	withSealAsync(t, true)

	h := pipelineNewHarness(t)
	task := h.task("seal-release")
	task.Blocksize = 64 << 10
	task.DblockSize = 128 << 10
	for i := 0; i < 12; i++ {
		h.write(fmt.Sprintf("f%02d.bin", i), pipelineRandomBytes(t, 200<<10))
	}

	// 直接驱动 prepare/run，以便在 run 结束后（close 之前）检查内部字段。
	// 成功路径中 run -> flushSeals 清理任务日志。
	r, err := h.p.prepare(context.Background(), task)
	if err != nil {
		t.Fatalf("prepare 失败: %v", err)
	}
	if _, err := r.run(context.Background()); err != nil {
		t.Fatalf("run 失败: %v", err)
	}
	defer r.close()

	if r.sealTaskLog != nil {
		t.Fatalf("flush 后 sealTaskLog 未释放: 仍有 %d 条", len(r.sealTaskLog))
	}
	if len(r.createdVolumes) == 0 {
		t.Fatal("本次运行应提交至少一个卷")
	}
	// 块 ID 已回填：索引库中的块 ID 均非零。
	db := h.openIndex(task.ID)
	blocks, err := db.ListAllBlocks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) == 0 {
		t.Fatal("索引库中没有块")
	}
	for _, b := range blocks {
		if b.ID <= 0 {
			t.Fatalf("块 %s 的 ID 未回填: %d", b.Hash, b.ID)
		}
	}
}

// TestApplySealResultClearsTaskRefs 直接覆盖 applySealResult 的成功与失败路径：
// 不论是否出错，块的快照引用都应被清空，而 block ID 回填/错误收集不受影响。
func TestApplySealResultClearsTaskRefs(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("seal-apply-release")
	r, err := h.p.prepare(context.Background(), task)
	if err != nil {
		t.Fatalf("prepare 失败: %v", err)
	}
	defer r.close()

	key := blockKey{hash: "dummy-hash", size: 42}
	r.blocks[key] = &pendingBlock{newBlock: true}
	taskRef := &sealCommitTask{
		sealed:   &volume.SealedVolume{Name: "s.dblock.zip", Path: filepath.Join(h.target, "s.dblock.zip")},
		indexVol: &volume.SealedVolume{Name: "s.dindex.zip", Path: filepath.Join(h.target, "s.dindex.zip")},
		blocks:   []core.BlockRef{{Hash: key.hash, Size: key.size}},
		repoint:  map[blockKey]int64{key: 99},
		blockIDs: []int64{123},
		created:  []createdVolume{{dbID: 1, name: "s.dblock.zip"}},
	}
	r.applySealResult(taskRef)
	if taskRef.blocks != nil || taskRef.repoint != nil {
		t.Fatalf("成功路径未释放快照引用: blocks=%v repoint=%v", taskRef.blocks, taskRef.repoint)
	}
	if got := r.blocks[key].id; got != 123 {
		t.Fatalf("块 ID 回填失败: got %d, want 123", got)
	}
	if len(r.createdVolumes) != 1 {
		t.Fatalf("createdVolumes 数量 = %d, want 1", len(r.createdVolumes))
	}

	// 失败路径：错误仍被收集，引用同样释放。
	failRef := &sealCommitTask{
		sealed:   &volume.SealedVolume{Name: "f.dblock.zip", Path: filepath.Join(h.target, "f.dblock.zip")},
		indexVol: &volume.SealedVolume{Name: "f.dindex.zip", Path: filepath.Join(h.target, "f.dindex.zip")},
		blocks:   []core.BlockRef{{Hash: "failed", Size: 1}},
		repoint:  map[blockKey]int64{{hash: "failed", size: 1}: 7},
		err:      fmt.Errorf("模拟记账失败"),
	}
	r.applySealResult(failRef)
	if failRef.blocks != nil || failRef.repoint != nil {
		t.Fatalf("失败路径未释放快照引用: blocks=%v repoint=%v", failRef.blocks, failRef.repoint)
	}
	if r.sealErr == nil || r.sealErr.Error() != "模拟记账失败" {
		t.Fatalf("失败路径未收集错误: %v", r.sealErr)
	}
}

// TestRunWarnCapsResultWarnings 验证 Result.Warnings 最多保留最新
// maxRunWarnings 条警告，而 WARN 日志包含所有原文。
func TestRunWarnCapsResultWarnings(t *testing.T) {
	logDir := t.TempDir()
	logger, err := logfile.Open(logfile.Options{Dir: logDir, Level: "warn", Now: pipelineTestClock})
	if err != nil {
		t.Fatalf("打开日志失败: %v", err)
	}
	defer func() { _ = logger.Close() }()

	h := pipelineNewHarness(t)
	task := h.task("warn-cap")
	r, err := h.p.prepare(context.Background(), task)
	if err != nil {
		t.Fatalf("prepare 失败: %v", err)
	}
	defer r.close()
	r.p.log = logger

	const total = maxRunWarnings + 100
	for i := 0; i < total; i++ {
		r.warn("警告-%03d", i)
	}

	if len(r.warnings) != maxRunWarnings {
		t.Fatalf("warnings 条数 = %d, want %d", len(r.warnings), maxRunWarnings)
	}
	if first, last := r.warnings[0], r.warnings[len(r.warnings)-1]; first != fmt.Sprintf("警告-%03d", total-maxRunWarnings) || last != fmt.Sprintf("警告-%03d", total-1) {
		t.Fatalf("未保留最新 %d 条: 首=%q 末=%q", maxRunWarnings, first, last)
	}

	// 完整原文仍在 WARN 日志文件中（日志不受上限影响）。
	logs, err := filepath.Glob(filepath.Join(logDir, "*.log"))
	if err != nil || len(logs) == 0 {
		t.Fatalf("未找到日志文件: %v %v", logs, err)
	}
	data, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	for _, needle := range []string{"警告-000", fmt.Sprintf("警告-%03d", total-1)} {
		if !strings.Contains(content, needle) {
			t.Fatalf("WARN 日志缺少原文 %q", needle)
		}
	}
}

// TestPipelineResultWarningsCap 通过完整 Pipeline.Run 验证汇总警告也受上限约束。
// 在目标 tmp 目录创建 300 个带任务前缀的子目录，cleanTmp 会为它们各产生一条 warning。
func TestPipelineResultWarningsCap(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("warn-result-cap")
	tmpDir := volume.TempDir(h.target)
	const extra = 100
	for i := 0; i < maxRunWarnings+extra; i++ {
		if err := os.MkdirAll(filepath.Join(tmpDir, fmt.Sprintf("%s_dir-%03d", task.ID, i)), 0o755); err != nil {
			t.Fatalf("创建临时目录失败: %v", err)
		}
	}
	result, err := h.run(task)
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if len(result.Warnings) != maxRunWarnings {
		t.Fatalf("Result.Warnings 条数 = %d, want %d", len(result.Warnings), maxRunWarnings)
	}
	// 保留最新的目录警告（序号最大的一条）。
	want := fmt.Sprintf("跳过临时目录 %s", filepath.Join(tmpDir, fmt.Sprintf("%s_dir-%03d", task.ID, maxRunWarnings+extra-1)))
	if !pipelineContainsSubstring(result.Warnings, want) {
		t.Fatalf("Result.Warnings 未保留最新警告 %q", want)
	}
}
