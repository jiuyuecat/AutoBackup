package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"autobackup/internal/backup/full"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
)

// runHistoryTimeout 限制退出/取消时写运行历史的等待时间，避免数据库繁忙卡住进程退出。
const runHistoryTimeout = 5 * time.Second

// backupRunner 是调度器注入的任务执行器：调用全量引擎并维护 run_history。
// 增量引擎在 P2 接入后按任务类型分派。
type backupRunner struct {
	store  *config.Store
	engine *full.Engine
	log    *logfile.Logger
}

func newBackupRunner(store *config.Store, engine *full.Engine, log *logfile.Logger) *backupRunner {
	return &backupRunner{store: store, engine: engine, log: log}
}

// RunTask 执行一次备份并写入运行历史；运行历史的写入失败不影响备份结果。
func (r *backupRunner) RunTask(ctx context.Context, task config.Task) error {
	if task.Type != config.TaskTypeFull {
		return fmt.Errorf("任务 %s 的类型 %q 尚未实现（增量引擎将在 P2 接入）", task.ID, task.Type)
	}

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

	result, runErr := r.engine.Run(ctx, task)

	finishedAt := time.Now().UTC()
	status := "done"
	switch {
	case ctx.Err() != nil:
		status = "cancelled"
	case runErr != nil:
		status = "error"
	}
	history.FinishedAt = finishedAt.Format(time.RFC3339)
	history.Status = status
	history.FilesTotal = result.Files
	history.FilesDone = result.Files
	history.BytesTotal = result.Bytes
	history.BytesDone = result.Bytes
	history.Output = result.OutputPath
	if runErr != nil {
		history.Error = runErr.Error()
	}
	if len(result.Warnings) > 0 && history.Output != "" {
		// run_history 没有独立警告列；把警告摘要追加到 output 后，便于历史页排查。
		history.Output = fmt.Sprintf("%s（%d 条警告，详见日志）", history.Output, len(result.Warnings))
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

// newRunID 生成运行历史 ID：8 字节随机数的十六进制。
func newRunID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}
