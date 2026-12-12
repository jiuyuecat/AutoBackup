package util

import (
	"fmt"
	"time"
)

// FormatElapsed 按备份日志惯例格式化耗时：>=1h 用 h、>=1m 用 m、否则用 s，
// 均保留两位小数。与 full/incr 引擎现有实现一致。
//
// 本批次只提供公共实现，尚未替换各引擎的私有同名函数；后续可在文件不再
// 被并行修改时统一改为调用本函数。
func FormatElapsed(d time.Duration) string {
	seconds := d.Seconds()
	switch {
	case seconds >= 3600:
		return fmt.Sprintf("%.2fh", seconds/3600)
	case seconds >= 60:
		return fmt.Sprintf("%.2fm", seconds/60)
	default:
		return fmt.Sprintf("%.2fs", seconds)
	}
}
