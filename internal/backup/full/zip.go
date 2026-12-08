package full

import (
	"archive/zip"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/fsutil"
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

// ctxReader 在每次读取前检查取消；取消后 io.Copy 会立刻返回 ctx.Err()。
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// writeZip 第二次遍历源目录，流式写入 .tmp，随后 Close + Sync + 原子改名。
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
	// 参考实现固定 deflate 级别 6；本项目按任务配置设置 1-9。
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, level)
	})

	buf := make([]byte, copyBufferSize)
	lastLog := e.now()

	walkErr := e.walk(ctx, source, task.Depth, filters, rs, walkHooks{
		onDir: func(absDir string) error {
			now := e.now()
			if now.Sub(lastLog) >= time.Second {
				e.info("[遍历] %s", absDir)
				lastLog = now
			}
			return nil
		},
		onFile: func(absPath, relPath string, info fs.FileInfo) error {
			n, err := addFileToZip(zw, absPath, relPath, info, buf, ctx)
			if err != nil {
				var openErr *openFileError
				if errors.As(err, &openErr) {
					rs.addWarning(fmt.Sprintf("跳过文件 %s: %v", relPath, openErr.err))
					return nil
				}
				return err
			}

			filesDone++
			bytesDone += n
			now := e.now()
			rs.update("compressing", filesDone, bytesDone, relPath)

			// [压缩] 进度日志与 [遍历] 共用 3s/1s 节流计时，避免日志过密。
			if now.Sub(lastLog) >= 3*time.Second {
				pct := 0.0
				if rs.bytesTotal > 0 {
					pct = float64(bytesDone) / float64(rs.bytesTotal) * 100
				}
				e.info("[压缩] %d/%d 文件, %.1f%%, %s", filesDone, rs.filesTotal, pct, relPath)
				lastLog = now
			}
			return nil
		},
	})

	if walkErr != nil {
		_ = zw.Close()
		_ = file.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return filesDone, bytesDone, ctxErr
		}
		return filesDone, bytesDone, walkErr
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
