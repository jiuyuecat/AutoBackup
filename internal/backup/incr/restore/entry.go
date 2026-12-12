package restore

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/restorecommon"
	"autobackup/internal/fsutil"
	"autobackup/internal/taskpause"
)

// restoreEntry 分派一个版本条目。返回非 nil 错误只表示 ctx 取消；条目级
// 问题（非法路径、冲突、块损坏）记录到 Report 后继续。
func (r *restoreRun) restoreEntry(ctx context.Context, entry index.FileLookup) error {
	rel, err := normalizeRelPath(entry.Path)
	if err != nil {
		r.skipWarn("恢复路径 %q 非法，已跳过: %v", entry.Path, err)
		return nil
	}
	if other, conflict := r.caseConflict(rel); conflict {
		r.skipWarn("路径 %q 与 %q 在目标文件系统上大小写冲突，已跳过", entry.Path, other)
		return nil
	}

	actual := r.applyDirRemap(rel)
	dest, err := r.destPath(actual)
	if err != nil {
		r.skipWarn("恢复路径 %q 非法，已跳过: %v", entry.Path, err)
		return nil
	}

	switch entry.Type {
	case "dir":
		r.restoreDir(actual, dest, entry)
		return nil
	case "symlink":
		r.restoreSymlink(actual, dest, entry)
		return nil
	case "file":
		return r.restoreFile(ctx, actual, dest, entry)
	default:
		r.skipWarn("条目 %q 的类型 %q 未知，已跳过", entry.Path, entry.Type)
		return nil
	}
}

// restoreFile 恢复一个普通文件：解析 blockset、按 blocksetentry 顺序读取
// 块、写同目录临时文件、校验整文件 SHA256、原子改名、恢复元数据。
func (r *restoreRun) restoreFile(ctx context.Context, rel, dest string, entry index.FileLookup) error {
	parent := parentRel(rel)
	if err := r.ensureDirs(parent); err != nil {
		r.failFile(entry, err)
		return nil
	}

	dest, skip, err := r.resolveFileConflict(dest)
	if err != nil {
		r.failFile(entry, err)
		return nil
	}
	if skip {
		r.skipQuiet("文件 %s 已存在，按 skip 策略跳过", entry.Path)
		return nil
	}

	r.curBytes = 0
	r.logEntry(entry.Path)
	r.updateActive(entry.Path, true)

	tmp, err := restorecommon.CreateTemp(filepath.Dir(dest))
	if err != nil {
		r.failFile(entry, fmt.Errorf("创建临时文件失败: %w", err))
		return nil
	}
	tmpPath := tmp.Name()
	moved := false
	defer func() {
		_ = tmp.Close()
		if !moved {
			_ = os.Remove(tmpPath)
		}
	}()
	// CreateTemp 默认 0600；先给普通文件权限，ApplyMeta 会按清单覆盖。
	_ = tmp.Chmod(0o644)

	written, err := r.writeFileContent(ctx, entry, tmp)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		r.failFile(entry, err)
		return nil
	}
	if err := tmp.Sync(); err != nil {
		r.failFile(entry, fmt.Errorf("同步临时文件失败: %w", err))
		return nil
	}
	if err := tmp.Close(); err != nil {
		r.failFile(entry, fmt.Errorf("关闭临时文件失败: %w", err))
		return nil
	}
	if err := r.renameInto(tmpPath, dest); err != nil {
		r.failFile(entry, err)
		return nil
	}
	moved = true

	r.report.Restored++
	r.report.Bytes += written
	r.filesDone++
	r.bytesDone += written
	r.curBytes = 0
	r.applyFileMeta(dest, entry)
	r.updateActive("", true)
	r.emitProgress(false)
	return nil
}

