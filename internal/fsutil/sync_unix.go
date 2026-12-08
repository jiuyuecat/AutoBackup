//go:build linux

package fsutil

import (
	"fmt"
	"os"
)

// SyncDir 对目录执行 fsync，确保目录项变更落盘。
func SyncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("打开目录失败 %s: %w", dir, err)
	}
	defer f.Close()

	if err := f.Sync(); err != nil {
		return fmt.Errorf("同步目录失败 %s: %w", dir, err)
	}
	return nil
}
