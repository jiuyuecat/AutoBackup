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
	"autobackup/internal/taskpause"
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
		// 全量导出就是复制源 zip，可以按字节给出准确进度；增量导出需要
		// 逐个块重新打包，进度由 manager 的入口记录覆盖（files_total 未知）。
		progress := func(done, total int64) {
			m.reportExportActive(entry, exportProgress{
				FilesTotal: 1,
				FilesDone:  0,
				BytesTotal: total,
				BytesDone:  done,
			}, false)
		}
		written, err := copyFileAtomic(ctx, src, dest, progress)
		if err != nil {
			return restoreResult{}, err
		}
		m.reportExportActive(entry, exportProgress{
			FilesTotal: 1,
			FilesDone:  1,
			BytesTotal: written,
			BytesDone:  written,
		}, true)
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

		// 增量导出的总条目数只有引擎预检后才知道；通过回调把逐批进度上报到
		// state.Active，避免状态页一直停在入口的 0/0、结束时突然拉满。
		// 同一回调还实时写入 job.Exported（仅增量；全量导出的 done 恒为 0，
		// 终态 1 由 finish 保留）。
		onProgress := m.exportProgressReporter(entry)
		onWarning := func(msg string) {
			m.mu.Lock()
			entry.job.Warnings = append(entry.job.Warnings, msg)
			m.mu.Unlock()
		}
		result, exportErr := incrrestore.ExportZip(ctx, incrrestore.ExportOptions{
			IndexDir:   entry.indexDirOr(m.dataDir),
			TaskID:     entry.task.ID,
			TargetDir:  entry.task.TargetPath,
			VersionID:  entry.versionID,
			Log:        m.log,
			OnProgress: onProgress,
			OnWarning:  onWarning,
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
		// 增量导出的卷内条目总数在引擎内部才可知，这里只补一条终态进度，
		// 让状态页从“导出中”平滑过渡到完成（文件数/字节数为实际结果）。
		m.reportExportActive(entry, exportProgress{
			FilesTotal: result.Files,
			FilesDone:  result.Files,
			BytesTotal: result.Bytes,
			BytesDone:  result.Bytes,
		}, true)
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

// exportProgressReporter 返回一个把引擎进度回调转为 state.Active 上报的闭包。
// 第一次回调强制上报，让真实总数立刻替换入口的 0/0；之后交给
// reportExportActive 内部按 exportActiveInterval 节流，不重复限流。
// 增量导出还把 filesDone 实时写入 job.Exported，供 UI 的“已导出文件”卡片
// 实时展示；全量导出不写（其 progress 的 FilesDone 恒为 0，终态 1 由 finish 保留）。
// 对 entry.job 的写入在 m.mu 内，与 Get()/copyProgress 的读取互斥。
func (m *Manager) exportProgressReporter(entry *jobEntry) func(filesDone, filesTotal, bytesDone, bytesTotal int64) {
	incremental := entry.task.Type == config.TaskTypeIncremental
	first := true
	return func(filesDone, filesTotal, bytesDone, bytesTotal int64) {
		m.reportExportActive(entry, exportProgress{
			FilesTotal: filesTotal,
			FilesDone:  filesDone,
			BytesTotal: bytesTotal,
			BytesDone:  bytesDone,
		}, first)
		first = false
		if incremental {
			m.mu.Lock()
			entry.job.Exported = filesDone
			m.mu.Unlock()
		}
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

// copyFileAtomic 复制源 zip 到目标；progress 非 nil 时按块回调 (已复制, 总大小)。
func copyFileAtomic(ctx context.Context, src, dest string, progress func(done, total int64)) (int64, error) {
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

	written, copyErr := copyWithContext(ctx, tmp, in, info.Size(), progress)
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

// copyWithContext 复制 src 到 dst；total>0 且 progress 非 nil 时按块回调进度。
func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader, total int64, progress func(done, total int64)) (int64, error) {
	buf := make([]byte, 1<<20)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return written, err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			wrote, writeErr := dst.Write(buf[:n])
			written += int64(wrote)
			if progress != nil {
				progress(written, total)
			}
			if writeErr != nil {
				return written, writeErr
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return written, nil
			}
			return written, readErr
		}
	}
}
