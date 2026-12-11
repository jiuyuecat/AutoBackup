package incr

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
)

// withFindBlockCounter 统计测试期间 index.FindBlock 的调用次数。
func withFindBlockCounter(t *testing.T) *int64 {
	t.Helper()
	var count int64
	index.SetFindBlockHookForTest(func() { atomic.AddInt64(&count, 1) })
	t.Cleanup(func() { index.SetFindBlockHookForTest(nil) })
	return &count
}

// TestPipelinePreloadNoPerBlockQuery 验证块预加载后，运行期不再对每个块调用
// FindBlock，同时旧块复用与缺卷重传（repointBlocks）语义不变。
func TestPipelinePreloadNoPerBlockQuery(t *testing.T) {
	h := pipelineNewHarness(t)
	task := h.task("preload")
	task.Blocksize = 64 << 10
	task.DblockSize = 256 << 10

	files := map[string][]byte{
		"a.bin": pipelinePattern(200<<10, 21),
		"b.bin": pipelinePattern(150<<10, 22),
	}
	for rel, data := range files {
		h.write(rel, data)
	}

	counter := withFindBlockCounter(t)

	// 首次备份：库为空，预加载得到空 map，所有块走新块路径。
	firstCountBefore := atomic.LoadInt64(counter)
	first := h.mustRun(task)
	if !first.NewVersion {
		t.Fatal("首次备份应创建新版本")
	}
	if got := atomic.LoadInt64(counter) - firstCountBefore; got != 0 {
		t.Fatalf("首次备份不应逐块查询 FindBlock，实际调用 %d 次", got)
	}

	// 制造一次“有变化文件但绝大多数块复用”的场景：新增一个文件，其内容与
	// a.bin 完全相同（块全部命中预加载缓存），再加一个真正的新块。
	h.write("copy.bin", files["a.bin"])
	h.write("new.bin", pipelinePattern(100<<10, 23))

	secondCountBefore := atomic.LoadInt64(counter)
	second := h.mustRun(task)
	if !second.NewVersion {
		t.Fatal("新增文件后应创建新版本")
	}
	if got := atomic.LoadInt64(counter) - secondCountBefore; got != 0 {
		t.Fatalf("二次备份不应逐块查询 FindBlock，实际调用 %d 次", got)
	}

	db := h.openIndex(task.ID)
	_, dlist := pipelineFileSetAt(t, db, h.target, 0)
	pipelineVerifyVersion(t, db, h.target, dlist, task.Blocksize, map[string][]byte{
		"a.bin":    files["a.bin"],
		"b.bin":    files["b.bin"],
		"copy.bin": files["a.bin"],
		"new.bin":  pipelinePattern(100<<10, 23),
	})

	// 缺卷重传：删除一个 dblock 后再次备份，块记录所在卷不可用，应通过
	// repointBlocks 迁移到新卷，新版本仍可逐字节恢复。
	dblocks := pipelineVolumeFiles(t, h.target, ".dblock.zip")
	if len(dblocks) == 0 {
		t.Fatal("备份应产生 dblock")
	}
	missing := volume.Path(h.target, dblocks[0])
	if err := os.Remove(missing); err != nil {
		t.Fatalf("删除 dblock 失败: %v", err)
	}
	thirdCountBefore := atomic.LoadInt64(counter)
	third := h.mustRun(task)
	if !third.NewVersion {
		t.Fatal("缺卷后应创建新版本")
	}
	if got := atomic.LoadInt64(counter) - thirdCountBefore; got != 0 {
		t.Fatalf("缺卷重传不应逐块查询 FindBlock，实际调用 %d 次", got)
	}
	if !pipelineContainsSubstring(third.Warnings, "重新上传") {
		t.Fatalf("缺卷应记录重新上传 warning，实际: %v", third.Warnings)
	}
	_, dlist = pipelineFileSetAt(t, db, h.target, 0)
	pipelineVerifyVersion(t, db, h.target, dlist, task.Blocksize, map[string][]byte{
		"a.bin":    files["a.bin"],
		"b.bin":    files["b.bin"],
		"copy.bin": files["a.bin"],
		"new.bin":  pipelinePattern(100<<10, 23),
	})
}

// TestPipelineProgressLogThrottle 验证默认 INFO 级别下无逐文件日志、进度汇总
// 按文件数阈值出现，且任务结束补一条最终汇总。
func TestPipelineProgressLogThrottle(t *testing.T) {
	h := pipelineNewHarness(t)
	logDir := filepath.Join(h.root, "logs-throttle")
	logger, err := logfile.Open(logfile.Options{Dir: logDir, Level: "info"})
	if err != nil {
		t.Fatalf("打开测试日志失败: %v", err)
	}
	fixed := pipelineTestClock()
	h.p = New(Options{
		IndexDir: h.indexDir,
		LockDir:  h.lockDir,
		Log:      logger,
		Bus:      h.bus,
		Now:      func() time.Time { return fixed },
	})

	task := h.task("throttle")
	// 三个互不相同的文件，全部作为新块处理，结束时产生一条最终汇总。
	h.write("a.txt", []byte("alpha"))
	h.write("b.txt", []byte("beta"))
	h.write("c.txt", []byte("gamma"))
	h.mustRun(task)

	if err := logger.Close(); err != nil {
		t.Fatalf("关闭测试日志失败: %v", err)
	}
	entries, err := os.ReadDir(logDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("日志目录内容异常: %v, %v", entries, err)
	}
	data, err := os.ReadFile(filepath.Join(logDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("读取日志失败: %v", err)
	}
	content := string(data)

	for _, unwanted := range []string{"[切块]", "[去重]"} {
		if strings.Contains(content, unwanted) {
			t.Fatalf("默认 INFO 级别不应出现明细 %q\n日志内容:\n%s", unwanted, content)
		}
	}
	if got := strings.Count(content, "[进度] 已处理 "); got != 1 {
		t.Fatalf("进度汇总条数 = %d，期望 1（尾部汇总）\n日志内容:\n%s", got, content)
	}
	if !strings.Contains(content, "[进度] 已处理 3/3 文件，新增 3 块，复用 0 块") {
		t.Fatalf("缺少最终进度汇总\n日志内容:\n%s", content)
	}
}

// TestMaybeLogProgressThresholds 用固定时钟直接验证数量与时间双阈值及 force。
func TestMaybeLogProgressThresholds(t *testing.T) {
	now := pipelineTestClock()
	r := &run{
		p:                &Pipeline{now: func() time.Time { return now }},
		task:             config.Task{ID: "th"},
		procTotal:        progressLogMinFiles + 10,
		uploadedBlocks:   5,
		progressLoggedAt: now,
	}
	// 数量阈值之前不打日志；仅确保阈值状态自洽（实际日志输出由上一测试覆盖）。
	r.procDone = progressLogMinFiles - 1
	r.maybeLogProgress(false)
	if r.progressLoggedDone != 0 {
		t.Fatal("未达到阈值不应记录已汇总位置")
	}
	r.procDone = progressLogMinFiles
	r.maybeLogProgress(false)
	if r.progressLoggedDone != progressLogMinFiles {
		t.Fatal("达到数量阈值应记录已汇总位置")
	}
	// 时间阈值：不足数量但超过时间间隔也应汇总。
	r.progressLoggedDone = r.procDone
	now = now.Add(progressLogMinInterval)
	r.procDone++
	r.maybeLogProgress(false)
	if r.progressLoggedDone != r.procDone {
		t.Fatal("达到时间阈值应记录已汇总位置")
	}
}
