package incr

import (
	"context"
	"errors"
	"fmt"
	"time"

	"autobackup/internal/backup/incr/index"
)

const (
	// cleanupBaseTimeout 是失败清理的基础预算，按卷数线性放大；清理不会再因
	// 固定的 5s 预算在大量卷时中途失败并逐块告警。
	cleanupBaseTimeout      = 30 * time.Second
	cleanupPerVolumeTimeout = 200 * time.Millisecond
	cleanupMaxTimeout       = 5 * time.Minute
)

func cleanupBudget(volumeCount int) time.Duration {
	budget := cleanupBaseTimeout + time.Duration(volumeCount)*cleanupPerVolumeTimeout
	if budget > cleanupMaxTimeout {
		return cleanupMaxTimeout
	}
	return budget
}

// cleanupFailure 在 fileset 尚未提交成功时清理本次运行留下的产物。
//
// 使用独立的 Background + 按卷数放大的超时，不受取消 ctx 影响；清理错误汇总
// 为一条 warning，不掩盖原始错误。只处理本次运行新建的卷与块，绝不触碰复用
// 到的旧卷/旧块；仍被旧版本引用的块（blocksetentry 或 blocklisthash）会让
// 整个卷文件与记录保留下来。
func (r *run) cleanupFailure() {
	if r.committed {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanupBudget(len(r.createdVolumes)))
	defer cancel()

	// 1. 中止当前未封卷的 dblock，删除临时文件。
	if r.writer != nil {
		if err := r.writer.Abort(); err != nil {
			r.warn("清理临时数据卷失败: %v", err)
		}
		r.writer = nil
	}

	// 2. 删除未提交的 dlist（已改名到正式路径的情况）。
	if r.dlistPath != "" {
		r.removeVolumeFile(r.dlistPath)
	}

	// 3. 删除本次提交过的 dblock/dindex 的块、indexblocklink、remotevolume
	// 记录与磁盘文件。kept 记录因仍有旧版本引用而必须保留的卷（配对 dindex
	// 一并保留）。
	kept := make(map[int64]bool)
	failed := 0
	var firstErr error
	interrupted := false
	for _, volume := range r.createdVolumes {
		if err := ctx.Err(); err != nil {
			interrupted = true
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		if err := r.cleanupCreatedVolume(ctx, volume, kept); err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	switch {
	case interrupted:
		r.warn("失败清理未完成：%v；剩余卷记录由下次启动对账处理", firstErr)
	case failed > 0:
		r.warn("失败清理有 %d 个卷未完成：%v；相关记录由下次启动对账处理", failed, firstErr)
	}

	// 4. 先删除 pending 清单，避免清单文件阻止下面的 tmp 目录清理；失败路径
	// 已在本函数中显式删除卷文件，不依赖清单。
	if r.journal != nil {
		r.journal.clear()
	}

	// 5. 清理 tmp 下本任务残留。当前 writer 已 Abort，这里覆盖此前封卷失败等
	// 情况留下的临时文件。
	if warnings, err := r.cleanTmp(); err != nil {
		r.warn("清理临时目录失败: %v", err)
	} else {
		for _, warning := range warnings {
			r.warn("%s", warning)
		}
		r.removeEmptyTmpDir()
	}
}

// cleanupCreatedVolume 清理一个本次新建的卷。blocks 卷只有在没有任何块被
// 旧版本引用时才连同文件与记录一起删除；否则保留卷及其配对 dindex。
func (r *run) cleanupCreatedVolume(ctx context.Context, volume createdVolume, kept map[int64]bool) error {
	if kept[volume.dbID] {
		return nil
	}
	if volume.kind == "blocks" {
		return r.cleanupBlocksVolume(ctx, volume, kept)
	}
	return r.cleanupIndexVolume(ctx, volume)
}

func (r *run) cleanupBlocksVolume(ctx context.Context, volume createdVolume, kept map[int64]bool) error {
	// ListUnreferencedBlocksByVolume 同时排除 blocksetentry 与 blocklisthash
	// 引用的块：blocklisthash 只按 hash 引用且没有外键，不能依赖 DeleteBlock
	// 的失败来发现。
	unreferenced, err := r.db.ListUnreferencedBlocksByVolume(ctx, volume.dbID)
	if err != nil {
		keepCreatedVolume(kept, volume)
		return fmt.Errorf("查询卷 %s 的无引用块失败: %w", volume.name, err)
	}
	ids := make([]int64, 0, len(unreferenced))
	for _, block := range unreferenced {
		ids = append(ids, block.ID)
	}
	if _, err := r.db.DeleteBlocksByIDs(ctx, ids); err != nil {
		keepCreatedVolume(kept, volume)
		return fmt.Errorf("删除卷 %s 的无引用块失败: %w", volume.name, err)
	}

	remaining, err := r.db.ListBlocksByVolume(ctx, volume.dbID)
	if err != nil {
		keepCreatedVolume(kept, volume)
		return fmt.Errorf("读取卷 %s 的剩余块失败: %w", volume.name, err)
	}
	if len(remaining) > 0 {
		// 仍有块被旧版本引用：卷文件与记录（以及配对 dindex）必须保留。
		keepCreatedVolume(kept, volume)
		return nil
	}

	r.removeVolumeFile(volume.path)
	if _, err := r.db.DeleteIndexBlockLinksByVolume(ctx, volume.dbID); err != nil {
		r.markTemporary(ctx, volume.dbID)
		return fmt.Errorf("清理卷 %s 的索引关联失败: %w", volume.name, err)
	}
	if err := r.db.DeleteVolume(ctx, volume.dbID); err != nil && !errors.Is(err, index.ErrNotFound) {
		r.markTemporary(ctx, volume.dbID)
		return fmt.Errorf("删除卷记录 %s 失败: %w", volume.name, err)
	}
	return nil
}

func (r *run) cleanupIndexVolume(ctx context.Context, volume createdVolume) error {
	r.removeVolumeFile(volume.path)
	if _, err := r.db.DeleteIndexBlockLinksByVolume(ctx, volume.dbID); err != nil {
		r.markTemporary(ctx, volume.dbID)
		return fmt.Errorf("清理卷 %s 的索引关联失败: %w", volume.name, err)
	}
	if err := r.db.DeleteVolume(ctx, volume.dbID); err != nil && !errors.Is(err, index.ErrNotFound) {
		r.markTemporary(ctx, volume.dbID)
		return fmt.Errorf("删除卷记录 %s 失败: %w", volume.name, err)
	}
	return nil
}

// markTemporary 在卷文件已删除但记录未清理干净时标记为 temporary，交给启动
// 对账继续删除；失败只由上层汇总 warning，不逐卷刷日志。
func (r *run) markTemporary(ctx context.Context, volumeID int64) {
	_ = r.db.UpdateVolumeState(ctx, volumeID, "temporary")
}

// keepCreatedVolume 标记卷及其配对 dindex 必须保留。
func keepCreatedVolume(kept map[int64]bool, volume createdVolume) {
	kept[volume.dbID] = true
	if volume.indexID != 0 {
		kept[volume.indexID] = true
	}
}
