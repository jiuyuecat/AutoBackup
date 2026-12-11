package repairjob

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/orphan"
	"autobackup/internal/config"
)

// normalizeCleanupMode 校验清理方式；空值按 quarantine 处理。
func normalizeCleanupMode(mode orphan.CleanupMode) (orphan.CleanupMode, error) {
	switch orphan.CleanupMode(strings.ToLower(strings.TrimSpace(string(mode)))) {
	case "":
		return orphan.ModeQuarantine, nil
	case orphan.ModeQuarantine:
		return orphan.ModeQuarantine, nil
	case orphan.ModeDelete:
		return orphan.ModeDelete, nil
	default:
		return "", fmt.Errorf("清理方式 %q 无效：只支持 quarantine、delete", mode)
	}
}

// AnalyzeOrphans 读取任务并分析目标目录中索引库未记录的卷。只读，不创建
// 索引库。非增量任务返回 ErrUnsupportedTask；任务正在备份或已有排队/运行中
// 的维护作业时分别返回 ErrTaskBusy / ErrDuplicateJob。
func (m *Manager) AnalyzeOrphans(ctx context.Context, taskID string) (orphan.Report, error) {
	var empty orphan.Report
	if ctx == nil {
		return empty, errors.New("分析未记录卷的上下文不能为空")
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if strings.TrimSpace(m.dataDir) == "" {
		return empty, errors.New("校验/修复管理器缺少数据目录")
	}
	if m.store == nil {
		return empty, errors.New("任务存储未配置")
	}

	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return empty, errors.New("任务 ID 不能为空")
	}
	task, err := m.store.GetTask(ctx, taskID)
	if err != nil {
		if errors.Is(err, config.ErrNotFound) {
			return empty, fmt.Errorf("任务 %q 不存在: %w", taskID, config.ErrNotFound)
		}
		return empty, fmt.Errorf("读取任务 %q 失败: %w", taskID, err)
	}
	if task.Type != config.TaskTypeIncremental {
		return empty, fmt.Errorf("%w：任务 %s 的类型为 %s", ErrUnsupportedTask, task.ID, task.Type)
	}
	if err := m.ensureTaskIdle(task.ID); err != nil {
		return empty, err
	}

	m.mu.Lock()
	duplicate := m.hasActiveTaskLocked(task.ID)
	m.mu.Unlock()
	if duplicate {
		return empty, fmt.Errorf("%w：任务 %s", ErrDuplicateJob, task.ID)
	}

	db, err := openIndexIfExists(filepath.Join(m.dataDir, "index", task.ID+".db"))
	if err != nil {
		return empty, err
	}
	if db != nil {
		defer func() {
			if closeErr := db.Close(); closeErr != nil {
				m.logWarn("关闭索引库失败: %v", closeErr)
			}
		}()
	}

	return orphan.Analyze(ctx, orphan.Options{Task: task, DB: db, Log: m.log})
}

// executeCleanup 打开现有索引库（不存在时传 nil）并调用清理入口。
func (m *Manager) executeCleanup(ctx context.Context, entry *jobEntry) jobOutcome {
	db, err := openIndexIfExists(filepath.Join(m.dataDir, "index", entry.job.TaskID+".db"))
	if err != nil {
		return jobOutcome{err: err}
	}
	if db != nil {
		defer func() {
			if closeErr := db.Close(); closeErr != nil {
				m.logWarn("关闭索引库失败: %v", closeErr)
			}
		}()
	}

	result, err := m.runCleanup(ctx, orphan.CleanupOptions{
		Task:           entry.task,
		DB:             db,
		Mode:           entry.cleanupMode,
		Names:          entry.names,
		Others:         entry.others,
		AllowProtected: entry.allowDList,
		Now:            m.now,
		Log:            m.log,
	})
	return jobOutcome{cleanup: &result, err: err}
}

// openIndexIfExists 打开已存在的索引库；路径不存在时返回 nil，绝不创建库。
func openIndexIfExists(path string) (*index.DB, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("检查索引库 %s 失败: %w", path, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("索引库路径不是文件: %s", path)
	}
	db, err := index.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开索引库失败: %w", err)
	}
	return db, nil
}
