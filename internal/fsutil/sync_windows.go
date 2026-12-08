//go:build windows

package fsutil

// SyncDir 在 Windows 上是 no-op：目录句柄不支持 fsync 语义。
func SyncDir(string) error {
	return nil
}
