//go:build windows

package fsutil

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// fillMeta 补齐 Windows 专属元数据：文件属性与只读近似权限。
func fillMeta(path string, _ os.FileInfo, m *Meta) error {
	ptr, err := windows.UTF16PtrFromString(LongPath(path))
	if err != nil {
		return fmt.Errorf("读取 Windows 文件属性失败 %s: %w", path, err)
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return fmt.Errorf("读取 Windows 文件属性失败 %s: %w", path, err)
	}
	m.Attrs = attrs
	m.Mode = windowsMode(m.Type, attrs)
	return nil
}

// IsSpecial 在 Windows 上恒为 false；Windows 没有 Unix 的 socket/FIFO/设备文件。
func IsSpecial(string) (bool, error) {
	return false, nil
}

// applyMeta 恢复 Windows 的 mtime 与文件属性。
//
// meta.Attrs 非 0（Windows 来源）时恢复只读/隐藏/系统/归档位，并保留目录、
// 重解析点等运行时属性；meta.Attrs 为 0（跨系统来源）时按 mode 的写权限
// 推断只读位。uid/gid 在 Windows 上忽略。
func applyMeta(path string, meta Meta, _ string) []error {
	var warns []error

	ptr, err := windows.UTF16PtrFromString(LongPath(path))
	if err != nil {
		return []error{fmt.Errorf("恢复元数据失败 %s: %w", path, err)}
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return []error{fmt.Errorf("恢复元数据失败，无法访问 %s: %w", path, err)}
	}

	next := attrs
	switch {
	case meta.Attrs != 0:
		next = (attrs &^ attrRestoreMask) | (meta.Attrs & attrRestoreMask)
	default:
		if readOnly, ok := desiredReadOnly(meta); ok {
			if readOnly {
				next |= windows.FILE_ATTRIBUTE_READONLY
			} else {
				next &^= windows.FILE_ATTRIBUTE_READONLY
			}
		}
	}
	if next != attrs {
		if err := windows.SetFileAttributes(ptr, next); err != nil {
			warns = append(warns, fmt.Errorf("恢复文件属性失败 %s: %w", path, err))
		}
	}

	if meta.MtimeNS != 0 {
		t := time.Unix(0, meta.MtimeNS)
		if err := os.Chtimes(path, t, t); err != nil {
			warns = append(warns, fmt.Errorf("恢复修改时间失败 %s: %w", path, err))
		}
	}

	return warns
}

// attrRestoreMask 是恢复时允许改写的属性位；目录、重解析点等位保持目标现状。
const attrRestoreMask = windows.FILE_ATTRIBUTE_READONLY |
	windows.FILE_ATTRIBUTE_HIDDEN |
	windows.FILE_ATTRIBUTE_SYSTEM |
	windows.FILE_ATTRIBUTE_ARCHIVE

// windowsMode 用只读位近似 Unix 权限；目录必须保留执行位，否则恢复后无法进入。
func windowsMode(typ string, attrs uint32) uint32 {
	readOnly := attrs&windows.FILE_ATTRIBUTE_READONLY != 0
	switch typ {
	case "dir":
		if readOnly {
			return 0o555
		}
		return 0o755
	case "symlink":
		if readOnly {
			return 0o444
		}
		return 0o644
	default:
		if readOnly {
			return 0o444
		}
		return 0o644
	}
}

// desiredReadOnly 从 mode 判断只读；mode 缺失时退回 attrs 的只读位。
func desiredReadOnly(meta Meta) (bool, bool) {
	if meta.Mode != 0 {
		return meta.Mode&0o222 == 0, true
	}
	if meta.Attrs != 0 {
		return meta.Attrs&windows.FILE_ATTRIBUTE_READONLY != 0, true
	}
	return false, false
}
