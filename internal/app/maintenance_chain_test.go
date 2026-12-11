package app

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
)

// 本文件验证 app 层的真实维护链路 applyIncrementalMaintenance：
// 任务锁保护 → retention → compact → 锁释放 → 索引/卷文件一致。
//
// 注意规格 10.3 明确把“小卷合并触发”列为 v1 未实现项，compact 目前只实现
// 空卷与 25% 浪费阈值两个触发条件。因此这里验证的是链路安全性与统计日志，
// 不把“小卷被合并”当作可断言的行为。

// maintenanceLogSink 记录日志正文，便于断言 compact 统计日志。
type maintenanceLogSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *maintenanceLogSink) AddLog(_, _, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, msg)
}

func (s *maintenanceLogSink) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.lines))
	copy(out, s.lines)
	return out
}

func (s *maintenanceLogSink) joined() string {
	return strings.Join(s.snapshot(), "\n")
}

func (s *maintenanceLogSink) countSince(n int) []string {
	all := s.snapshot()
	if n < 0 || n > len(all) {
		n = 0
	}
	return all[n:]
}

// stepClock 是可推进的注入时钟，保证多次运行得到不同的版本时间戳。
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type maintenanceChainHarness struct {
	t        *testing.T
	source   string
	target   string
	dataDir  string
	indexDir string
	lockDir  string
	logDir   string
	store    *config.Store
	task     config.Task
	logger   *logfile.Logger
	sink     *maintenanceLogSink
	bus      *state.Bus
	pipeline *incr.Pipeline
	runner   *backupRunner
	clock    *stepClock
}

