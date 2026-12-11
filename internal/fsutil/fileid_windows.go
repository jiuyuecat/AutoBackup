//go:build windows

package fsutil

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// FileID 返回跟随符号链接/目录联接后的文件/目录 ID。
//
// Windows 没有便捷的 os.FileInfo 文件 ID；用 CreateFile + GetFileInformationByHandle
// 读取卷序列号与文件索引。目录需要 FILE_FLAG_BACKUP_SEMANTICS；不设置
// FILE_FLAG_OPEN_REPARSE_POINT 以保证与扫描时的 os.Stat 一样跟随链接。
func FileID(path string) (FileKey, error) {
	ptr, err := windows.UTF16PtrFromString(LongPath(path))
	if err != nil {
		return FileKey{}, fmt.Errorf("读取文件 ID 失败 %s: %w", path, err)
	}
	handle, err := windows.CreateFile(
		ptr,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return FileKey{}, fmt.Errorf("读取文件 ID 失败 %s: %w", path, err)
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return FileKey{}, fmt.Errorf("读取文件 ID 失败 %s: %w", path, err)
	}
	return FileKey{
		Volume: uint64(info.VolumeSerialNumber),
		Index:  uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
	}, nil
}
