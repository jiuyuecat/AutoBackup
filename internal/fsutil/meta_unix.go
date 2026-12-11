//go:build linux

package fsutil

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

// fillMeta 补齐 Linux 专属元数据：权限位、uid/gid、mtime。
func fillMeta(path string, fi os.FileInfo, m *Meta) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("读取 Unix 文件元数据失败 %s: 无法解析 stat 结果", path)
	}
	m.Mode = st.Mode & 0o7777
	m.UID = st.Uid
	m.GID = st.Gid
	// 32 位 Linux 上 Timespec 的 Sec/Nsec 是 int32，先加宽再做纳秒换算。
	m.MtimeNS = int64(st.Mtim.Sec)*int64(time.Second) + int64(st.Mtim.Nsec)
	return nil
}

// IsSpecial 判断路径是否为 socket、FIFO 或设备文件；不跟随符号链接。
func IsSpecial(path string) (bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return false, fmt.Errorf("检查特殊文件失败 %s: %w", path, err)
	}
	special := fi.Mode()&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice|os.ModeCharDevice) != 0
	return special, nil
}

// applyMeta 恢复 Linux 的 mode、mtime 与属主（仅 root）。
func applyMeta(path string, meta Meta, sourceOS string) []error {
	var warns []error

	// Linux 来源的 0/0 是真实 root:root，非 root 恢复必须报告属主未恢复；
	// Windows 来源或来源未知时 0/0 视为“未提供”，保持原有跳过行为。
	ownerProvided := meta.UID != 0 || meta.GID != 0 || sourceOS == "linux"
	if ownerProvided {
		if os.Geteuid() == 0 {
			if err := os.Chown(path, int(meta.UID), int(meta.GID)); err != nil {
				warns = append(warns, fmt.Errorf("恢复属主失败 %s（uid=%d gid=%d）: %w",
					path, meta.UID, meta.GID, err))
			}
		} else {
			warns = append(warns, fmt.Errorf("权限不足，属主未恢复 %s（uid=%d gid=%d，需要 root）",
				path, meta.UID, meta.GID))
		}
	}

	if meta.Mode != 0 {
		if err := os.Chmod(path, unixFileMode(meta.Mode)); err != nil {
			warns = append(warns, fmt.Errorf("恢复权限失败 %s（mode=%04o）: %w", path, meta.Mode, err))
		}
	}

	if meta.MtimeNS != 0 {
		t := time.Unix(0, meta.MtimeNS)
		// 备份场景没有保存 atime，统一用 mtime 填充，避免把 atime 改成当前时间。
		if err := os.Chtimes(path, t, t); err != nil {
			warns = append(warns, fmt.Errorf("恢复修改时间失败 %s: %w", path, err))
		}
	}

	return warns
}

// unixFileMode 把清单里的 0xxx 权限位转换为 os.FileMode，保留 setuid/setgid/sticky。
func unixFileMode(mode uint32) os.FileMode {
	fm := os.FileMode(mode & 0o777)
	if mode&0o4000 != 0 {
		fm |= os.ModeSetuid
	}
	if mode&0o2000 != 0 {
		fm |= os.ModeSetgid
	}
	if mode&0o1000 != 0 {
		fm |= os.ModeSticky
	}
	return fm
}