// writeFileContent 把 blockset 的所有数据块顺序写入 w，并校验每块与整文件
// 的 SHA256。返回写入的字节数。
func (r *restoreRun) writeFileContent(ctx context.Context, entry index.FileLookup, w io.Writer) (int64, error) {
	if entry.BlocksetID == 0 {
		// 空文件在索引库中没有 blockset（blockset_id=NULL），属于正常情况；
		// 大小非 0 却没有 blockset 说明索引数据已损坏，不能静默创建空文件，
		// 否则用户会拿到“恢复成功”的 0 字节文件。
		if entry.Size > 0 {
			return 0, fmt.Errorf("文件大小为 %d 但缺少块序列，无法恢复", entry.Size)
		}
		return 0, nil
	}

	blockSet, err := r.cache.blockSet(ctx, r.db, entry.BlocksetID)
	if err != nil {
		return 0, fmt.Errorf("读取块序列 %d 失败: %w", entry.BlocksetID, err)
	}
	if blockSet.Length == 0 {
		// 空 blockset 只允许用于空文件；大小非 0 说明索引数据已损坏，
		// 不能静默创建大小不符的空文件。
		if entry.Size > 0 {
			return 0, fmt.Errorf("文件大小为 %d，但块序列 %d 的长度为 0", entry.Size, blockSet.ID)
		}
		if blockSet.FullHash != "" {
			emptySum := sha256.Sum256(nil)
			actual := base64.RawURLEncoding.EncodeToString(emptySum[:])
			if actual != blockSet.FullHash {
				return 0, fmt.Errorf("文件内容校验失败：期望 %s，实际 %s", blockSet.FullHash, actual)
			}
		}
		return 0, nil
	}
	if entry.Size != blockSet.Length {
		r.warnf("文件 %s 的索引大小 %d 与块序列长度 %d 不一致", entry.Path, entry.Size, blockSet.Length)
	}

	entries, err := r.cache.blockSetEntries(ctx, r.db, blockSet.ID)
	if err != nil {
		return 0, fmt.Errorf("读取块序列 %d 的块列表失败: %w", blockSet.ID, err)
	}
	if len(entries) == 0 {
		return 0, fmt.Errorf("块序列 %d 的长度为 %d，但没有任何块记录", blockSet.ID, blockSet.Length)
	}

	hasher := sha256.New()
	out := io.MultiWriter(w, hasher)

	var written int64
	for _, blockSetEntry := range entries {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		if err := taskpause.Wait(ctx); err != nil {
			return written, err
		}
		if r.blockHook != nil {
			r.blockHook()
		}

		block, err := r.cache.block(ctx, r.db, blockSetEntry.BlockID)
		if err != nil {
			return written, fmt.Errorf("读取块记录 %d 失败: %w", blockSetEntry.BlockID, err)
		}
		data, err := r.blocks.readBlock(ctx, r.db, block)
		if err != nil {
			return written, err
		}
		if _, err := out.Write(data); err != nil {
			return written, fmt.Errorf("写入临时文件失败: %w", err)
		}
		written += int64(len(data))
		r.curBytes = written
		r.updateActive(entry.Path, false)
	}

	if written != blockSet.Length {
		return written, fmt.Errorf("块序列 %d 的长度 %d 与实际块总大小 %d 不一致",
			blockSet.ID, blockSet.Length, written)
	}
	if actual := base64.RawURLEncoding.EncodeToString(hasher.Sum(nil)); actual != blockSet.FullHash {
		return written, fmt.Errorf("文件内容校验失败：期望 %s，实际 %s", blockSet.FullHash, actual)
	}
	return written, nil
}

// restoreDir 恢复目录：已存在的真实目录直接复用；被文件占用时按冲突策略
// 处理。目录元数据留到全部文件恢复后再应用。
func (r *restoreRun) restoreDir(rel, dest string, entry index.FileLookup) {
	if err := r.ensureDirs(parentRel(rel)); err != nil {
		r.errorf("恢复目录 %s 失败: %v", entry.Path, err)
		return
	}

	fi, err := os.Lstat(dest)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(dest, 0o755); err != nil {
			r.errorf("创建目录 %s 失败: %v", entry.Path, err)
			return
		}
		r.addDirMeta(dest, entry)
	case err != nil:
		r.errorf("检查目录 %s 失败: %v", entry.Path, err)
	default:
		if fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
			r.addDirMeta(dest, entry)
			return
		}
		r.resolveDirConflict(rel, dest, entry)
	}
}

// resolveDirConflict 处理目录位置已被文件/符号链接占用的冲突。
func (r *restoreRun) resolveDirConflict(rel, dest string, entry index.FileLookup) {
	switch r.conflict {
	case ConflictSkip:
		r.skipQuiet("目录 %s 已存在且不是目录，按 skip 策略跳过", entry.Path)
		return
	case ConflictRename:
		renamed, err := renamedDest(dest)
		if err != nil {
			r.errorf("恢复目录 %s 失败: %v", entry.Path, err)
			return
		}
		if err := os.Mkdir(renamed, 0o755); err != nil {
			r.errorf("创建目录 %s 失败: %v", entry.Path, err)
			return
		}
		if renamedRel, err := r.relOf(renamed); err != nil {
			r.warnf("目录 %s 改名后无法映射子项路径: %v", entry.Path, err)
		} else {
			r.dirRemap[rel] = renamedRel
		}
		r.addDirMeta(renamed, entry)
	default:
		if err := os.Remove(dest); err != nil {
			r.errorf("覆盖目录 %s 失败: %v", entry.Path, err)
			return
		}
		if err := os.Mkdir(dest, 0o755); err != nil {
			r.errorf("创建目录 %s 失败: %v", entry.Path, err)
			return
		}
		r.addDirMeta(dest, entry)
	}
}

