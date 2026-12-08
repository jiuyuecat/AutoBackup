//go:build linux

package fsutil

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// unixNameMax 是 Linux 单个文件名（单段）的字节上限（NAME_MAX）。
const unixNameMax = 255

// IsValidName 按 Linux 规则校验单个文件名（不含路径分隔符）。
//
// 非 UTF-8 文件名在 v1 中不静默替换：返回错误，由扫描/恢复流程跳过并告警。
func IsValidName(name string) error {
	switch name {
	case "":
		return fmt.Errorf("文件名不能为空")
	case ".":
		return fmt.Errorf("文件名不能是 \".\"")
	case "..":
		return fmt.Errorf("文件名不能是 \"..\"")
	}
	if strings.ContainsRune(name, '/') {
		return fmt.Errorf("文件名 %q 不能包含路径分隔符 \"/\"", name)
	}
	if strings.ContainsRune(name, 0) {
		return fmt.Errorf("文件名 %q 不能包含 NUL 字符", name)
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("文件名不是合法的 UTF-8 编码: %q", name)
	}
	if len(name) > unixNameMax {
		return fmt.Errorf("文件名超过 %d 字节（实际 %d 字节）", unixNameMax, len(name))
	}
	return nil
}

// LongPath 在 Linux 上原样返回路径。
func LongPath(path string) string {
	return path
}
