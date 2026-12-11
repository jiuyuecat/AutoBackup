// Package incr 内的警告文案工具。主代理在 pipeline_process.go 的并行化完成后，
// 把 r.warn 的“跳过文件”调用接到 SimplifySkipWarning：原始错误完整写入日志，
// 推送给前端的通知则使用这里的中文短因。
package incr

import (
	"strings"

	"autobackup/internal/fsutil"
)

// SimplifySkipWarning 生成推送给前端的“跳过文件”短文案：
//
//	[任务ID] 跳过 <文件名/相对路径>：<中文短因>
//
// 完整原始错误（含绝对路径与英文）仍由调用方在 WARN 日志里保留，不在通知里重复。
func SimplifySkipWarning(taskID, path string, err error) string {
	base := path
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	cause := fsutil.SkipCause(err)
	if taskID == "" {
		return "跳过 " + base + "：" + cause
	}
	return "[" + taskID + "] 跳过 " + base + "：" + cause
}

// SimplifySkipWarningText 与 SimplifySkipWarning 类似，但接收已格式化的原始
// warning 文本（例如压缩结果里保存的 "跳过文件 x: open x: ..."）。
func SimplifySkipWarningText(taskID, rawWarning string) string {
	return fsutil.WarningText(taskID, rawWarning)
}

// SimplifyRepairWarningText 简化校验/修复作业产生的 warning：
//
//	跳过 <文件名>：<中文短因>
//
// 与备份通知不同，修复作业的最终推送统一由 repairjob 加 "[修复]" 前缀，
// 因此这里不附加任务 ID。IO 错误（例如 "读取源文件 x 失败: read ABS:
// The process cannot access the file…"）折叠为一句中文短因并只保留相对
// 文件名；业务类警告（"仅校验模式：没有修改任何卷或索引库"、
// "块序列校验失败" 等）保持原文。原始完整错误仍由调用方保留在日志里。
func SimplifyRepairWarningText(rawWarning string) string {
	return fsutil.WarningText("", rawWarning)
}
