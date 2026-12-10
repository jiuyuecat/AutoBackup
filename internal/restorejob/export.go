package restorejob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	incrrestore "autobackup/internal/backup/incr/restore"
	"autobackup/internal/config"
)

// exportVersion 把选中的版本导出为单个 zip，写入恢复目标目录，不展开文件。
func (m *Manager) exportVersion(ctx context.Context, entry *jobEntry) (restoreResult, error) {
	target := entry.job.TargetDir
	if err := os.MkdirAll(target, 0o755); err != nil {
		return restoreResult{}, fmt.Errorf("创建导出目录失败: %w", err)
	}

	switch entry.task.Type {
	case config.TaskTypeFull:
		src := filepath.Join(entry.task.TargetPath, entry.job.Version)
		dest, err := uniqueDestination(target, entry.job.Version)
		if err != nil {
			return restoreResult{}, err
		}
		written, err := copyFileAtomic(ctx, src, dest)
		if err != nil {
			return restoreResult{}, err
		}
		return restoreResult{exported: 1, bytes: written, outputPath: dest}, nil
	case config.TaskTypeIncremental:
		filename := exportZipFilename(entry.task.ID, entry.versionTimestamp)
		dest, err := uniqueDestination(target, filename)
		if err != nil {
			return restoreResult{}, err
		}
		tmp, err := os.CreateTemp(target, ".autobackup-export-*.tmp")
		if err != nil {
			return restoreResult{}, fmt.Errorf("创建导出临时文件失败: %w", err)
		}
		tmpPath := tmp.Name()
		removeTemp := true
		defer func() {
			if removeTemp {
				_ = os.Remove(tmpPath)
			}
		}()

		result, exportErr := incrrestore.ExportZip(ctx, incrrestore.ExportOptions{
			IndexDir:  filepath.Join(m.dataDir, "index"),
			TaskID:    entry.task.ID,
			TargetDir: entry.task.TargetPath,
			VersionID: entry.versionID,
			Log:       m.log,
		}, tmp)
		syncErr := tmp.Sync()
		closeErr := tmp.Close()
		if exportErr != nil {
			return restoreResult{warnings: result.Warnings}, fmt.Errorf("导出备份版本失败: %w", exportErr)
		}
		if syncErr != nil {
			return restoreResult{warnings: result.Warnings}, fmt.Errorf("同步导出文件失败: %w", syncErr)
		}
		if closeErr != nil {
			return restoreResult{warnings: result.Warnings}, fmt.Errorf("关闭导出文件失败: %w", closeErr)
		}
		if err := os.Rename(tmpPath, dest); err != nil {
			return restoreResult{warnings: result.Warnings}, fmt.Errorf("保存导出文件失败: %w", err)
		}
		removeTemp = false
		return restoreResult{
			exported:   result.Files,
			bytes:      result.Bytes,
			outputPath: dest,
			warnings:   result.Warnings,
		}, nil
	default:
		return restoreResult{}, fmt.Errorf("任务 %s 的类型 %q 不受支持", entry.task.ID, entry.task.Type)
	}
}

func exportZipFilename(taskID, timestamp string) string {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(timestamp))
	if err != nil {
		t = time.Now()
	}
	return fmt.Sprintf("%s_%s.zip", taskID, t.Local().Format("20060102_150405"))
}

// uniqueDestination 避免覆盖目标目录中已有的同名 zip。
func uniqueDestination(dir, name string) (string, error) {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	ext := filepath.Ext(name)
	if ext == "" {
		ext = ".zip"
	}
	for i := 1; i <= 10000; i++ {
		candidate := name
		if i > 1 {
			candidate = fmt.Sprintf("%s_%d%s", base, i, ext)
		}
		path := filepath.Join(dir, candidate)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return path, nil
		} else if err != nil {
			return "", fmt.Errorf("检查导出目标 %s 失败: %w", path, err)
		}
	}
	return "", errors.New("无法生成不冲突的导出文件名")
}

func copyFileAtomic(ctx context.Context, src, dest string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("打开源 zip 失败: %w", err)
	}
	defer func() { _ = in.Close() }()

	info, err := in.Stat()
	if err != nil {
		return 0, fmt.Errorf("读取源 zip 失败: %w", err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("源 zip 不是普通文件: %s", src)
	}

	tmp, err := os.CreateTemp(filepath.Dir(dest), ".autobackup-export-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("创建导出临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = os.Remove(tmpPath)
		}
	}()

	written, copyErr := copyWithContext(ctx, tmp, in)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if copyErr != nil {
		return written, fmt.Errorf("复制源 zip 失败: %w", copyErr)
	}
	if syncErr != nil {
		return written, fmt.Errorf("同步导出文件失败: %w", syncErr)
	}
	if closeErr != nil {
		return written, fmt.Errorf("关闭导出文件失败: %w", closeErr)
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return written, fmt.Errorf("保存导出文件失败: %w", err)
	}
	removeTemp = false
	return written, nil
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 1<<20)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			wrote, writeErr := dst.Write(buf[:n])
			total += int64(wrote)
			if writeErr != nil {
				return total, writeErr
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return total, nil
			}
			return total, readErr
		}
	}
}
