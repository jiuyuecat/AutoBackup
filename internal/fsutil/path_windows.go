//go:build windows

package fsutil

import (
	"fmt"
	"path/filepath"
	"strings"
)

const (
	// longPathThreshold 超过该长度才加长路径前缀；留出余量避免接近 260。
	longPathThreshold = 240
	longPathPrefix    = `\\?\`
	longPathUNCPrefix = `\\?\UNC\`
)

// IsValidName 按 Windows 规则校验单个文件名（不含路径分隔符）。
//
// 拒绝保留设备名（含带扩展名的形式）、非法字符、控制字符以及结尾的点/空格。
func IsValidName(name string) error {
	switch name {
	case "":
		return fmt.Errorf("文件名不能为空")
	case ".":
		return fmt.Errorf("文件名不能是 \".\"")
	case "..":
		return fmt.Errorf("文件名不能是 \"..\"")
	}

	for _, r := range name {
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			return fmt.Errorf("文件名 %q 包含非法字符 %q", name, r)
		}
		if r < 32 {
			return fmt.Errorf("文件名 %q 包含控制字符 U+%04X", name, r)
		}
	}

	if strings.HasSuffix(name, ".") {
		return fmt.Errorf("文件名 %q 不能以点结尾", name)
	}
	if strings.HasSuffix(name, " ") {
		return fmt.Errorf("文件名 %q 不能以空格结尾", name)
	}

	// 设备名匹配忽略大小写、忽略扩展名；"CON .txt" 这类 Windows 也会当设备名的
	// 形式一并拒绝（去掉点/空格后再比较）。
	base := name
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.ToUpper(strings.TrimRight(base, " ."))
	if isReservedDeviceName(base) {
		return fmt.Errorf("文件名 %q 是 Windows 保留设备名", name)
	}

	return nil
}

// isReservedDeviceName 判断大写形式的基础名是否为 Windows 保留设备名。
func isReservedDeviceName(base string) bool {
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 {
		switch base[:3] {
		case "COM", "LPT":
			return base[3] >= '1' && base[3] <= '9'
		}
	}
	return false
}

// LongPath 在 Windows 上为超过 240 字符的绝对路径添加 \\?\ 前缀。
//
// 对已是 \\?\ 前缀的路径幂等；UNC 路径转换为 \\?\UNC\server\share 形式。
// 非绝对路径与设备路径（\\.\）原样返回。
func LongPath(path string) string {
	if len(path) <= longPathThreshold {
		return path
	}

	p := strings.ReplaceAll(path, "/", `\`)
	if strings.HasPrefix(p, longPathPrefix) {
		return path
	}
	if !filepath.IsAbs(p) {
		return path
	}
	if strings.HasPrefix(p, `\\.\`) {
		return path
	}
	if strings.HasPrefix(p, `\\`) {
		return longPathUNCPrefix + strings.TrimPrefix(p, `\\`)
	}
	return longPathPrefix + p
}

// caseSensitivityKey 返回大小写探测的缓存键：卷 + 完整目录路径。
// Windows 26 目录可单独启用大小写敏感，不能只按卷共享探测结果。
func caseSensitivityKey(path string) (string, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	abs = filepath.Clean(abs)
	volume := strings.ToLower(filepath.VolumeName(abs))
	if volume == "" {
		return strings.ToLower(abs), true
	}
	return strings.ToLower(volume + "\x00" + abs), true
}
