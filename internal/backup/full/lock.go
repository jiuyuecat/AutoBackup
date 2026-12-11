package full

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"autobackup/internal/fsutil"
)

// acquireTaskLock 获取 {lockDir}/{taskID}.lock。
//
// 返回 acquired=false 表示锁已被其他实例持有，调用方应跳过本次操作；
// lockDir 为空表示未启用任务锁，直接返回 nil,true,nil。
func (e *Engine) acquireTaskLock(taskID string) (fsutil.Lock, bool, error) {
	if strings.TrimSpace(e.lockDir) == "" {
		return nil, true, nil
	}
	lock, err := fsutil.NewLock(filepath.Join(e.lockDir, taskID+".lock"))
	if err != nil {
		return nil, false, fmt.Errorf("准备任务锁失败: %w", err)
	}
	if err := lock.Lock(); err != nil {
		_ = lock.Close()
		if errors.Is(err, fsutil.ErrLocked) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("获取任务锁失败: %w", err)
	}
	return lock, true, nil
}

// releaseTaskLock 释放并关闭任务锁；失败只记 warning，不影响备份结果。
func (e *Engine) releaseTaskLock(lock fsutil.Lock) {
	if lock == nil {
		return
	}
	if err := lock.Unlock(); err != nil {
		e.warn("释放任务锁失败: %v", err)
	}
	if err := lock.Close(); err != nil {
		e.warn("关闭任务锁失败: %v", err)
	}
}
