//go:build windows

package fsutil

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// ListRoots 枚举当前存在的盘符，格式为 "C:\\"。
func ListRoots() ([]string, error) {
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return nil, fmt.Errorf("枚举盘符失败: %w", err)
	}

	roots := make([]string, 0, 8)
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) != 0 {
			roots = append(roots, fmt.Sprintf("%c:\\", 'A'+i))
		}
	}
	return roots, nil
}
