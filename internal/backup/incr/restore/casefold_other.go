//go:build !windows

package restore

// caseInsensitiveTarget 表示目标文件系统区分大小写。v1 只支持 Windows 与
// Linux；Linux 上 A.txt 与 a.txt 是两个合法文件。
const caseInsensitiveTarget = false
