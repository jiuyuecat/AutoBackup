//go:build linux

package fsutil

// ListRoots 返回文件系统根；Linux 只有 "/"。
func ListRoots() ([]string, error) {
	return []string{"/"}, nil
}
