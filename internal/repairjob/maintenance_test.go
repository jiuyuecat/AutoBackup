package repairjob

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"autobackup/internal/backup/incr/orphan"
	"autobackup/internal/backup/incr/rebuild"
	"autobackup/internal/backup/incr/repair"
	"autobackup/internal/config"
)

// newMaintenanceManager 构造注入了默认替身的管理器，避免测试意外调用真实引擎。
func newMaintenanceManager(t *testing.T, h *repairjobHarness, opts Options) *Manager {
	t.Helper()
	if opts.DataDir == "" {
		opts.DataDir = h.dataDir
	}
	if opts.Store == nil {
		opts.Store = h.store
	}
	if opts.Run == nil {
		opts.Run = func(context.Context, repair.Options) (repair.Report, error) {
			return repair.Report{}, nil
		}
	}
	if opts.RunRebuild == nil {
		opts.RunRebuild = func(context.Context, rebuild.Options) (rebuild.Report, error) {
			return rebuild.Report{}, errors.New("测试未注入重建引擎")
		}
	}
	if opts.RunCleanup == nil {
		opts.RunCleanup = func(context.Context, orphan.CleanupOptions) (orphan.Result, error) {
			return orphan.Result{}, errors.New("测试未注入清理引擎")
		}
	}
	return New(opts)
}

// writeTestVolume 按卷类型写入正确子目录：dlist 在根目录，dblock/dindex 在
// 对应子目录。
func writeTestVolume(t *testing.T, target, name, data string) {
	t.Helper()
	dir := target
	switch {
	case strings.HasSuffix(name, ".dblock.zip"):
		dir = filepath.Join(target, "dblock")
	case strings.HasSuffix(name, ".dindex.zip"):
		dir = filepath.Join(target, "dindex")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("写入测试卷 %s 失败: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("路径 %s 应不存在，实际 err = %v", path, err)
	}
}

// writePlainFile 在目标目录根下写入一个普通文件。
func writePlainFile(t *testing.T, target, name, data string) {
	t.Helper()
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(target, name), []byte(data), 0o644); err != nil {
		t.Fatalf("写入文件 %s 失败: %v", name, err)
	}
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}
	return string(data)
}

// TestSubmitSupportsAllModesAndRejectsInvalidMode 覆盖四种模式的提交与非法模式。
func TestSubmitSupportsAllModesAndRejectsInvalidMode(t *testing.T) {
	h := newRepairjobHarness(t)
	verifyTask := h.task("mode-verify", config.TaskTypeIncremental)
	repairTask := h.task("mode-repair", config.TaskTypeIncremental)
	rebuildTask := h.task("mode-rebuild", config.TaskTypeIncremental)
	cleanupTask := h.task("mode-cleanup", config.TaskTypeIncremental)
	writeTestVolume(t, cleanupTask.TargetPath, "mode-cleanup_b00000000000000000000000000000000.dblock.zip", "block")

	m := newMaintenanceManager(t, h, Options{
		RunRebuild: func(_ context.Context, opts rebuild.Options) (rebuild.Report, error) {
			if err := os.MkdirAll(filepath.Dir(opts.IndexPath), 0o755); err != nil {
				return rebuild.Report{}, err
			}
			if err := os.WriteFile(opts.IndexPath, []byte("rebuilt"), 0o644); err != nil {
				return rebuild.Report{}, err
			}
			return rebuild.Report{Versions: 1}, nil
		},
		RunCleanup: func(context.Context, orphan.CleanupOptions) (orphan.Result, error) {
			return orphan.Result{Quarantined: 1}, nil
		},
	})
	startRepairjobManager(t, m)

	cases := []struct {
		name     string
		request  SubmitRequest
		wantMode Mode
	}{
		{"verify", SubmitRequest{TaskID: verifyTask.ID, Mode: ModeVerify}, ModeVerify},
		{"repair", SubmitRequest{TaskID: repairTask.ID, Mode: ModeRepair}, ModeRepair},
		{"rebuild", SubmitRequest{TaskID: rebuildTask.ID, Mode: ModeRebuild}, ModeRebuild},
		{"cleanup", SubmitRequest{TaskID: cleanupTask.ID, Mode: ModeCleanup}, ModeCleanup},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, err := m.SubmitRequest(tc.request)
			if err != nil {
				t.Fatalf("提交 %s 模式失败: %v", tc.name, err)
			}
			if job.Mode != tc.wantMode {
				t.Fatalf("模式 = %q，期望 %q", job.Mode, tc.wantMode)
			}
			done := waitRepairjob(t, m, job.ID)
			if done.Status != StatusDone {
				t.Fatalf("状态 = %s，期望 done（%s）", done.Status, done.Error)
			}
		})
	}

	_, err := m.Submit("mode-verify", Mode("bogus"))
	if err == nil {
		t.Fatal("非法模式应返回错误")
	}
	for _, want := range []string{"verify", "repair", "rebuild", "cleanup"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误信息 %q 未列出模式 %q", err, want)
		}
	}
}