func newMaintenanceChainHarness(t *testing.T) *maintenanceChainHarness {
	t.Helper()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	dataDir := filepath.Join(root, "data")
	indexDir := filepath.Join(dataDir, "index")
	lockDir := filepath.Join(dataDir, "locks")
	logDir := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("创建源目录失败: %v", err)
	}

	store, err := config.Open(filepath.Join(dataDir, "backupd.db"))
	if err != nil {
		t.Fatalf("打开应用数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now().UTC().Format(time.RFC3339)
	task := config.Task{
		ID:               "inc-maint",
		Name:             "inc-maint",
		Type:             config.TaskTypeIncremental,
		Enabled:          true,
		SourcePath:       source,
		TargetPath:       target,
		Schedule:         "02:00",
		ScheduleDays:     "all",
		CompressionLevel: 6,
		Blocksize:        4 << 10,
		DblockSize:       16 << 10,
		KeepVersions:     2,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := store.CreateTask(context.Background(), &task); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}

	sink := &maintenanceLogSink{}
	logger, err := logfile.Open(logfile.Options{Dir: logDir, Level: "info", Sink: sink})
	if err != nil {
		t.Fatalf("打开日志失败: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })

	clock := &stepClock{now: time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)}
	bus := state.New(0)
	pipeline := incr.New(incr.Options{
		IndexDir: indexDir,
		LockDir:  lockDir,
		Log:      logger,
		Bus:      bus,
		Now:      clock.Now,
	})

	return &maintenanceChainHarness{
		t:        t,
		source:   source,
		target:   target,
		dataDir:  dataDir,
		indexDir: indexDir,
		lockDir:  lockDir,
		logDir:   logDir,
		store:    store,
		task:     task,
		logger:   logger,
		sink:     sink,
		bus:      bus,
		pipeline: pipeline,
		runner:   newBackupRunner(store, nil, pipeline, indexDir, lockDir, logger, bus),
		clock:    clock,
	}
}

// writeFiles 覆盖同一组文件名的不可压缩内容。每次运行都产生新块，且旧版本
// 删除后这些旧块不再被最新快照引用，retention 才能制造 compact 所需的浪费。
func (h *maintenanceChainHarness) writeFiles(run, count int) {
	h.t.Helper()
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("file%02d.bin", i)
		buf := make([]byte, 8<<10)
		r := rand.New(rand.NewSource(int64(run*1000 + i)))
		if _, err := r.Read(buf); err != nil {
			h.t.Fatalf("生成测试数据失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(h.source, name), buf, 0o644); err != nil {
			h.t.Fatalf("写入源文件 %s 失败: %v", name, err)
		}
	}
}

func (h *maintenanceChainHarness) openIndexDB() *index.DB {
	h.t.Helper()
	db, err := index.Open(filepath.Join(h.indexDir, h.task.ID+".db"))
	if err != nil {
		h.t.Fatalf("打开索引库失败: %v", err)
	}
	return db
}

func (h *maintenanceChainHarness) volumeCount(volumeType string) int {
	h.t.Helper()
	db := h.openIndexDB()
	defer func() { _ = db.Close() }()
	volumes, err := db.ListVolumes(context.Background(), volumeType)
	if err != nil {
		h.t.Fatalf("ListVolumes(%q) 失败: %v", volumeType, err)
	}
	return len(volumes)
}

// assertDBDiskConsistent 校验 remotevolume 记录与磁盘卷文件一一对应，
// 且不存在 temporary/pending 这类半提交状态。
func (h *maintenanceChainHarness) assertDBDiskConsistent(phase string) {
	h.t.Helper()
	ctx := context.Background()
	db := h.openIndexDB()
	defer func() { _ = db.Close() }()

	volumes, err := db.ListVolumes(ctx, "")
	if err != nil {
		h.t.Fatalf("%s: ListVolumes 失败: %v", phase, err)
	}
	if len(volumes) == 0 {
		h.t.Fatalf("%s: 索引库没有卷记录", phase)
	}

	diskFiles, err := volume.ScanLayout(h.target)
	if err != nil {
		h.t.Fatalf("%s: ScanLayout 失败: %v", phase, err)
	}
	diskNames := make(map[string]int64, len(diskFiles))
	for _, f := range diskFiles {
		diskNames[f.Name] = f.Size
	}

	dbNames := make(map[string]struct{}, len(volumes))
	for _, v := range volumes {
		if v.State != "uploaded" {
			h.t.Errorf("%s: 卷 %s 状态为 %q，期望 uploaded", phase, v.Name, v.State)
			continue
		}
		dbNames[v.Name] = struct{}{}
		path := volume.Path(h.target, v.Name)
		info, statErr := os.Stat(path)
		if statErr != nil {
			h.t.Errorf("%s: 卷 %s 在磁盘缺失: %v", phase, v.Name, statErr)
			continue
		}
		if !info.Mode().IsRegular() {
			h.t.Errorf("%s: 卷 %s 不是普通文件", phase, v.Name)
			continue
		}
		if info.Size() != v.Size {
			h.t.Errorf("%s: 卷 %s 磁盘大小 %d 与记录 %d 不一致", phase, v.Name, info.Size(), v.Size)
		}
		if size, ok := diskNames[v.Name]; !ok || size != info.Size() {
			h.t.Errorf("%s: 卷 %s 未被 ScanLayout 识别或大小不一致", phase, v.Name)
		}
	}
	for name := range diskNames {
		if _, ok := dbNames[name]; !ok {
			h.t.Errorf("%s: 磁盘存在未登记卷 %s", phase, name)
		}
	}
}

// TestApplyIncrementalMaintenanceChain 用真实增量 pipeline 生成 60+ 个小卷
// 与多个版本，再走 app 的维护入口验证锁保护、统计日志、锁释放与索引一致性。
func TestApplyIncrementalMaintenanceChain(t *testing.T) {
	h := newMaintenanceChainHarness(t)
	ctx := context.Background()

	// 阶段 A：直接跑 pipeline（不经 RunTask），累计小卷与版本，避免每次备份
	// 后自动维护提前回收空卷。
	const runs = 14
	for i := 0; i < runs; i++ {
		h.clock.Advance(time.Minute)
		h.writeFiles(i, 8)
		result, err := h.pipeline.Run(ctx, h.task)
		if err != nil {
			t.Fatalf("第 %d 次增量备份失败: %v", i+1, err)
		}
		if !result.NewVersion {
			t.Fatalf("第 %d 次增量备份未生成新版本", i+1)
		}
	}
	beforeBlocks := h.volumeCount("blocks")
	if beforeBlocks < 60 {
		t.Fatalf("小卷数量 = %d，期望 >= 60（测试参数不足以覆盖场景）", beforeBlocks)
	}
	if got := h.volumeCount("files"); got != runs {
		t.Fatalf("版本清单数 = %d，期望 %d", got, runs)
	}

	// 阶段 B：外部持有任务锁时，维护入口必须跳过，不能改动任何卷。
	logMark := len(h.sink.snapshot())
	held, acquired, err := h.runner.acquireTaskLock(h.task.ID)
	if err != nil || !acquired {
		t.Fatalf("预占任务锁 = %v/%v", acquired, err)
	}
	h.runner.applyIncrementalMaintenance(ctx, h.task)
	skipped := strings.Join(h.sink.countSince(logMark), "\n")
	if !strings.Contains(skipped, "跳过 retention/compact") {
		t.Fatalf("锁占用时应跳过维护，日志 = %q", skipped)
	}
	if strings.Contains(skipped, "compact 完成") {
		t.Fatalf("锁占用时不应执行 compact，日志 = %q", skipped)
	}
	if got := h.volumeCount("blocks"); got != beforeBlocks {
		t.Fatalf("锁占用时卷记录被改动: %d -> %d", beforeBlocks, got)
	}
	h.runner.releaseTaskLock(h.task.ID, held)

	// 阶段 C：正常调用维护入口，retention 删除旧版本后触发 compact。
	logMark = len(h.sink.snapshot())
	h.runner.applyIncrementalMaintenance(ctx, h.task)
	maintenanceLogs := strings.Join(h.sink.countSince(logMark), "\n")
	var summaries []string
	for _, line := range strings.Split(maintenanceLogs, "\n") {
		if strings.Contains(line, "保留清理删除") || strings.Contains(line, "compact 完成") || strings.Contains(line, "compact 回收") {
			summaries = append(summaries, line)
		}
	}
	t.Logf("维护统计摘要: %s", strings.Join(summaries, " | "))
	if !strings.Contains(maintenanceLogs, "保留清理删除") {
		t.Fatalf("维护日志缺少保留清理统计: %q", maintenanceLogs)
	}
	if !strings.Contains(maintenanceLogs, "compact 完成") {
		t.Fatalf("维护日志缺少 compact 统计: %q", maintenanceLogs)
	}
	if !strings.Contains(maintenanceLogs, "compact 回收") {
		t.Fatalf("维护日志缺少卷回收统计: %q", maintenanceLogs)
	}

	afterBlocks := h.volumeCount("blocks")
	if afterBlocks >= beforeBlocks {
		t.Fatalf("compact 未删除任何旧卷: %d -> %d", beforeBlocks, afterBlocks)
	}
	// 本用例的块大小与小卷阈值不匹配，主要验证空卷回收链路；
	// 小卷合并本身由 compact 包与 restore/rebuild 用例覆盖。
	t.Logf("dblock 数量: 维护前 %d 个，维护后 %d 个", beforeBlocks, afterBlocks)
	h.assertDBDiskConsistent("维护完成后")

	// 阶段 D：维护结束后任务锁已释放，同一任务可以再次运行与维护。
	later, acquired, err := h.runner.acquireTaskLock(h.task.ID)
	if err != nil || !acquired {
		t.Fatalf("维护后任务锁未释放 = %v/%v", acquired, err)
	}
	h.runner.releaseTaskLock(h.task.ID, later)

	h.clock.Advance(time.Minute)
	h.writeFiles(runs, 8)
	if err := h.runner.RunTask(ctx, h.task); err != nil {
		t.Fatalf("维护后再次运行任务失败: %v", err)
	}
	snap := h.bus.Snapshot()
	if !strings.Contains(snap.Message, "完成") {
		t.Fatalf("再次运行的结束摘要 = %q", snap.Message)
	}
	if snap.ErrorCount != 0 {
		t.Fatalf("再次运行 error_count = %d，期望 0", snap.ErrorCount)
	}
	h.assertDBDiskConsistent("再次运行后")

	// 再次维护同样不应遗留锁或半提交状态。
	h.runner.applyIncrementalMaintenance(ctx, h.task)
	again, acquired, err := h.runner.acquireTaskLock(h.task.ID)
	if err != nil || !acquired {
		t.Fatalf("二次维护后任务锁未释放 = %v/%v", acquired, err)
	}
	h.runner.releaseTaskLock(h.task.ID, again)
	h.assertDBDiskConsistent("二次维护后")
}
