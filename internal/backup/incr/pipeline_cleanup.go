package incr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"autobackup/internal/backup/incr/index"
)

// cleanupFailure 在 fileset 尚未提交成功时清理本次运行留下的产物。
//
// 使用独立的 Background + 5s 超时，不受取消 ctx 影响；清理错误只记 warning，
// 不掩盖原始错误。只处理本次运行新建的卷与块，绝不触碰复用到的旧卷/旧块。
func (r *run) cleanupFailure() {
	if r.committed {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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
	// 记录与磁盘文件。只处理本次新建的卷；复用到的旧卷/旧块不在此列。
	for _, volume := range r.createdVolumes {
		r.removeVolumeFile(volume.path)

		if volume.kind == "blocks" {
			keep := false
			for _, blockID := range volume.blockIDs {
				if err := r.db.DeleteBlock(ctx, blockID); err != nil && !errors.Is(err, index.ErrNotFound) {
					// 块仍被 blocksetentry 引用时不能删卷，保留记录交给对账处理。
					r.warn("清理块 %d 失败: %v", blockID, err)
					keep = true
				}
			}
			if keep {
				r.markTemporary(ctx, volume)
				continue
			}
		}

		if _, err := r.db.DeleteIndexBlockLinksByVolume(ctx, volume.dbID); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				r.warn("清理卷 %q 的索引关联超时: %v", volume.name, ctxErr)
			} else {
				r.warn("清理卷 %q 的索引关联失败: %v", volume.name, err)
			}
			r.markTemporary(ctx, volume)
			continue
		}

		if err := r.db.DeleteVolume(ctx, volume.dbID); err != nil && !errors.Is(err, index.ErrNotFound) {
			r.warn("删除卷记录 %q 失败: %v", volume.name, err)
			r.markTemporary(ctx, volume)
		}
	}

	// 4. 先删除 pending 清单，避免清单文件阻止下面的 .tmp 目录清理；失败路径
	// 已在本函数中显式删除卷文件，不依赖清单。
	if r.journal != nil {
		r.journal.clear()
	}

	// 5. 清理 .tmp 下本任务残留。当前 writer 已 Abort，这里覆盖此前封卷失败等
	// 情况留下的临时文件。
	if warnings, err := r.cleanTmp(); err != nil {
		r.warn("清理临时目录失败: %v", err)
	} else {
		for _, warning := range warnings {
			r.warn("%s", warning)
		}
		_ = os.Remove(filepath.Join(r.target, ".tmp"))
	}
}

// markTemporary 在卷记录无法完整删除时标记为 temporary，让启动对账
// （P2-6）可以继续清理。
func (r *run) markTemporary(ctx context.Context, volume createdVolume) {
	if err := r.db.UpdateVolumeState(ctx, volume.dbID, "temporary"); err != nil &&
		!errors.Is(err, index.ErrNotFound) {
		r.warn("标记卷 %q 状态为 temporary 失败: %v", volume.name, err)
	}
}