// TestSubmitCleanupRejectedWhenDlistUnrecorded 验证存在未记录 dlist 时清理被拒绝。
func TestSubmitCleanupRejectedWhenDlistUnrecorded(t *testing.T) {
	h := newRepairjobHarness(t)
	task := h.task("cleanup-protected", config.TaskTypeIncremental)
	writeTestVolume(t, task.TargetPath, "cleanup-protected_20261201_000000.dlist.zip", "list")

	m := newMaintenanceManager(t, h, Options{})
	_, err := m.SubmitRequest(SubmitRequest{TaskID: task.ID, Mode: ModeCleanup})
	if !errors.Is(err, orphan.ErrProtected) {
		t.Fatalf("清理提交错误 = %v，期望 ErrProtected", err)
	}
	mustNotExist(t, filepath.Join(h.dataDir, "index", task.ID+".db"))

	// 显式允许后可以连同 dlist 一起清理。
	job, err := m.SubmitRequest(SubmitRequest{
		TaskID:      task.ID,
		Mode:        ModeCleanup,
		CleanupMode: orphan.ModeQuarantine,
		AllowDList:  true,
	})
	if err != nil {
		t.Fatalf("允许 dlist 的清理提交失败: %v", err)
	}
	if job.Mode != ModeCleanup || job.Status != StatusQueued {
		t.Fatalf("清理作业快照 = %+v", job)
	}

	// 空目标目录：Items 与 Others 都为空，返回 ErrNothingToClean。注意任务
	// 默认共用同一个 TargetPath，这里改成独立空目录，避免其他任务的卷被
	// 识别为 Others。
	empty := h.task("cleanup-empty", config.TaskTypeIncremental)
	empty.TargetPath = filepath.Join(h.dataDir, "backup-empty")
	if err := os.MkdirAll(empty.TargetPath, 0o755); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}
	if err := h.store.UpdateTask(context.Background(), &empty); err != nil {
		t.Fatalf("更新任务目标目录失败: %v", err)
	}
	if _, err := m.SubmitRequest(SubmitRequest{TaskID: empty.ID, Mode: ModeCleanup}); !errors.Is(err, orphan.ErrNothingToClean) {
		t.Fatalf("空目录清理错误 = %v，期望 ErrNothingToClean", err)
	}
}

// TestAnalyzeOrphansWithoutIndexListsAllVolumes 验证缺失索引库时全部卷视为未记录。
func TestAnalyzeOrphansWithoutIndexListsAllVolumes(t *testing.T) {
	h := newRepairjobHarness(t)
	task := h.task("analyze-task", config.TaskTypeIncremental)
	writeTestVolume(t, task.TargetPath, "analyze-task_20261201_000000.dlist.zip", "list")
	writeTestVolume(t, task.TargetPath, "analyze-task_b00000000000000000000000000000000.dblock.zip", "block")
	writeTestVolume(t, task.TargetPath, "analyze-task_i00000000000000000000000000000000.dindex.zip", "index")
	writeTestVolume(t, task.TargetPath, "unrelated.txt", "ignored")

	m := newMaintenanceManager(t, h, Options{})
	report, err := m.AnalyzeOrphans(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("分析未记录卷失败: %v", err)
	}
	if len(report.Items) != 3 {
		t.Fatalf("未记录卷数量 = %d，期望 3：%+v", len(report.Items), report.Items)
	}
	if report.ByType["dlist"] != 1 || report.ByType["dblock"] != 1 || report.ByType["dindex"] != 1 {
		t.Errorf("ByType = %v", report.ByType)
	}
	if report.Recoverable != 1 {
		t.Errorf("Recoverable = %d，期望 1", report.Recoverable)
	}
	if report.TotalSize <= 0 || report.BlockedReason == "" {
		t.Errorf("报告缺少大小或阻塞原因: %+v", report)
	}
	mustNotExist(t, filepath.Join(h.dataDir, "index", task.ID+".db"))

	full := h.task("analyze-full", config.TaskTypeFull)
	if _, err := m.AnalyzeOrphans(context.Background(), full.ID); !errors.Is(err, ErrUnsupportedTask) {
		t.Errorf("非增量任务分析错误 = %v，期望 ErrUnsupportedTask", err)
	}
}