// restoreSymlink 按清单里的 link_target 重建符号链接。失败只告警，不中断
// 整体恢复；不跟随链接，也不对链接应用元数据。
func (r *restoreRun) restoreSymlink(rel, dest string, entry index.FileLookup) {
	if entry.LinkTarget == "" {
		r.skipWarn("符号链接 %s 缺少目标，已跳过", entry.Path)
		return
	}
	if err := r.ensureDirs(parentRel(rel)); err != nil {
		r.errorf("恢复符号链接 %s 失败: %v", entry.Path, err)
		return
	}

	fi, err := os.Lstat(dest)
	switch {
	case err == nil:
		switch r.conflict {
		case ConflictSkip:
			r.skipQuiet("符号链接 %s 已存在，按 skip 策略跳过", entry.Path)
			return
		case ConflictRename:
			renamed, renameErr := renamedDest(dest)
			if renameErr != nil {
				r.errorf("恢复符号链接 %s 失败: %v", entry.Path, renameErr)
				return
			}
			dest = renamed
		default:
			if fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
				r.warnf("符号链接 %s 的目标位置是目录，无法覆盖，已跳过", entry.Path)
				return
			}
			if err := os.Remove(dest); err != nil {
				r.warnf("删除已存在的 %s 失败，未恢复符号链接: %v", entry.Path, err)
				return
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		r.errorf("检查符号链接 %s 失败: %v", entry.Path, err)
		return
	}

	if err := os.Symlink(entry.LinkTarget, dest); err != nil {
		r.warnf("创建符号链接 %s 失败（Windows 需要开发者模式或管理员权限）: %v", entry.Path, err)
		return
	}
	r.logEntry(entry.Path)
}

// failFile 记录文件级失败并复位当前文件的进度。
func (r *restoreRun) failFile(entry index.FileLookup, err error) {
	r.curBytes = 0
	r.errorf("恢复文件 %s 失败: %v", entry.Path, err)
	r.updateActive("", true)
}

// addDirMeta 解析目录元数据，留到文件恢复完成后统一应用。
func (r *restoreRun) addDirMeta(dest string, entry index.FileLookup) {
	meta, err := parseMeta(entry.MetaJSON)
	if err != nil {
		r.warnf("解析目录 %s 的元数据失败: %v", entry.Path, err)
		return
	}
	r.dirMetas = append(r.dirMetas, dirMeta{path: dest, meta: meta})
}

// applyDirMetas 按深度从深到浅恢复目录元数据，避免写文件改变目录 mtime。
func (r *restoreRun) applyDirMetas() {
	sort.SliceStable(r.dirMetas, func(i, j int) bool {
		di := strings.Count(r.dirMetas[i].path, string(os.PathSeparator))
		dj := strings.Count(r.dirMetas[j].path, string(os.PathSeparator))
		return di > dj
	})
	for _, item := range r.dirMetas {
		for _, warning := range fsutil.ApplyMetaWithSource(item.path, item.meta, r.fileSet.SourceOS) {
			r.warnf("恢复目录元数据失败: %v", warning)
		}
	}
}

// applyFileMeta 恢复普通文件的元数据（mtime/mode/attrs/uid/gid）。
func (r *restoreRun) applyFileMeta(dest string, entry index.FileLookup) {
	meta, err := parseMeta(entry.MetaJSON)
	if err != nil {
		r.warnf("解析文件 %s 的元数据失败: %v", entry.Path, err)
		return
	}
	for _, warning := range fsutil.ApplyMetaWithSource(dest, meta, r.fileSet.SourceOS) {
		r.warnf("恢复元数据失败: %v", warning)
	}
}

// parseMeta 解析 filelookup.meta_json。
func parseMeta(text string) (fsutil.Meta, error) {
	var meta fsutil.Meta
	if strings.TrimSpace(text) == "" {
		return meta, errors.New("meta_json 为空")
	}
	if err := json.Unmarshal([]byte(text), &meta); err != nil {
		return meta, fmt.Errorf("meta_json 解析失败: %w", err)
	}
	return meta, nil
}
