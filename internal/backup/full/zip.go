package full

import (
	"archive/zip"
	"compress/flate"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/taskpause"
)

// copyBufferSize 是流式读取源文件的缓冲区大小；大文件按块读取，避免整文件入内存。
const copyBufferSize = 64 * 1024

// openFileError 标记“打开源文件失败”：这类错误按参考实现跳过并告警，
// 而 zip 写入/读取中途失败必须终止本次备份，避免产生截断但 CRC 正确的条目。
type openFileError struct {
	err error
}

func (e *openFileError) Error() string { return e.err.Error() }
func (e *openFileError) Unwrap() error { return e.err }

// ctxReader 在每次读取前检查取消与暂停门闸；取消后 io.Copy 会立刻返回
// ctx.Err()，暂停时原地阻塞直到 Resume。取消优先于暂停。r 由单一写者顺序
// 使用（串行 addFileToZip 在 assembler goroutine，并行 compressEntry 在各自
// worker 读取自己的文件），在 Read 中阻塞不会持有他人所需的资源。
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if err := taskpause.Wait(r.ctx); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// writeZip 第二次遍历源目录，收集文件清单后并行压缩，再由单一 assembler
// 按遍历顺序写入 .tmp；随后 Close + Sync + 原子改名。
//
// 返回成功写入的文件数与字节数。取消或失败时删除 .tmp，不影响已有 zip。
func (e *Engine) writeZip(ctx context.Context, task config.Task, filters *filterSet, level int, source, outputPath, tmpPath string, rs *runState) (filesDone, bytesDone int64, err error) {
	file, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, 0, fmt.Errorf("创建临时备份文件失败 %s: %w", tmpPath, err)
	}
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	zw := zip.NewWriter(file)
	// 只有大文件的顺序路径会用到 zip 自带的压缩器；并行条目已预压缩。
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, level)
	})

	entries, err := e.collectEntries(ctx, source, task.Depth, filters, rs)
	if err != nil {
		_ = zw.Close()
		_ = file.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, ctxErr
		}
		return 0, 0, err
	}

	filesDone, bytesDone, err = e.writeEntries(ctx, zw, entries, level, rs)
	if err != nil {
		_ = zw.Close()
		_ = file.Close()
		return filesDone, bytesDone, err
	}

	if err := zw.Close(); err != nil {
		_ = file.Close()
		return filesDone, bytesDone, fmt.Errorf("关闭 zip 失败: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return filesDone, bytesDone, fmt.Errorf("同步临时备份文件失败 %s: %w", tmpPath, err)
	}
	if err := file.Close(); err != nil {
		return filesDone, bytesDone, fmt.Errorf("关闭临时备份文件失败 %s: %w", tmpPath, err)
	}
	if err := ctx.Err(); err != nil {
		return filesDone, bytesDone, err
	}
	// 原子改名是“卷写完→记账”的提交点；提交前最后检查一次暂停门闸，
	// 保证暂停期间不会把半成品 .tmp 改名为正式备份。此时 zip 已关闭、
	// 所有 worker 已退出，阻塞在这里不占用任何他人需要的资源。
	if err := taskpause.Wait(ctx); err != nil {
		return filesDone, bytesDone, err
	}
	if err := fsutil.AtomicRename(tmpPath, outputPath); err != nil {
		return filesDone, bytesDone, fmt.Errorf("保存备份文件失败: %w", err)
	}
	removeTmp = false

	if err := fsutil.SyncDir(filepath.Dir(outputPath)); err != nil {
		e.warn("同步目标目录失败 %s: %v", filepath.Dir(outputPath), err)
	}
	return filesDone, bytesDone, nil
}

// addFileToZip 打开源文件并写入一个 deflate 条目。
//
// 条目名使用相对路径与 "/" 分隔；不写目录条目；保留文件 mtime 与权限位
// （SetMode 写入 Unix 权限位，Windows 恢复时忽略）。打开失败返回
// openFileError 供调用方跳过；创建条目之后的中途错误一律视为致命错误。
func addFileToZip(zw *zip.Writer, absPath, relPath string, info fs.FileInfo, buf []byte, ctx context.Context) (int64, error) {
	file, err := os.Open(absPath)
	if err != nil {
		return 0, &openFileError{err: err}
	}
	defer func() { _ = file.Close() }()

	header := &zip.FileHeader{
		Name:   relPath,
		Method: zip.Deflate,
	}
	// 不能使用 SetModTime：标准库会强制转 UTC，而 zip 的 DOS 时间没有时区，
	// 解压工具按本地时间解释，会导致非 UTC 时区的文件 mtime 偏移。
	// 直接设置本地 Modified，CreateHeader 会按它的日期/时钟写 DOS 时间。
	header.Modified = info.ModTime()
	header.SetMode(info.Mode())

	writer, err := zw.CreateHeader(header)
	if err != nil {
		return 0, fmt.Errorf("写入 zip 条目 %s 失败: %w", relPath, err)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := taskpause.Wait(ctx); err != nil {
		return 0, err
	}

	n, err := io.CopyBuffer(writer, &ctxReader{ctx: ctx, r: file}, buf)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return n, ctxErr
		}
		return n, fmt.Errorf("读取文件 %s 失败: %w", relPath, err)
	}
	if err := file.Close(); err != nil {
		return n, fmt.Errorf("关闭源文件 %s 失败: %w", relPath, err)
	}
	return n, nil
}
