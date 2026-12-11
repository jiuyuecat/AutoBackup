package full

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"autobackup/internal/config"
)

// backupZipPattern 匹配本任务生成的正式备份：{taskid}_{YYYYMMDD_HHMMSS}.zip，
// 同秒冲突时带 _2、_3 后缀。使用完整正则而不是简单前缀，避免误删其他任务
// （例如任务 dfk 与 dfk2）或目标目录里的无关文件。
func backupZipPattern(taskID string) *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(taskID) + `_\d{8}_\d{6}(?:_\d+)?\.zip$`)
}

// backupTmpPattern 匹配本任务的残留临时文件（含同秒冲突后缀）。
func backupTmpPattern(taskID string) *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(taskID) + `_\d{8}_\d{6}(?:_\d+)?\.zip\.tmp$`)
}

// Cleanup 执行启动清理：删除目标目录中本任务的残留 .zip.tmp，并在
// auto_delete && keep_count > 0 时按 mtime 倒序保留最新 keep_count 个正式 zip。
//
// 目标目录不存在时视为无残留可清理（与参考实现一致）；不是目录或不可读时
// 返回错误；单个文件删除失败只记 warning，不阻断其余清理。ctx 取消时返回 ctx.Err()。
func (e *Engine) Cleanup(ctx context.Context, task config.Task) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	lock, acquired, err := e.acquireTaskLock(task.ID)
	if err != nil {
		return err
	}
	if !acquired {
		e.warn("[%s] 任务锁被其他实例占用，跳过启动清理", task.ID)
		return nil
	}
	defer e.releaseTaskLock(lock)

	info, err := os.Stat(task.TargetPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取目标目录失败 %s: %w", task.TargetPath, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("目标路径不是目录: %s", task.TargetPath)
	}

	entries, err := os.ReadDir(task.TargetPath)
	if err != nil {
		return fmt.Errorf("读取目标目录失败 %s: %w", task.TargetPath, err)
	}

	e.cleanupEntries(ctx, task, true, entries, true)
	return ctx.Err()
}

// removeOldBackups 在成功备份后执行 keep_count 清理；失败只返回 warning 文本，
// 由调用方计入 Result.Warnings。不删除残留 tmp（启动清理负责）。
func (e *Engine) removeOldBackups(ctx context.Context, task config.Task) []string {
	entries, err := os.ReadDir(task.TargetPath)
	if err != nil {
		msg := fmt.Sprintf("读取目标目录失败 %s: %v", task.TargetPath, err)
		e.warn("[%s] %s", task.ID, msg)
		return []string{msg}
	}
	return e.cleanupEntries(ctx, task, false, entries, false)
}

// cleanupEntries 对目录项执行清理。startup 控制日志文案（启动清理 / 运行后清理），
// removeTmp 控制是否顺带删除残留临时文件。
func (e *Engine) cleanupEntries(ctx context.Context, task config.Task, startup bool, entries []fs.DirEntry, removeTmp bool) []string {
	var warnings []string
	tmpPattern := backupTmpPattern(task.ID)
	zipPattern := backupZipPattern(task.ID)

	if removeTmp {
		for _, entry := range entries {
			if ctx.Err() != nil {
				return warnings
			}
			name := entry.Name()
			if !tmpPattern.MatchString(name) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				warnings = append(warnings, e.cleanupWarn(task, fmt.Sprintf("无法读取临时文件信息 %s: %v", name, err)))
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			path := filepath.Join(task.TargetPath, name)
			if err := os.Remove(path); err != nil {
				warnings = append(warnings, e.cleanupWarn(task, fmt.Sprintf("启动清理临时文件失败 %s: %v", name, err)))
				continue
			}
			e.info("[%s] 启动清理: 删除残留临时文件 %s", task.ID, name)
		}
	}

	if !task.AutoDelete || task.KeepCount <= 0 {
		return warnings
	}

	type backupFile struct {
		name string
		mod  time.Time
	}
	backups := make([]backupFile, 0, len(entries))
	for _, entry := range entries {
		if ctx.Err() != nil {
			return warnings
		}
		name := entry.Name()
		if !zipPattern.MatchString(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			warnings = append(warnings, e.cleanupWarn(task, fmt.Sprintf("无法读取备份文件信息 %s: %v", name, err)))
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		backups = append(backups, backupFile{name: name, mod: info.ModTime()})
	}

	// 最新的在前；mtime 相同（粗粒度文件系统）时按文件名倒序，保证结果稳定。
	sort.Slice(backups, func(i, j int) bool {
		if backups[i].mod.Equal(backups[j].mod) {
			return backups[i].name > backups[j].name
		}
		return backups[i].mod.After(backups[j].mod)
	})

	if len(backups) <= task.KeepCount {
		return warnings
	}
	for _, old := range backups[task.KeepCount:] {
		if ctx.Err() != nil {
			return warnings
		}
		path := filepath.Join(task.TargetPath, old.name)
		if err := os.Remove(path); err != nil {
			warnings = append(warnings, e.cleanupWarn(task, fmt.Sprintf("%s %s: %v", cleanupDeleteVerb(startup), old.name, err)))
			continue
		}
		if startup {
			e.info("[%s] 启动清理: 删除旧备份 %s", task.ID, old.name)
		} else {
			e.info("[%s] 已删除旧备份: %s", task.ID, old.name)
		}
	}
	return warnings
}

// cleanupWarn 写 warning 日志并返回给调用方；日志带任务前缀，warning 文本不带。
func (e *Engine) cleanupWarn(task config.Task, msg string) string {
	e.warn("[%s] %s", task.ID, msg)
	return msg
}

// cleanupDeleteVerb 与参考实现的日志文案对齐：
// 启动清理用“启动清理失败”，运行后清理用“删除失败”。
func cleanupDeleteVerb(startup bool) string {
	if startup {
		return "启动清理失败"
	}
	return "删除失败"
}