// TestRebuildJobReplacesIndexAndBacksUpOld 验证成功后启用新库并把旧库改名为 .bak。
func TestRebuildJobReplacesIndexAndBacksUpOld(t *testing.T) {
	h := newRepairjobHarness(t)
	task := h.task("rebuild-task", config.TaskTypeIncremental)

	indexDir := filepath.Join(h.dataDir, "index")
	indexPath := filepath.Join(indexDir, task.ID+".db")
	if err := os.MkdirAll(indexDir, 0o755); err != nil {
		t.Fatalf("创建索引目录失败: %v", err)
	}
	if err := os.WriteFile(indexPath, []byte("old-index"), 0o644); err != nil {
		t.Fatalf("写入旧索引库失败: %v", err)
	}
	if err := os.WriteFile(indexPath+"-wal", []byte("old-wal"), 0o644); err != nil {
		t.Fatalf("写入旧索引边文件失败: %v", err)
	}

	fixedNow := time.Date(2026, 12, 10, 15, 4, 5, 0, time.Local)
	var captured rebuild.Options
	m := newMaintenanceManager(t, h, Options{
		Now: func() time.Time { return fixedNow },
		RunRebuild: func(_ context.Context, opts rebuild.Options) (rebuild.Report, error) {
			captured = opts
			if err := os.MkdirAll(filepath.Dir(opts.IndexPath), 0o755); err != nil {
				return rebuild.Report{}, err
			}
			if err := os.WriteFile(opts.IndexPath, []byte("new-index"), 0o644); err != nil {
				return rebuild.Report{}, err
			}
			if err := os.WriteFile(opts.IndexPath+"-wal", []byte("new-wal"), 0o644); err != nil {
				return rebuild.Report{}, err
			}
			return rebuild.Report{
				Versions:  3,
				Files:     4,
				Blocks:    5,
				BlockSets: 6,
				Warnings:  []string{"重建警告"},
			}, nil
		},
	})
	startRepairjobManager(t, m)

	job, err := m.SubmitRequest(SubmitRequest{TaskID: task.ID, Mode: ModeRebuild})
	if err != nil {
		t.Fatalf("提交重建作业失败: %v", err)
	}
	done := waitRepairjob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("状态 = %s，期望 done（%s）", done.Status, done.Error)
	}
	if done.Rebuild == nil {
		t.Fatal("重建作业缺少 Rebuild 报告")
	}
	if done.Rebuild.Versions != 3 || done.Rebuild.Files != 4 || done.Rebuild.Blocks != 5 ||
		done.Rebuild.BlockSets != 6 {
		t.Errorf("重建报告不匹配: %+v", done.Rebuild)
	}
	if len(done.Warnings) != 1 || done.Warnings[0] != "重建警告" {
		t.Errorf("重建警告未复制: %v", done.Warnings)
	}
	if done.Report != nil {
		t.Errorf("重建作业不应带 repair 报告: %+v", done.Report)
	}

	wantBackup := indexPath + ".bak-20261210_150405"
	if done.Rebuild.IndexBackup != wantBackup {
		t.Errorf("IndexBackup = %q，期望 %q", done.Rebuild.IndexBackup, wantBackup)
	}
	if got := mustReadFile(t, indexPath); got != "new-index" {
		t.Errorf("正式索引库内容 = %q，期望 new-index", got)
	}
	if got := mustReadFile(t, indexPath+"-wal"); got != "new-wal" {
		t.Errorf("新索引 WAL 内容 = %q，期望 new-wal", got)
	}
	if got := mustReadFile(t, wantBackup); got != "old-index" {
		t.Errorf("旧索引备份内容 = %q，期望 old-index", got)
	}
	if got := mustReadFile(t, wantBackup+"-wal"); got != "old-wal" {
		t.Errorf("旧索引 WAL 备份内容 = %q，期望 old-wal", got)
	}

	wantTemp := filepath.Join(indexDir, "."+task.ID+".rebuild-"+job.ID+".db")
	if captured.IndexPath != wantTemp {
		t.Errorf("临时索引路径 = %q，期望 %q", captured.IndexPath, wantTemp)
	}
	if captured.TaskID != task.ID || captured.TargetDir != task.TargetPath {
		t.Errorf("重建参数不匹配: %+v", captured)
	}
	mustNotExist(t, wantTemp)
}

