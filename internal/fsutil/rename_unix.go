//go:build linux

package fsutil

import (
	"fmt"
	"os"
)

// AtomicRename 在同一文件系统内原子改名；目标存在时覆盖。
func AtomicRename(oldPath, newPath string) error {
	if err := os.Rename(oldPath, newPath); err != nil {
		return fmt.Errorf("原子改名失败 %s -> %s: %w", oldPath, newPath, err)
	}
	return nil
}
