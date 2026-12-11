package repair

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

const (
	// quarantineArchivePrefix 是修复时归档旧卷的目录前缀。归档目录位于目标
	// 根目录，但不属于根/dblock/dindex 的卷扫描范围，不会出现在“未记录卷”
	// 或“其他文件”列表中。
	quarantineArchivePrefix = "corrupt-"
	// quarantineArchiveLayout 固定使用 UTC，便于跨时区排查。
	quarantineArchiveLayout = "20060102_150405"
)

// repairVolumeRecords 修正“块全部可读、但 remotevolume 大小/哈希与磁盘
// 不一致”的 dblock 记录。只对已经判定异常且没有缺失块的卷做一次额外
// 整体哈希读取；更新成功后清掉 bad 标记，使后续运行不再重复报告。
func (r *runner) repairVolumeRecords(ctx context.Context) error {
	for _, bv := range r.blockVolumes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !bv.bad || !bv.exists || len(bv.missing) > 0 {
			continue
		}
		if bv.manifestBad && bv.vol.Size == bv.actual {
			// manifest 缺失/损坏已无法原地修复；大小与记录一致时不再为了
			// 复核哈希整读一遍卷，避免每次修复都重复付出 IO。
			continue
		}
		hash, err := hashFile(ctx, bv.path)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			r.addError("重新计算数据卷 %s 的整体 SHA256 失败: %v", bv.vol.Name, err)
			continue
		}
		size := bv.actual
		if bv.vol.Size == size && bv.vol.Hash == hash {
			continue
		}
		oldSize, oldHash := bv.vol.Size, bv.vol.Hash
		if err := r.db.UpdateVolumeSizeHash(ctx, bv.vol.ID, size, hash); err != nil {
			r.addError("更新数据卷 %s 的卷记录失败: %v", bv.vol.Name, err)
			continue
		}
		bv.vol.Size = size
		bv.vol.Hash = hash
		r.report.RepairedMetadata = append(r.report.RepairedMetadata, bv.vol.Name)
		r.warn("数据卷 %s 的卷记录已按磁盘内容更新：大小 %d→%d，哈希 %s→%s",
			bv.vol.Name, oldSize, size, oldHash, hash)
		if !bv.manifestBad {
			bv.bad = false
			bv.problem = ""
		}
	}
	return nil
}

// repairMetadata 为校验通过、但 dindex 缺失或损坏的 dblock 重写索引卷。
func (r *runner) repairMetadata(ctx context.Context) error {
	for _, bv := range r.blockVolumes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if bv.bad || !bv.exists {
			// 坏 dblock 会在源目录补块阶段连同新 dindex 一起重写。
			continue
		}
		var good, bad []index.RemoteVolume
		for _, iv := range bv.indexVolumes {
			if st := r.indexState(iv.ID); st != nil && !st.bad {
				good = append(good, iv)
			} else {
				bad = append(bad, iv)
			}
		}
		if len(good) > 0 {
			// 已有可用索引，只清理损坏/缺失的旧记录。
			for _, iv := range bad {
				if err := r.removeIndexVolume(ctx, iv); err != nil {
					r.warn("清理损坏索引卷 %s 失败: %v", iv.Name, err)
				}
			}
			continue
		}

		if err := r.writeDIndex(ctx, bv); err != nil {
			r.addError("重建数据卷 %s 的索引卷失败: %v", bv.vol.Name, err)
			continue
		}
		for _, iv := range bad {
			if err := r.removeIndexVolume(ctx, iv); err != nil {
				r.warn("清理旧索引卷 %s 失败: %v", iv.Name, err)
			}
		}
		r.report.RepairedMetadata = append(r.report.RepairedMetadata, bv.vol.Name)
		r.warn("已重建数据卷 %s 的索引卷（不含 list 条目，重建索引库时会回退读取 dblock）", bv.vol.Name)
	}
	return nil
}

func (r *runner) indexState(id int64) *volumeState {
	for _, st := range r.indexVolumes {
		if st.vol.ID == id {
			return st
		}
	}
	return nil
}

