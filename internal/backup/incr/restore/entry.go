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

// restoreEntry 分派一个版本条目（串行旧路径）。返回非 nil 错误只表示 ctx
// 取消；条目级问题（非法路径、冲突、块损坏）记录到 Report 后继续。
func (r *restoreRun) restoreEntry(ctx context.Context, entry index.FileLookup) error {
	rel, err := normalizeRelPath(entry.Path)
	if err != nil {
		r.skipWarn("恢复路径 %q 非法，已跳过: %v", entry.Path, err)
		return nil
	}
	return r.restoreEntryRel(ctx, entry, rel, nil, nil)
}

// restoreEntryRel 在已规范化的相对路径上处理一个条目。
//
// prefetched 非 nil 时文件块数据来自双缓冲流水线的预读 map；nil 时走逐块
// 现场读取的旧路径。prefetchErr 是生产者预读该文件时遇到的块级错误：它必须
// 在冲突策略判定“确实要写这个文件”之后才生效，保证 skip 策略下被跳过的
// 文件不会因为预读失败而变成错误（与串行旧路径的顺序一致）。
//
// 大小写冲突、目录改名映射等状态依赖处理顺序，全部在消费者侧按原始条目
// 顺序执行，生产者只做只读预取，不触碰这些状态。
func (r *restoreRun) restoreEntryRel(ctx context.Context, entry index.FileLookup, rel string, prefetched map[int64][]byte, prefetchErr error) error {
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
		return r.restoreFile(ctx, actual, dest, entry, prefetched, prefetchErr)
	default:
		r.skipWarn("条目 %q 的类型 %q 未知，已跳过", entry.Path, entry.Type)
		return nil
	}
}

