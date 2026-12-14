package restore

// 本文件验证增量导出的双缓冲流水线：后台生产者读批 N+1 与主 goroutine 写批 N
// 重叠、同一时刻最多两批数据驻留、取消后生产者退出且不泄漏 goroutine。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

// pipelineTrace 记录导出流水线事件，并提供“等待某批预读开始”的握手能力。
// prepare-* 事件来自生产者 goroutine，write-* 事件来自调用 ExportZip 的
// 主 goroutine；所有状态都在 mu 内访问。
type pipelineTrace struct {
	mu sync.Mutex

	// started[batch] 表示已观察到该批的 prepare-start；waiters 是该批的等待者。
	started map[int64]bool
	waiters map[int64][]chan struct{}

	// events 按发生顺序记录 "event:batch"，用于事后断言。
	events []string

	// live 是“已开始预读、尚未写完”的批数量；maxLive 记录峰值。
	live    int
	maxLive int

	// totalPrepare 是已观察到的 prepare-start 次数。
	totalPrepare int
}

func newPipelineTrace() *pipelineTrace {
	return &pipelineTrace{
		started: make(map[int64]bool),
		waiters: make(map[int64][]chan struct{}),
	}
}

// observe 是 exportPipelineObserver 的实现，必须并发安全。
func (p *pipelineTrace) observe(event string, batch int64) {
	p.mu.Lock()
	p.events = append(p.events, fmt.Sprintf("%s:%d", event, batch))
	switch event {
	case "prepare-start":
		p.started[batch] = true
		p.totalPrepare++
		p.live++
		if p.live > p.maxLive {
			p.maxLive = p.live
		}
		waiters := p.waiters[batch]
		delete(p.waiters, batch)
		for _, ch := range waiters {
			close(ch)
		}
	case "write-done":
		p.live--
	}
	p.mu.Unlock()
}

// waitPrepareStart 等待指定批的 prepare-start，最多 timeout。返回 false 表示
// 超时（说明该批预读没有在预期时间内启动）。
func (p *pipelineTrace) waitPrepareStart(batch int64, timeout time.Duration) bool {
	p.mu.Lock()
	if p.started[batch] {
		p.mu.Unlock()
		return true
	}
	ch := make(chan struct{})
	p.waiters[batch] = append(p.waiters[batch], ch)
	p.mu.Unlock()

	select {
	case <-ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

// snapshot 返回事件、峰值与预读批数的快照。
func (p *pipelineTrace) snapshot() (events []string, maxLive, totalPrepare int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.events...), p.maxLive, p.totalPrepare
}

// pipelineFixture 构造多卷、多文件版本。每个文件 3×4096=12KiB，配合 8KiB
// 预算即“一文件一批”，批数确定可断言。
func pipelineFixture(t *testing.T, fileCount int) (*prefetchFixture, [][]byte) {
	t.Helper()
	f := newPrefetchFixture(t)
	return f, f.build(fileCount, 4096)
}

// TestExportPipelineOverlapsReadAndWrite 证明写批 N 时生产者已开始读批 N+1：
// 在 write-start(N) 事件里同步等待 prepare-start(N+1)，只有流水线并行才能
// 满足；同时断言任一时刻驻留批数不超过 2（双缓冲上界）。
func TestExportPipelineOverlapsReadAndWrite(t *testing.T) {
	const fileCount = 60
	const budget = 8192 // 每文件 12KiB > budget → 一文件一批，共 60 批

	f, contents := pipelineFixture(t, fileCount)

	oldBudget, oldObserver := exportPrefetchBudget, exportPipelineObserver
	exportPrefetchBudget = budget
	trace := newPipelineTrace()
	// 包装观察者：每次 write-start(N) 在此等待生产者把 N+1 的读取真正启动
	// （prepare-start(N+1)）。最后一批没有后继批，无需等待。
	exportPipelineObserver = func(event string, batch int64) {
		trace.observe(event, batch)
		if event != "write-start" || batch+1 >= fileCount {
			return
		}
		if !trace.waitPrepareStart(batch+1, 5*time.Second) {
			t.Errorf("写批 %d 时未观察到批 %d 的预读启动：流水线没有并行读下一批", batch, batch+1)
		}
	}
	defer func() {
		exportPrefetchBudget, exportPipelineObserver = oldBudget, oldObserver
	}()

	var buf bytes.Buffer
	if _, err := ExportZip(context.Background(), ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.taskID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}, &buf); err != nil {
		t.Fatalf("导出失败: %v", err)
	}

	events, maxLive, totalPrepare := trace.snapshot()
	if totalPrepare != fileCount {
		t.Fatalf("预读批数 = %d，期望 %d（每文件一批）", totalPrepare, fileCount)
	}
	if maxLive > 2 {
		t.Fatalf("同时驻留的批数峰值 = %d，期望 <= 2（双缓冲）", maxLive)
	}
	if maxLive < 2 {
		t.Logf("事件序列: %v", events)
		t.Fatalf("同时驻留的批数峰值 = %d，期望 2：没有观察到读写重叠", maxLive)
	}

	// 输出内容仍与源一致（覆盖流水线顺序）。
	entries := exportEntries(t, exportReadZip(t, buf.Bytes()))
	if len(entries) != fileCount {
		t.Fatalf("导出条目数 = %d，期望 %d", len(entries), fileCount)
	}
	for i := 0; i < fileCount; i++ {
		name := fmt.Sprintf("f%03d.bin", i)
		file, ok := entries[name]
		if !ok {
			t.Fatalf("缺少条目 %s", name)
		}
		exportCheckFileEntry(t, file, contents[i])
	}
}

