// Package version 保存构建时注入的版本信息。
package version

import (
	"fmt"
	"runtime"
)

// 以下变量由构建脚本通过 -ldflags "-X ..." 注入。
var (
	Version   = "dev"
	Commit    = "none"
	BuildDate = "unknown"
)

// String 返回包含版本、提交、构建时间与运行平台的多行描述。
func String() string {
	return fmt.Sprintf("AutoBackup %s\ncommit: %s\nbuild: %s\ngo: %s %s/%s",
		Version, Commit, BuildDate, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