// TestRebuildFailureKeepsOldIndex 验证重建失败时旧库原样保留且临时库被清理。
func TestRebuildFailureKeepsOldIndex(t *testing.T) {
	h := newRepairjobHarness(t)
	task := h.task("rebuild-fail", config.TaskTypeIncremental)

	indexDir := filepath.Join(h.dataDir, "index")
	indexPath := filepath.Join(indexDir, task.ID+".db")
	if err := os.MkdirAll(indexDir, 0o755); err != nil {
		t.Fatalf("创建索引目录失败: %v", err)
	}
	if err := os.WriteFile(indexPath, []byte("old-index"), 0o644); err != nil {
		t.Fatalf("写入旧索引库失败: %v", err)
	}

	m := newMaintenanceManager(t, h, Options{
		RunRebuild: func(_ context.Context, opts rebuild.Options) (rebuild.Report, error) {
			if err := os.MkdirAll(filepath.Dir(opts.IndexPath), 0o755); err != nil {
				return rebuild.Report{}, err
			}
			if err := os.WriteFile(opts.IndexPath, []byte("partial"), 0o644); err != nil {
				return rebuild.Report{}, err
			}
			return rebuild.Report{Warnings: []string{"部分重建"}}, errors.New("重建失败测试")
		},
	})
	startRepairjobManager(t, m)

	job, err := m.SubmitRequest(SubmitRequest{TaskID: task.ID, Mode: ModeRebuild})
	if err != nil {
		t.Fatalf("提交重建作业失败: %v", err)
	}
	done := waitRepairjob(t, m, job.ID)
	if done.Status != StatusError {
		t.Fatalf("状态 = %s，期望 error", done.Status)
	}
	if !strings.Contains(done.Error, "重建失败测试") {
		t.Errorf("error = %q，期望包含引擎错误", done.Error)
	}
	if done.Rebuild != nil {
		t.Errorf("失败作业不应带重建报告: %+v", done.Rebuild)
	}
	if len(done.Warnings) != 1 || done.Warnings[0] != "部分重建" {
		t.Errorf("失败作业应保留重建警告: %v", done.Warnings)
	}
	if got := mustReadFile(t, indexPath); got != "old-index" {
		t.Errorf("旧索引库被修改: %q", got)
	}
	if matches, _ := filepath.Glob(indexPath + ".bak-*"); len(matches) != 0 {
		t.Errorf("失败时不应产生备份: %v", matches)
	}
	if matches, _ := filepath.Glob(filepath.Join(indexDir, "."+task.ID+".rebuild-*")); len(matches) != 0 {
		t.Errorf("失败后临时索引未清理: %v", matches)
	}
}

// TestRebuildCancelKeepsOldIndexAndDropsTemp 验证取消时旧库不动、临时库删除。
func TestRebuildCancelKeepsOldIndexAndDropsTemp(t *testing.T) {
	h := newRepairjobHarness(t)
	task := h.task("rebuild-cancel", config.TaskTypeIncremental)

	indexDir := filepath.Join(h.dataDir, "index")
	indexPath := filepath.Join(indexDir, task.ID+".db")
	if err := os.MkdirAll(indexDir, 0o755); err != nil {
		t.Fatalf("创建索引目录失败: %v", err)
	}
	if err := os.WriteFile(indexPath, []byte("old-index"), 0o644); err != nil {
		t.Fatalf("写入旧索引库失败: %v", err)
	}

	started := make(chan struct{})
	m := newMaintenanceManager(t, h, Options{
		RunRebuild: func(ctx context.Context, opts rebuild.Options) (rebuild.Report, error) {
			if err := os.MkdirAll(filepath.Dir(opts.IndexPath), 0o755); err != nil {
				return rebuild.Report{}, err
			}
			if err := os.WriteFile(opts.IndexPath, []byte("new-index"), 0o644); err != nil {
				return rebuild.Report{}, err
			}
			close(started)
			<-ctx.Done()
			// 模拟引擎在取消边界上仍返回成功：管理器必须丢弃临时库。
			return rebuild.Report{Versions: 9}, nil
		},
	})
	startRepairjobManager(t, m)

	job, err := m.SubmitRequest(SubmitRequest{TaskID: task.ID, Mode: ModeRebuild})
	if err != nil {
		t.Fatalf("提交重建作业失败: %v", err)
	}
	select {
	case <-started:
	case <-time.After(repairjobTestTimeout):
		t.Fatal("等待重建引擎启动超时")
	}
	if !m.Cancel(job.ID) {
		t.Fatal("取消重建作业失败")
	}
	done := waitRepairjob(t, m, job.ID)
	if done.Status != StatusCancelled {
		t.Fatalf("状态 = %s，期望 cancelled", done.Status)
	}
	if done.Rebuild != nil {
		t.Errorf("取消作业不应带重建报告: %+v", done.Rebuild)
	}
	if got := mustReadFile(t, indexPath); got != "old-index" {
		t.Errorf("取消后旧索引库被修改: %q", got)
	}
	if matches, _ := filepath.Glob(indexPath + ".bak-*"); len(matches) != 0 {
		t.Errorf("取消时不应产生备份: %v", matches)
	}
	if matches, _ := filepath.Glob(filepath.Join(indexDir, "."+task.ID+".rebuild-*")); len(matches) != 0 {
		t.Errorf("取消后临时索引未清理: %v", matches)
	}
}