// TestExportPipelineNonFileOrder 验证目录/符号链接等非文件条目在流水线中仍按
// 原位置写出：用标准版本（含目录、空文件、符号链接、跨目录文件）在小预算下
// 对比关闭预取的旧路径，zip 字节必须完全一致。
func TestExportPipelineNonFileOrder(t *testing.T) {
	std := restoreBuildStandard(t)
	f := std.restoreFixture

	oldBudget, oldPrefetch := exportPrefetchBudget, exportPrefetchDisabled
	defer func() {
		exportPrefetchBudget, exportPrefetchDisabled = oldBudget, oldPrefetch
	}()

	opts := ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.task.ID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}
	export := func() []byte {
		var buf bytes.Buffer
		if _, err := ExportZip(context.Background(), opts, &buf); err != nil {
			t.Fatalf("导出失败: %v", err)
		}
		return buf.Bytes()
	}

	exportPrefetchDisabled = true
	exportPrefetchBudget = exportPrefetchBytes
	legacy := export()

	exportPrefetchDisabled = false
	// 小预算让多文件版本切成多批，覆盖“文件批—非文件条目—文件批”交替。
	exportPrefetchBudget = 4096
	pipelined := export()

	if !bytes.Equal(legacy, pipelined) {
		t.Fatalf("流水线导出与旧路径字节不一致：旧 %d 字节，新 %d 字节", len(legacy), len(pipelined))
	}
}

// TestExportPipelineCancelNoLeak 取消导出后 ExportZip 必须及时返回，且后台
// 生产者已退出（goroutine 数回到基线）。
func TestExportPipelineCancelNoLeak(t *testing.T) {
	const fileCount = 60
	const budget = 8192

	f, _ := pipelineFixture(t, fileCount)
	opts := ExportOptions{
		IndexDir:  f.indexDir,
		TaskID:    f.taskID,
		TargetDir: f.volumeDir,
		VersionID: f.filesetID,
	}

	oldBudget, oldObserver := exportPrefetchBudget, exportPipelineObserver
	exportPrefetchBudget = budget
	defer func() {
		exportPrefetchBudget, exportPipelineObserver = oldBudget, oldObserver
	}()

	// 先完整导出一次，让索引库连接池等一次性 goroutine 就位，得到稳定基线。
	if _, err := ExportZip(context.Background(), opts, &bytes.Buffer{}); err != nil {
		t.Fatalf("预热导出失败: %v", err)
	}
	baseline := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exportPipelineObserver = func(event string, batch int64) {
		// 第 2 批开始写时取消：此时生产者通常正在读第 3 批。
		if event == "write-start" && batch == 2 {
			cancel()
		}
	}

	done := make(chan error, 1)
	go func() {
		_, err := ExportZip(ctx, opts, &bytes.Buffer{})
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("取消后导出仍成功，期望返回取消错误")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消错误 = %v，期望 context.Canceled", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("取消后 ExportZip 未在 15 秒内返回，可能泄漏生产者 goroutine 或死锁")
	}

	// 生产者必须在 write 返回前被 wg.Wait 等待退出；给运行时一点回收时间后
	// 对比基线，确认没有残留 goroutine。
	deadline := time.Now().Add(5 * time.Second)
	for {
		current := runtime.NumGoroutine()
		if current <= baseline {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("取消导出后 goroutine 数 = %d，基线 %d：存在泄漏", current, baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
