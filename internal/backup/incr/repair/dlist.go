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
				r.report.Errors = append(r.report.Errors,
					fmt.Sprintf("重建版本 %s 的清单卷失败: %v", set.Timestamp, err))
				continue
			}
			r.report.RepairedMetadata = append(r.report.RepairedMetadata,
				fmt.Sprintf("清单卷 %s", fv.vol.Name))
		}
		if !matched {
			r.warn("清单卷 %s 没有被任何版本引用，跳过重建", fv.vol.Name)
		}
		if fv.bad {
			r.report.Errors = append(r.report.Errors,
				fmt.Sprintf("清单卷 %s 损坏或缺失（%s），无法自动重建，当前版本不保证完整恢复", fv.vol.Name, fv.problem))
		}
	}
	return nil
}

func (r *runner) writeDList(ctx context.Context, fv *volumeState, set index.FileSet) error {
	lookups, err := r.db.ListFileLookupsByFileSet(ctx, set.ID)
	if err != nil {
		return err
	}
	records := make([]volume.FileListRecord, 0, len(lookups))
	for _, lookup := range lookups {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, err := r.fileListRecord(ctx, lookup)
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
	dlist, err := volume.WriteFileList(volume.WriteFileListOptions{
		TargetDir: r.task.TargetPath,
		TaskID:    r.task.ID,
		Timestamp: ts,
		Blocksize: r.task.Blocksize,
		SourceOS:  sourceOS,
		Now:       r.now,
		FileSet: volume.FileSetInfo{
			Timestamp: set.Timestamp,
			IsFull:    set.IsFull,
			FileCount: set.FileCount,
			TotalSize: set.TotalSize,
		},
		Files: records,
	})
	if err != nil {
		return err
	}

	oldPath := fv.path
	oldName := fv.vol.Name
	renamed := false
	if oldName == dlist.Name {
		// 新清单与原记录同名（旧文件已缺失）时，先给旧记录让出唯一名字。
		replaced := oldName + ".replaced-" + r.now().UTC().Format("20060102_150405.000000000")
		if err := r.db.UpdateVolumeName(ctx, fv.vol.ID, replaced); err != nil {
			_ = os.Remove(dlist.Path)
			return err
		}
		renamed = true
	}
	revertName := func() {
		if renamed {
			_ = r.db.UpdateVolumeName(context.Background(), fv.vol.ID, oldName)
		}
	}

	createdAt := r.now().UTC().Format(time.RFC3339)
	record := &index.RemoteVolume{
		Name:      dlist.Name,
		Type:      "files",
		Size:      dlist.Size,
		Hash:      dlist.Hash,
		State:     "uploaded",
		CreatedAt: createdAt,
	}
	if err := r.db.InsertVolume(ctx, record); err != nil {
		_ = os.Remove(dlist.Path)
		revertName()
		return err
	}
	if err := r.db.UpdateFileSetVolume(ctx, set.ID, record.ID); err != nil {
		_ = r.db.DeleteVolume(ctx, record.ID)
		_ = os.Remove(dlist.Path)
		revertName()
		return err
	}
	if err := r.db.DeleteVolume(ctx, fv.vol.ID); err != nil && !errors.Is(err, index.ErrNotFound) {
		r.warn("删除旧清单卷记录 %s 失败: %v", oldName, err)
	}
	if oldPath != "" && oldPath != dlist.Path {
		if err := quarantineFile(oldPath); err != nil {
			r.warn("隔离旧清单卷 %s 失败: %v", oldName, err)
		}
	}
	fv.bad = false
	fv.vol = *record
	fv.path = dlist.Path
	fv.exists = true
	fv.actual = dlist.Size
	fv.hash = dlist.Hash
	r.volumesTotal++
	r.volumesChecked++
	return nil
}

func (r *runner) fileListRecord(ctx context.Context, lookup index.FileLookup) (volume.FileListRecord, error) {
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

	blockSet, err := r.db.GetBlockSet(ctx, lookup.BlocksetID)
	if err != nil {
		return record, fmt.Errorf("读取文件 %s 的块序列失败: %w", lookup.Path, err)
	}
	entries, err := r.db.ListBlockSetEntries(ctx, blockSet.ID)
	if err != nil {
		return record, err
	}
	lists, err := r.db.ListBlockListHashes(ctx, blockSet.ID)
	if err != nil {
		return record, err
	}
	if len(entries) == 1 && len(lists) == 0 {
		block, err := r.db.GetBlock(ctx, entries[0].BlockID)
		if err != nil {
			return record, err
		}
		record.BlockHash = block.Hash
		return record, nil
	}
	record.BlockLists = make([]string, 0, len(lists))
	for _, item := range lists {
		record.BlockLists = append(record.BlockLists, item.Hash)
	}
	return record, nil
}