// TestSubmitCleanupOthers 验证只点名 Others 时不受未记录 dlist 拒绝、Others
// 透传到清理引擎，并且 Items 为空但 Others 非空时不算 ErrNothingToClean。
func TestSubmitCleanupOthers(t *testing.T) {
	h := newRepairjobHarness(t)
	protected := h.task("cleanup-others-protected", config.TaskTypeIncremental)
	writeTestVolume(t, protected.TargetPath, "cleanup-others-protected_20261201_000000.dlist.zip", "list")
	writePlainFile(t, protected.TargetPath, "notes.txt", "notes")

	// 只有 Others、没有任何 Items 的任务：不应被判为 ErrNothingToClean。
	othersOnly := h.task("cleanup-others-only", config.TaskTypeIncremental)
	writePlainFile(t, othersOnly.TargetPath, "stray.bin", "stray")

	var captured []orphan.CleanupOptions
	m := newMaintenanceManager(t, h, Options{
		RunCleanup: func(_ context.Context, opts orphan.CleanupOptions) (orphan.Result, error) {
			captured = append(captured, opts)
			return orphan.Result{Quarantined: 1}, nil
		},
	})
	startRepairjobManager(t, m)

	// 存在未记录 dlist 时，只点名 Others 不应被 ErrProtected 拒绝。
	job, err := m.SubmitRequest(SubmitRequest{
		TaskID: protected.ID,
		Mode:   ModeCleanup,
		Others: []string{"notes.txt"},
	})
	if err != nil {
		t.Fatalf("只清理 Others 的提交失败: %v", err)
	}
	if done := waitRepairjob(t, m, job.ID); done.Status != StatusDone {
		t.Fatalf("状态 = %s，期望 done（%s）", done.Status, done.Error)
	}
	if len(captured) != 1 {
		t.Fatalf("清理引擎调用次数 = %d，期望 1", len(captured))
	}
	if len(captured[0].Names) != 0 {
		t.Errorf("Names = %v，期望为空", captured[0].Names)
	}
	if !slices.Equal(captured[0].Others, []string{"notes.txt"}) {
		t.Errorf("Others = %v，期望 [notes.txt]", captured[0].Others)
	}
	if captured[0].AllowProtected {
		t.Errorf("未设置 AllowDList 时不应放开 dlist 保护")
	}

	// Items 为空但 Others 非空：提交应成功。
	job, err = m.SubmitRequest(SubmitRequest{
		TaskID: othersOnly.ID,
		Mode:   ModeCleanup,
		Others: []string{"stray.bin"},
	})
	if err != nil {
		t.Fatalf("只有 Others 的提交失败: %v", err)
	}
	if done := waitRepairjob(t, m, job.ID); done.Status != StatusDone {
		t.Fatalf("状态 = %s，期望 done（%s）", done.Status, done.Error)
	}
}

