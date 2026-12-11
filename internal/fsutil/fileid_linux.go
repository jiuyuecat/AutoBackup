//go:build linux

package fsutil

import (
	"fmt"
	"os"
	"syscall"
)

// FileID 返回跟随符号链接后的文件/目录 ID。Linux 使用 stat 的 Dev+Ino。
func FileID(path string) (FileKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return FileKey{}, fmt.Errorf("读取文件 ID 失败 %s: %w", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileKey{}, fmt.Errorf("读取文件 ID 失败 %s: 无法解析 stat 结果", path)
	}
	return FileKey{Volume: uint64(st.Dev), Index: uint64(st.Ino)}, nil
}
