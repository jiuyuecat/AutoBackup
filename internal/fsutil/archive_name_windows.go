//go:build windows

package fsutil

import "strings"

// NormalizeArchiveName 把 zip/归档条目名规范化为平台期望的 "/" 分隔形式。
//
// Windows 上反斜杠也可能是路径分隔符（外部 zip 工具常见），因此统一转为
// "/"，再由调用方做绝对路径、盘符、保留名与 .. 校验。Linux 上反斜杠是合法
// 文件名字符，不能当分隔符处理。
func NormalizeArchiveName(name string) string {
	return strings.ReplaceAll(name, `\`, "/")
}
