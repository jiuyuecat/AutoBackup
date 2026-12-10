package repairjob

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"autobackup/internal/backup/incr/rebuild"
)

// indexFileSuffixes 是索引主库及其 SQLite 边文件的后缀；重命名与清理必须
// 覆盖全部，否则 WAL 中的数据会与新主库脱节。
var indexFileSuffixes = []string{"", "-wal", "-shm", "-journal"}

// renamedIndexFile 记录一次成功的主库/边文件改名，用于失败时回滚。
type renamedIndexFile struct {
	from string
	to   string
}

// executeRebuild 在临时路径重建索引库，成功后替换正式索引库并保留旧库备份。
func (m *Manager) executeRebuild(ctx context.Context, entry *jobEntry) jobOutcome {
	indexPath := filepath.Join(m.dataDir, "index", entry.job.TaskID+".db")
	tempPath := filepath.Join(m.dataDir, "index",
		fmt.Sprintf(".%s.rebuild-%s.db", entry.job.TaskID, entry.job.ID))

	report, err := m.runRebuild(ctx, rebuild.Options{
		TaskID:    entry.job.TaskID,
		TargetDir: entry.task.TargetPath,
		IndexPath: tempPath,
		Log:       m.log,
		Now:       m.now,
	})
	out := jobOutcome{warnings: append([]string{}, report.Warnings...)}

	if err != nil {
		m.removeTempIndex(tempPath, "重建失败")
		out.err = err
		return out
	}
	// 重建已完成但作业被取消：丢弃临时库，旧库保持原样。
	if ctx.Err() != nil {
		m.removeTempIndex(tempPath, "重建已取消")
		return out
	}

	backupPath, err := m.replaceIndex(indexPath, tempPath)
	if err != nil {
		m.logWarn("[修复] 启用重建索引库失败，临时索引保留在 %s: %v", tempPath, err)
		out.err = err
		return out
	}

	out.rebuild = &RebuildReport{
		Versions:    report.Versions,
		Files:       report.Files,
		Blocks:      report.Blocks,
		BlockSets:   report.BlockSets,
		IndexBackup: backupPath,
		Warnings:    append([]string{}, report.Warnings...),
	}
	return out
}

// removeTempIndex 删除临时索引库及边文件；失败只告警。
func (m *Manager) removeTempIndex(path, reason string) {
	if err := removeIndexFiles(path); err != nil {
		m.logWarn("[修复] %s：清理临时索引库 %s 失败: %v", reason, path, err)
	}
}

// replaceIndex 用临时索引库替换正式索引库，返回旧库备份路径（旧库不存在时
// 为空）。旧库存在时先整体改名为 .bak-本地时间；任何一步失败都尽量把旧库
// 恢复到原位后再返回错误。
func (m *Manager) replaceIndex(indexPath, tempPath string) (string, error) {
	if _, err := os.Lstat(tempPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("重建索引库未生成: %s", tempPath)
		}
		return "", fmt.Errorf("检查重建索引库失败 %s: %w", tempPath, err)
	}

	backupPath := ""
	oldExists := false
	info, err := os.Lstat(indexPath)
	switch {
	case err == nil:
		if info.IsDir() {
			return "", fmt.Errorf("索引库路径不是文件: %s", indexPath)
		}
		oldExists = true
	case errors.Is(err, fs.ErrNotExist):
		// 首次重建：直接启用临时库。
	default:
		return "", fmt.Errorf("检查旧索引库失败 %s: %w", indexPath, err)
	}

	if oldExists {
		backupPath = uniqueIndexBackupPath(indexPath, m.now())
		movedOld, moveErr := moveIndexFiles(indexPath, backupPath)
		if moveErr != nil {
			if undoErr := undoIndexMoves(movedOld); undoErr != nil {
				return "", fmt.Errorf("备份旧索引库失败: %v；回滚旧索引库失败: %v", moveErr, undoErr)
			}
			return "", fmt.Errorf("备份旧索引库失败: %w", moveErr)
		}

		movedNew, moveNewErr := moveIndexFiles(tempPath, indexPath)
		if moveNewErr != nil {
			rollbackErr := undoIndexMoves(movedNew)
			restoreErr := restoreIndexBackup(backupPath, indexPath)
			switch {
			case rollbackErr != nil && restoreErr != nil:
				return "", fmt.Errorf("启用重建索引库失败: %v；回滚新库失败: %v；恢复旧索引库失败: %v",
					moveNewErr, rollbackErr, restoreErr)
			case rollbackErr != nil:
				return "", fmt.Errorf("启用重建索引库失败: %v；回滚新库失败: %v", moveNewErr, rollbackErr)
			case restoreErr != nil:
				return "", fmt.Errorf("启用重建索引库失败: %v；恢复旧索引库失败: %v", moveNewErr, restoreErr)
			default:
				return "", fmt.Errorf("启用重建索引库失败: %w", moveNewErr)
			}
		}
		return backupPath, nil
	}

	movedNew, err := moveIndexFiles(tempPath, indexPath)
	if err != nil {
		if undoErr := undoIndexMoves(movedNew); undoErr != nil {
			return "", fmt.Errorf("启用重建索引库失败: %v；回滚新库失败: %v", err, undoErr)
		}
		return "", fmt.Errorf("启用重建索引库失败: %w", err)
	}
	return "", nil
}