// writeDIndex 根据索引库中的块列表为已有 dblock 生成新的 dindex。
func (r *runner) writeDIndex(ctx context.Context, bv *blockVolumeState) error {
	refs := make([]core.BlockRef, 0, len(bv.blocks))
	for _, block := range bv.blocks {
		refs = append(refs, core.BlockRef{Hash: block.Hash, Size: block.Size})
	}
	hash := bv.vol.Hash
	if actual, err := hashFile(ctx, bv.path); err == nil && actual != "" {
		hash = actual
	} else if hash == "" {
		return fmt.Errorf("计算数据卷哈希失败: %w", err)
	}
	sealed := volume.SealedVolume{
		Name: bv.vol.Name,
		Path: bv.path,
		Size: bv.actual,
		Hash: hash,
	}
	indexVol, err := volume.WriteIndexVolume(volume.WriteIndexOptions{
		TargetDir:   r.task.TargetPath,
		TaskID:      r.task.ID,
		Blocksize:   r.task.Blocksize,
		SourceOS:    fsutil.OSName(),
		Now:         r.now,
		BlockVolume: sealed,
		Blocks:      refs,
	})
	if err != nil {
		return err
	}

	createdAt := r.now().UTC().Format(time.RFC3339)
	record := &index.RemoteVolume{
		Name:      indexVol.Name,
		Type:      "index",
		Size:      indexVol.Size,
		Hash:      indexVol.Hash,
		State:     "uploaded",
		CreatedAt: createdAt,
	}
	if err := r.db.InsertVolume(ctx, record); err != nil {
		_ = os.Remove(indexVol.Path)
		return fmt.Errorf("登记索引卷失败: %w", err)
	}
	if err := r.db.InsertIndexBlockLink(ctx, record.ID, bv.vol.ID); err != nil {
		_ = r.db.DeleteVolume(ctx, record.ID)
		_ = os.Remove(indexVol.Path)
		return fmt.Errorf("登记索引卷关联失败: %w", err)
	}
	bv.indexVolumes = append(bv.indexVolumes, *record)
	r.volumesTotal++
	r.volumesChecked++
	return nil
}

// removeIndexVolume 删除一条 dindex 记录及文件（文件重命名隔离，不直接删除）。
func (r *runner) removeIndexVolume(ctx context.Context, iv index.RemoteVolume) error {
	links, err := r.db.ListIndexBlockLinks(ctx, iv.ID)
	if err != nil {
		return err
	}
	for _, link := range links {
		if err := r.db.DeleteIndexBlockLink(ctx, link.IndexVolumeID, link.BlockVolumeID); err != nil {
			return err
		}
	}
	if err := r.db.DeleteVolume(ctx, iv.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
		return err
	}
	if path, err := volumePath(r.task.TargetPath, iv.Name); err != nil {
		r.warn("无法定位索引卷 %s 的文件: %v", iv.Name, err)
	} else if err := r.quarantineFile(path); err != nil {
		r.warn("归档旧索引卷 %s 失败: %v", iv.Name, err)
	}
	return nil
}

// quarantineFile 把坏卷移动到 {target}/corrupt-时间戳/ 下归档，保留原文件名。
//
// 归档目录惰性创建；同一秒内目录已存在时追加 _2、_3…。文件不存在视为成功；
// 移动失败返回错误，由调用方记 warning，不中断修复。
func (r *runner) quarantineFile(path string) error {
	if path == "" {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	dir, err := r.ensureQuarantineDir()
	if err != nil {
		return err
	}
	return os.Rename(path, filepath.Join(dir, filepath.Base(path)))
}

// ensureQuarantineDir 惰性创建本次运行的归档目录，返回已存在的缓存目录。
func (r *runner) ensureQuarantineDir() (string, error) {
	if r.quarantineDir != "" {
		return r.quarantineDir, nil
	}
	base := filepath.Join(r.task.TargetPath, quarantineArchivePrefix+r.now().UTC().Format(quarantineArchiveLayout))
	for i := 1; ; i++ {
		dir := base
		if i > 1 {
			dir = fmt.Sprintf("%s_%d", base, i)
		}
		err := os.Mkdir(dir, 0o755)
		if err == nil {
			r.quarantineDir = dir
			return dir, nil
		}
		if !os.IsExist(err) {
			return "", fmt.Errorf("创建坏卷归档目录 %s 失败: %w", dir, err)
		}
	}
}
