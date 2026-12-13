//go:build !windows

package fsutil

// AssetGZName 返回当前平台（Linux x64）发布压缩包的文件名。
//
// 发布产物统一命名为固定名 `autobackup_{平台}`，构建脚本压缩后得到
// `autobackup_{平台}.gz`（不带版本号），自动更新按此名在 checksums.txt 中
// 查找校验和。version 参数仅用于调用方语义统一，此处不参与命名。
func AssetGZName(version string) string {
	_ = version
	return "autobackup_linux_x64.gz"
}
