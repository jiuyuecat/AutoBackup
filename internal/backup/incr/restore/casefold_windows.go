//go:build windows

package restore

// caseInsensitiveTarget 表示目标文件系统不区分大小写。
//
// 平台差异按项目约定应放在 internal/fsutil；本任务不允许修改 fsutil，因此
// 在恢复包内用 build tag 提供该常量，后续可迁移为 fsutil 的平台能力探测。
const caseInsensitiveTarget = true
