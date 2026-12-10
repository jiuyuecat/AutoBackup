package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"autobackup/internal/backup/full"
	"autobackup/internal/backup/incr"
	"autobackup/internal/backup/incr/compact"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/reconcile"
	"autobackup/internal/backup/incr/retention"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
)

// runHistoryTimeout 限制退出/取消时写运行历史的等待时间，避免数据库繁忙卡住进程退出。
const runHistoryTimeout = 5 * time.Second

// backupRunner 是调度器注入的任务执行器：按任务类型调用全量或增量引擎，
// 并维护 run_history。
type backupRunner struct {
	store    *config.Store
	engine   *full.Engine
	pipeline *incr.Pipeline
	indexDir string
	log      *logfile.Logger
}

func newBackupRunner(store *config.Store, engine *full.Engine, pipeline *incr.Pipeline, indexDir string, log *logfile.Logger) *backupRunner {
	return &backupRunner{store: store, engine: engine, pipeline: pipeline, indexDir: indexDir, log: log}
}

// RunTask 执行一次备份并写入运行历史；运行历史的写入失败不影响备份结果。
func (r *backupRunner) RunTask(ctx context.Context, task config.Task) error {
	startedAt := time.Now().UTC()
	history := config.RunHistory{
		ID:        newRunID(),
		TaskID:    task.ID,
		Kind:      "backup",
		StartedAt: startedAt.Format(time.RFC3339),
		Status:    "running",
	}
	if err := r.store.InsertRun(ctx, &history); err != nil {
		r.log.Warn("[%s] 写入运行历史失败: %v", task.ID, err)
	}

	var (
		files    int64
		bytes    int64
		output   string
		warnings []string
		runErr   error
		noChange bool
	)
	switch task.Type {
	case config.TaskTypeFull:
		result, err := r.engine.Run(ctx, task)
		files, bytes, output, warnings, runErr = result.Files, result.Bytes, result.OutputPath, result.Warnings, err
	case config.TaskTypeIncremental:
		result, err := r.pipeline.Run(ctx, task)
		files, bytes, warnings, runErr = result.Files, result.Bytes, result.Warnings, err
		if result.NewVersion {
			output = "版本 " + result.Timestamp
		} else {
			noChange = true
		}
		if err == nil {
			// 规格 9.5：每次运行结束执行 retention 与按需 compact；
			// 维护失败只记日志，不影响已完成的备份。
			r.applyIncrementalMaintenance(ctx, task)
		}
	default:
		runErr = fmt.Errorf("任务 %s 的类型 %q 不受支持", task.ID, task.Type)
	}

	finishedAt := time.Now().UTC()
	status := "done"
	switch {
	case ctx.Err() != nil:
		status = "cancelled"
	case runErr != nil:
		status = "error"
	case noChange:
		status = "no_changes"
	}
	history.FinishedAt = finishedAt.Format(time.RFC3339)
	history.Status = status
	history.FilesTotal = files
	history.FilesDone = files
	history.BytesTotal = bytes
	history.BytesDone = bytes
	history.Output = output
	if runErr != nil {
		history.Error = runErr.Error()
	}
	if len(warnings) > 0 && history.Output != "" {
		// run_history 没有独立警告列；把警告摘要追加到 output 后，便于历史页排查。
		history.Output = fmt.Sprintf("%s（%d 条警告，详见日志）", history.Output, len(warnings))
	}

	updateCtx, cancel := context.WithTimeout(context.Background(), runHistoryTimeout)
	defer cancel()
	if err := r.store.UpdateRun(updateCtx, &history); err != nil {
		r.log.Error("[%s] 更新运行历史失败: %v", task.ID, err)
	}
	return runErr
}

// cleanupFullTasks 在启动时对全量任务执行残留 .tmp 与 keep_count 清理。
func cleanupFullTasks(ctx context.Context, store *config.Store, engine *full.Engine, log *logfile.Logger) {
	tasks, err := store.ListTasks(ctx)
	if err != nil {
		log.Warn("启动清理读取任务列表失败: %v", err)
		return
	}
	for _, task := range tasks {
		if task.Type != config.TaskTypeFull {
			continue
		}
		if err := engine.Cleanup(ctx, task); err != nil {
			log.Warn("[%s] 启动清理失败: %v", task.ID, err)
		}
	}
}