// restoreFile 恢复一个普通文件：解析 blockset、按 blocksetentry 顺序读取
// 块、写同目录临时文件、校验整文件 SHA256、原子改名、恢复元数据。
//
// prefetched 非 nil 时块数据来自预读 map（双缓冲流水线），否则现场 readBlock。
// prefetchErr 非 nil 表示生产者预读该文件失败；只在真正进入写文件阶段后返回，
// 让 skip 冲突策略仍能正常跳过而不误报。
func (r *restoreRun) restoreFile(ctx context.Context, rel, dest string, entry index.FileLookup, prefetched map[int64][]byte, prefetchErr error) error {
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

	written, err := r.writeFileContent(ctx, entry, tmp, prefetched, prefetchErr)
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

// planFileContent 完成旧 writeFileContent 的前置校验：解析块序列与块列表，
// 检查大小/空块序列。返回 blockSet==nil 表示文件没有块序列。错误文案与旧
// 实现逐字一致，由调用方记为文件级失败。
//
// warn=false 用于双缓冲生产者的只读预读：此时不产生任何告警，消费者随后以
// warn=true 重新调用（命中查询缓存，不再访问数据库）在原始条目顺序上补发
// “索引大小与块序列长度不一致”告警，保证告警顺序与串行旧路径一致。
func (r *restoreRun) planFileContent(ctx context.Context, entry index.FileLookup, warn bool) (*index.BlockSet, []index.BlockSetEntry, error) {
	if entry.BlocksetID == 0 {
		// 空文件在索引库中没有 blockset（blockset_id=NULL），属于正常情况；
		// 大小非 0 却没有 blockset 说明索引数据已损坏，不能静默创建空文件，
		// 否则用户会拿到“恢复成功”的 0 字节文件。
		if entry.Size > 0 {
			return nil, nil, fmt.Errorf("文件大小为 %d 但缺少块序列，无法恢复", entry.Size)
		}
		return nil, nil, nil
	}

	blockSet, err := r.cache.blockSet(ctx, r.db, entry.BlocksetID)
	if err != nil {
		return nil, nil, fmt.Errorf("读取块序列 %d 失败: %w", entry.BlocksetID, err)
	}
	if blockSet.Length == 0 {
		// 空 blockset 只允许用于空文件；大小非 0 说明索引数据已损坏，
		// 不能静默创建大小不符的空文件。
		if entry.Size > 0 {
			return nil, nil, fmt.Errorf("文件大小为 %d，但块序列 %d 的长度为 0", entry.Size, blockSet.ID)
		}
		return blockSet, nil, nil
	}
	if entry.Size != blockSet.Length && warn {
		r.warnf("文件 %s 的索引大小 %d 与块序列长度 %d 不一致", entry.Path, entry.Size, blockSet.Length)
	}

	entries, err := r.cache.blockSetEntries(ctx, r.db, blockSet.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("读取块序列 %d 的块列表失败: %w", blockSet.ID, err)
	}
	if len(entries) == 0 {
		return nil, nil, fmt.Errorf("块序列 %d 的长度为 %d，但没有任何块记录", blockSet.ID, blockSet.Length)
	}
	return blockSet, entries, nil
}

// verifyEmptyBlockSetHash 校验空 blockset 的整文件哈希（空内容 SHA256）。
func verifyEmptyBlockSetHash(blockSet *index.BlockSet) error {
	if blockSet == nil || blockSet.FullHash == "" {
		return nil
	}
	emptySum := sha256.Sum256(nil)
	actual := base64.RawURLEncoding.EncodeToString(emptySum[:])
	if actual != blockSet.FullHash {
		return fmt.Errorf("文件内容校验失败：期望 %s，实际 %s", blockSet.FullHash, actual)
	}
	return nil
}

// verifyFileContent 校验写入长度与整文件 SHA256；错误文案与旧实现一致。
func verifyFileContent(blockSet *index.BlockSet, written int64, sum []byte) error {
	if written != blockSet.Length {
		return fmt.Errorf("块序列 %d 的长度 %d 与实际块总大小 %d 不一致",
			blockSet.ID, blockSet.Length, written)
	}
	if actual := base64.RawURLEncoding.EncodeToString(sum); actual != blockSet.FullHash {
		return fmt.Errorf("文件内容校验失败：期望 %s，实际 %s", blockSet.FullHash, actual)
	}
	return nil
}

// writeFileContent 把 blockset 的所有数据块顺序写入 w，并校验每块与整文件
// 的 SHA256。返回写入的字节数。
//
// prefetched 非 nil 时块数据来自双缓冲流水线的预读 map（消费者按 blocksetentry
// 的 idx 顺序写出，字节序不变）；nil 时逐块现场 readBlock。prefetchErr 是生产
// 者预读阶段记录的文件级错误，直接返回给调用方记为失败。
func (r *restoreRun) writeFileContent(ctx context.Context, entry index.FileLookup, w io.Writer, prefetched map[int64][]byte, prefetchErr error) (int64, error) {
	// 先做与旧实现相同的前置规划与告警，保证“索引大小不一致”等告警在原始
	// 条目顺序上发出；随后才把生产者预读的块级错误交出去，保持与串行路径
	// 相同的“告警 → 失败”顺序。
	blockSet, entries, err := r.planFileContent(ctx, entry, true)
	if err != nil {
		return 0, err
	}
	if prefetchErr != nil {
		return 0, prefetchErr
	}
	if blockSet == nil || blockSet.Length == 0 {
		if err := verifyEmptyBlockSetHash(blockSet); err != nil {
			return 0, err
		}
		return 0, nil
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

		var data []byte
		if prefetched != nil {
			data = prefetched[blockSetEntry.BlockID]
		}
		if data == nil {
			// 旧路径或预读缺块时的回退：语义与触发条件与旧实现一致。块读取
			// 钩子只在真正现场读块时调用；流水线预读路径由生产者调用，这里
			// 不再读取 blockHook，避免与生产者 goroutine 产生数据竞争。
			if prefetched == nil && r.blockHook != nil {
				r.blockHook()
			}
			block, err := r.cache.block(ctx, r.db, blockSetEntry.BlockID)
			if err != nil {
				return written, fmt.Errorf("读取块记录 %d 失败: %w", blockSetEntry.BlockID, err)
			}
			data, err = r.blocks.readBlock(ctx, r.db, block)
			if err != nil {
				return written, err
			}
		}
		if _, err := out.Write(data); err != nil {
			return written, fmt.Errorf("写入临时文件失败: %w", err)
		}
		written += int64(len(data))
		r.curBytes = written
		r.updateActive(entry.Path, false)
	}

	if err := verifyFileContent(blockSet, written, hasher.Sum(nil)); err != nil {
		return written, err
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
