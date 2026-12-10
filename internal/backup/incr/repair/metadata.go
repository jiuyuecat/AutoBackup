package repair

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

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
			r.report.Errors = append(r.report.Errors,
				fmt.Sprintf("重建数据卷 %s 的索引卷失败: %v", bv.vol.Name, err))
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
	if path, err := volumePath(r.task.TargetPath, iv.Name); err == nil {
		_ = quarantineFile(path)
	}
	return nil
}

// quarantineFile 把坏卷重命名为 .corrupt-时间戳，便于人工保留与排查。
func quarantineFile(path string) error {
	if path == "" {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	stamp := time.Now().UTC().Format("20060102_150405.000000000")
	return os.Rename(path, path+".corrupt-"+stamp)
}