// reconcileIncrementalTasks 在调度器启动前对已存在索引库的增量任务执行一次
// 启动对账：清理临时残留、标记缺失卷、清理 temporary 卷与孤儿块。单个任务
// 失败只记日志，不阻止程序启动。
func reconcileIncrementalTasks(ctx context.Context, store *config.Store, dataDir string, log *logfile.Logger) {
	tasks, err := store.ListTasks(ctx)
	if err != nil {
		log.Warn("启动对账读取任务列表失败: %v", err)
		return
	}
	for _, task := range tasks {
		if task.Type != config.TaskTypeIncremental {
			continue
		}
		indexPath := filepath.Join(dataDir, "index", task.ID+".db")
		if _, err := os.Stat(indexPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// 从未运行过，没有可对账的卷；若目标目录已有清单卷，提示可以
				// 从卷重建索引（常见于索引库被删除或换 data-dir）。
				if count := countDListVolumes(task.TargetPath, task.ID); count > 0 {
					log.Warn("[%s] 索引库不存在，目标目录发现 %d 个版本清单；可在“校验与修复”中重建索引",
						task.ID, count)
				}
				continue
			}
			log.Warn("[%s] 检查索引库失败，跳过启动对账: %v", task.ID, err)
			continue
		}
		db, err := index.Open(indexPath)
		if err != nil {
			log.Warn("[%s] 打开索引库失败，跳过启动对账: %v", task.ID, err)
			continue
		}
		report, runErr := reconcile.Run(ctx, reconcile.Options{Task: task, DB: db, Log: log})
		closeErr := db.Close()
		if runErr != nil {
			log.Warn("[%s] 启动对账未完成: %v", task.ID, runErr)
		}
		if report.TemporaryRemoved > 0 || report.PendingRemoved > 0 || len(report.Missing) > 0 || len(report.Extra) > 0 || report.OrphanBlocks > 0 {
			log.Info("[%s] 启动对账: temporary=%d, pending=%d, missing=%d, extra=%d, orphan_blocks=%d",
				task.ID, report.TemporaryRemoved, report.PendingRemoved, len(report.Missing), len(report.Extra), report.OrphanBlocks)
		}
		if closeErr != nil {
			log.Warn("[%s] 关闭索引库失败: %v", task.ID, closeErr)
		}
	}
}

// applyIncrementalMaintenance 在增量备份成功后执行保留清理与按需 compact。
// 单独打开索引库：pipeline 已关闭自己的连接，单连接模式下不能复用。
func (r *backupRunner) applyIncrementalMaintenance(ctx context.Context, task config.Task) {
	if strings.TrimSpace(r.indexDir) == "" {
		return
	}
	db, err := index.Open(filepath.Join(r.indexDir, task.ID+".db"))
	if err != nil {
		if ctx.Err() == nil {
			r.log.Warn("[%s] 打开索引库执行保留清理失败: %v", task.ID, err)
		}
		return
	}
	defer func() { _ = db.Close() }()

	if task.KeepVersions > 0 || strings.TrimSpace(task.KeepTime) != "" {
		report, err := retention.Apply(ctx, db, task, task.TargetPath, r.log, time.Now)
		if err != nil {
			if ctx.Err() == nil {
				r.log.Warn("[%s] 保留清理失败: %v", task.ID, err)
			}
			return
		}
		if len(report.DeletedVersions) > 0 {
			r.log.Info("[%s] 保留清理删除 %d 个旧版本", task.ID, len(report.DeletedVersions))
		}
	}

	report, err := compact.Run(ctx, db, task, task.TargetPath, r.log, time.Now)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Warn("[%s] compact 失败: %v", task.ID, err)
		}
		return
	}
	if report.DeletedVolumes > 0 {
		r.log.Info("[%s] compact 回收 %d 个卷，释放 %d 字节", task.ID, report.DeletedVolumes, report.ReclaimedBytes)
	}
}

// countDListVolumes 统计目标目录顶层本任务的 dlist 清单卷数量；用于索引库
// 缺失时提示可以重建索引。读取失败返回 0。
func countDListVolumes(target, taskID string) int {
	if strings.TrimSpace(target) == "" || taskID == "" {
		return 0
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return 0
	}
	prefix := taskID + "_"
	count := 0
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".dlist.zip") {
			count++
		}
	}
	return count
}

// newRunID 生成运行历史 ID：8 字节随机数的十六进制。
func newRunID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}