// TestCleanupJobMapsResult 验证清理作业参数与结果映射到 Job.Cleanup。
func TestCleanupJobMapsResult(t *testing.T) {
	h := newRepairjobHarness(t)
	task := h.task("cleanup-job", config.TaskTypeIncremental)
	writeTestVolume(t, task.TargetPath, "cleanup-job_b00000000000000000000000000000000.dblock.zip", "block")

	var captured orphan.CleanupOptions
	m := newMaintenanceManager(t, h, Options{
		RunCleanup: func(_ context.Context, opts orphan.CleanupOptions) (orphan.Result, error) {
			captured = opts
			return orphan.Result{
				QuarantineDir: filepath.Join(task.TargetPath, "orphan-test"),
				Quarantined:   2,
				Deleted:       1,
				Skipped:       []string{"skip-me"},
				Bytes:         42,
			}, nil
		},
	})
	startRepairjobManager(t, m)

	job, err := m.SubmitRequest(SubmitRequest{TaskID: task.ID, Mode: ModeCleanup})
	if err != nil {
		t.Fatalf("提交清理作业失败: %v", err)
	}
	done := waitRepairjob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("状态 = %s，期望 done（%s）", done.Status, done.Error)
	}
	if done.Cleanup == nil {
		t.Fatal("清理作业缺少 Cleanup 结果")
	}
	if done.Cleanup.Quarantined != 2 || done.Cleanup.Deleted != 1 || done.Cleanup.Bytes != 42 {
		t.Errorf("Cleanup 结果不匹配: %+v", done.Cleanup)
	}
	if len(done.Cleanup.Skipped) != 1 || done.Cleanup.Skipped[0] != "skip-me" {
		t.Errorf("Skipped 未复制: %v", done.Cleanup.Skipped)
	}
	if len(done.Warnings) != 0 {
		t.Errorf("清理作业不应产生警告: %v", done.Warnings)
	}
	if captured.Mode != orphan.ModeQuarantine {
		t.Errorf("默认清理方式 = %q，期望 quarantine", captured.Mode)
	}
	if captured.Task.ID != task.ID || len(captured.Names) != 0 || captured.DB != nil {
		t.Errorf("清理参数不匹配: %+v", captured)
	}
	mustNotExist(t, filepath.Join(h.dataDir, "index", task.ID+".db"))

	if _, err := m.SubmitRequest(SubmitRequest{
		TaskID:      task.ID,
		Mode:        ModeCleanup,
		CleanupMode: orphan.CleanupMode("bogus"),
	}); err == nil || !strings.Contains(err.Error(), "清理方式") {
		t.Errorf("非法清理方式错误 = %v", err)
	}
}

// TestSubmitCleanupFiltersUnknownSelections 验证提交前用 Analyze 结果过滤
// Names/Others；全部无效直接报 ErrNothingToClean，不再先入队再失败。
func TestSubmitCleanupFiltersUnknownSelections(t *testing.T) {
	h := newRepairjobHarness(t)
	task := h.task("cleanup-filter", config.TaskTypeIncremental)
	volume := task.ID + "_b0123456789abcdef0123456789abcdef.dblock.zip"
	writeTestVolume(t, task.TargetPath, volume, "block")

	var captured orphan.CleanupOptions
	m := newMaintenanceManager(t, h, Options{
		RunCleanup: func(_ context.Context, opts orphan.CleanupOptions) (orphan.Result, error) {
			captured = opts
			return orphan.Result{Deleted: 1}, nil
		},
	})
	startRepairjobManager(t, m)

	for _, req := range []SubmitRequest{
		{TaskID: task.ID, Mode: ModeCleanup, Names: []string{"missing"}},
		{TaskID: task.ID, Mode: ModeCleanup, Others: []string{"missing.txt"}},
	} {
		if _, err := m.SubmitRequest(req); !errors.Is(err, orphan.ErrNothingToClean) {
			t.Fatalf("全部无效选择应返回 ErrNothingToClean，实际 %v", err)
		}
	}

	job, err := m.SubmitRequest(SubmitRequest{
		TaskID: task.ID,
		Mode:   ModeCleanup,
		Names:  []string{volume, "missing"},
	})
	if err != nil {
		t.Fatalf("混合选择提交失败: %v", err)
	}
	if done := waitRepairjob(t, m, job.ID); done.Status != StatusDone {
		t.Fatalf("作业状态 = %s（%s）", done.Status, done.Error)
	}
	if !slices.Equal(captured.Names, []string{volume}) {
		t.Fatalf("过滤后的 Names = %v, 期望 [%s]", captured.Names, volume)
	}
}
