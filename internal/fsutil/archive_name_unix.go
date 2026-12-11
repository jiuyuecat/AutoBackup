//go:build !windows

package fsutil

// NormalizeArchiveName 把 zip/归档条目名规范化为平台期望的 "/" 分隔形式。
//
// Linux（及其它 Unix）上反斜杠是合法文件名字符，不能当路径分隔符；只保留
// 原始条目名，由调用方按 "/" 分段校验。
func NormalizeArchiveName(name string) string {
	return name
}