// restoreIndexBackup 把备份的主库与边文件改名回正式路径；失败时尝试把已
// 恢复的部分退回备份，避免留下半套索引。
func restoreIndexBackup(backupPath, indexPath string) error {
	moved, err := moveIndexFiles(backupPath, indexPath)
	if err == nil {
		return nil
	}
	if undoErr := undoIndexMoves(moved); undoErr != nil {
		return fmt.Errorf("%v；回退部分恢复失败: %v", err, undoErr)
	}
	return err
}

// moveIndexFiles 按后缀顺序改名主库与边文件；文件不存在时跳过。返回已经
// 成功改名的文件，调用方在后续步骤失败时用于回滚。
func moveIndexFiles(fromBase, toBase string) ([]renamedIndexFile, error) {
	moved := make([]renamedIndexFile, 0, len(indexFileSuffixes))
	for _, suffix := range indexFileSuffixes {
		from := fromBase + suffix
		if _, err := os.Lstat(from); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return moved, fmt.Errorf("检查文件 %s 失败: %w", from, err)
		}
		to := toBase + suffix
		if err := os.Rename(from, to); err != nil {
			return moved, fmt.Errorf("重命名 %s 失败: %w", from, err)
		}
		moved = append(moved, renamedIndexFile{from: from, to: to})
	}
	return moved, nil
}

// undoIndexMoves 逆序撤销一组改名。
func undoIndexMoves(moved []renamedIndexFile) error {
	var failures []string
	for i := len(moved) - 1; i >= 0; i-- {
		if err := os.Rename(moved[i].to, moved[i].from); err != nil {
			failures = append(failures, fmt.Sprintf("%s → %s: %v", moved[i].to, moved[i].from, err))
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "；"))
	}
	return nil
}

// uniqueIndexBackupPath 生成旧库备份路径；同一秒重复重建时追加 _2、_3…
func uniqueIndexBackupPath(indexPath string, now time.Time) string {
	base := indexPath + ".bak-" + now.Local().Format("20060102_150405")
	candidate := base
	for i := 2; indexFilesExist(candidate); i++ {
		candidate = fmt.Sprintf("%s_%d", base, i)
	}
	return candidate
}

// indexFilesExist 判断某个主库基名的任意主库/边文件是否存在。
func indexFilesExist(base string) bool {
	for _, suffix := range indexFileSuffixes {
		if _, err := os.Lstat(base + suffix); err == nil {
			return true
		} else if !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// removeIndexFiles 删除主库及全部 SQLite 边文件。
func removeIndexFiles(path string) error {
	var failures []string
	for _, suffix := range indexFileSuffixes {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, err.Error())
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "；"))
	}
	return nil
}
