package repair

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/fsutil"
)

// repairFileLists 从索引库重建缺失/损坏的 dlist。每个 dlist 对应一个版本，
// 重建后更新 fileset.volume_id 并隔离旧清单卷。
func (r *runner) repairFileLists(ctx context.Context) error {
	for _, fv := range r.fileVolumes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fv.bad {
			continue
		}
		matched := false
		for _, set := range r.fileSets {
			if set.VolumeID != fv.vol.ID {
				continue
			}
			matched = true
			if err := r.writeDList(ctx, fv, set); err != nil {
				r.addError("重建版本 %s 的清单卷失败: %v", set.Timestamp, err)
				continue
			}
			r.report.RepairedMetadata = append(r.report.RepairedMetadata,
				fmt.Sprintf("清单卷 %s", fv.vol.Name))
		}
		if !matched {
			r.warn("清单卷 %s 没有被任何版本引用，跳过重建", fv.vol.Name)
		}
		if fv.bad {
			r.addError("清单卷 %s 损坏或缺失（%s），无法自动重建，当前版本不保证完整恢复",
				fv.vol.Name, fv.problem)
		}
	}
	return nil
}

// dlistRepairAttempts 限制 dlist 名与索引库记录冲突时的重试次数；策略与
// pipeline 写清单卷一致：版本时间后移 1 秒后重新写盘。
const dlistRepairAttempts = 32

func (r *runner) writeDList(ctx context.Context, fv *volumeState, set index.FileSet) error {
	lookups, err := r.db.ListFileLookupsByFileSet(ctx, set.ID)
	if err != nil {
		return err
	}

	// 先按 blockset_id 去重并批量读取块序列，避免逐文件查询 blockset、
	// blocksetentry、blocklisthash 与 block。
	blocksetIDs := make([]int64, 0)
	seen := make(map[int64]struct{})
	for i := range lookups {
		if err := ctx.Err(); err != nil {
			return err
		}
		lookup := &lookups[i]
		if lookup.Type != "file" || lookup.BlocksetID == 0 {
			continue
		}
		if _, ok := seen[lookup.BlocksetID]; ok {
			continue
		}
		seen[lookup.BlocksetID] = struct{}{}
		blocksetIDs = append(blocksetIDs, lookup.BlocksetID)
	}
	blocksets, err := r.db.GetBlockSetContents(ctx, blocksetIDs)
	if err != nil {
		return fmt.Errorf("批量读取块序列失败: %w", err)
	}

	records := make([]volume.FileListRecord, 0, len(lookups))
	for i := range lookups {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, err := r.fileListRecord(lookups[i], blocksets)
		if err != nil {
			return err
		}
		records = append(records, record)
	}

	ts, err := time.Parse(time.RFC3339, set.Timestamp)
	if err != nil {
		ts = r.now()
	}
	sourceOS := set.SourceOS
	if sourceOS == "" {
		sourceOS = fsutil.OSName()
	}

	for attempt := 0; attempt < dlistRepairAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		versionTS := ts.Add(time.Duration(attempt) * time.Second)
		dlist, err := volume.WriteFileList(volume.WriteFileListOptions{
			TargetDir: r.task.TargetPath,
			TaskID:    r.task.ID,
			Timestamp: versionTS,
			Blocksize: r.task.Blocksize,
			SourceOS:  sourceOS,
			Now:       r.now,
			FileSet: volume.FileSetInfo{
				Timestamp: versionTS.UTC().Format(time.RFC3339),
				IsFull:    set.IsFull,
				FileCount: set.FileCount,
				TotalSize: set.TotalSize,
			},
			Files: records,
		})
		if err != nil {
			return err
		}

		// 写盘只检查磁盘重名；索引库中可能残留同名但文件已丢失的旧记录。
		existing, lookupErr := r.db.GetVolumeByName(ctx, dlist.Name)
		switch {
		case errors.Is(lookupErr, index.ErrNotFound):
			// 名字在索引库中空闲。
		case lookupErr != nil:
			_ = os.Remove(dlist.Path)
			return fmt.Errorf("检查清单卷名 %s 是否被占用失败: %w", dlist.Name, lookupErr)
		case existing.ID == fv.vol.ID:
			// 正要替换的旧记录，事务内会先改名让出唯一名字。
		default:
			_ = os.Remove(dlist.Path)
			r.warn("清单卷名 %s 已被索引库记录 %d 占用，版本时间后移 1 秒后重试",
				dlist.Name, existing.ID)
			continue
		}

		oldName := fv.vol.Name
		oldPath := fv.path
		if err := r.replaceDListRecord(ctx, fv, set.ID, dlist); err != nil {
			_ = os.Remove(dlist.Path)
			return err
		}
		if oldPath != "" && oldPath != dlist.Path {
			if err := r.quarantineFile(oldPath); err != nil {
				r.warn("归档旧清单卷 %s 失败: %v", oldName, err)
			}
		}
		r.volumesTotal++
		r.volumesChecked++
		return nil
	}
	return fmt.Errorf("清单卷名连续 %d 次与索引库记录冲突，无法重建", dlistRepairAttempts)
}

