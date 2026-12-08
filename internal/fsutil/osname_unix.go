//go:build linux

package fsutil

// OSName 返回写入卷清单的来源系统名称。
func OSName() string { return "linux" }