// replaceDListRecord 在单个事务中用新清单卷记录替换旧记录。
//
// 旧记录与新文件同名（旧文件已丢失）时，先把旧记录改名为临时名，避免
// InsertVolume 触发 name 唯一约束；事务回滚会恢复旧名字。fileset.volume_id
// 先指向新记录，再删除旧记录，满足外键约束。
func (r *runner) replaceDListRecord(ctx context.Context, fv *volumeState, filesetID int64, dlist *volume.SealedVolume) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("开始清单卷替换事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if fv.vol.Name == dlist.Name {
		replaced := fmt.Sprintf("%s.replaced-%s", fv.vol.Name,
			r.now().UTC().Format("20060102_150405.000000000"))
		if err := tx.UpdateVolumeName(ctx, fv.vol.ID, replaced); err != nil {
			return err
		}
	}

	record := &index.RemoteVolume{
		Name:      dlist.Name,
		Type:      "files",
		Size:      dlist.Size,
		Hash:      dlist.Hash,
		State:     "uploaded",
		CreatedAt: r.now().UTC().Format(time.RFC3339),
	}
	if err := tx.InsertVolume(ctx, record); err != nil {
		return err
	}
	if err := tx.UpdateFileSetVolume(ctx, filesetID, record.ID); err != nil {
		return err
	}
	if err := tx.DeleteVolume(ctx, fv.vol.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交清单卷替换事务失败: %w", err)
	}
	committed = true

	fv.vol = *record
	fv.path = dlist.Path
	fv.exists = true
	fv.actual = dlist.Size
	fv.bad = false
	return nil
}

// fileListRecord 用批量预取的块序列内容生成一条 filelist 记录。块序列缺失
// 时返回 ErrNotFound，语义与逐文件 GetBlockSet 一致。
func (r *runner) fileListRecord(lookup index.FileLookup, blocksets map[int64]*index.BlockSetContent) (volume.FileListRecord, error) {
	record := volume.FileListRecord{
		Path:       lookup.Path,
		Type:       lookup.Type,
		Size:       lookup.Size,
		MtimeNS:    lookup.MtimeNS,
		LinkTarget: lookup.LinkTarget,
	}
	var meta fsutil.Meta
	if lookup.MetaJSON != "" {
		if err := json.Unmarshal([]byte(lookup.MetaJSON), &meta); err == nil {
			record.Mode = meta.Mode
			record.Attrs = meta.Attrs
			record.UID = meta.UID
			record.GID = meta.GID
		}
	}
	if lookup.Type != "file" || lookup.BlocksetID == 0 {
		return record, nil
	}

	content, ok := blocksets[lookup.BlocksetID]
	if !ok {
		return record, fmt.Errorf("读取文件 %s 的块序列 %d 失败: %w",
			lookup.Path, lookup.BlocksetID, index.ErrNotFound)
	}
	if len(content.Entries) == 1 && len(content.ListHashes) == 0 {
		record.BlockHash = content.Entries[0].Block.Hash
		return record, nil
	}
	record.BlockLists = make([]string, 0, len(content.ListHashes))
	record.BlockLists = append(record.BlockLists, content.ListHashes...)
	return record, nil
}
