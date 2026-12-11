package fsutil

import (
	"errors"
	"os"
	"strings"
)

// 跳过文件时推送给前端的中文短因。完整原始错误仍由调用方写进日志。
const (
	SkipCauseBusy       = "文件被其他程序占用"
	SkipCausePermission = "没有读取权限"
	SkipCauseNotFound   = "文件不存在"
	SkipCauseReadFail   = "读取失败"
)

// isWindowsBusyErrno 判断 errno 是否为 Windows 的共享冲突(32)/锁冲突(33)。
// 抽成平台无关函数便于单测；实际调用只在 Windows build 的 IsFileBusy 中。
func isWindowsBusyErrno(code uintptr) bool {
	return code == 32 || code == 33
}

// SkipCause 把底层打开/读取错误映射为一句中文短因。
// Windows 上优先用 errno 判定，避免系统语言差异；其余情况按英文错误文本匹配，
// 兼容 Go 标准库在不同平台返回的 PathError 文案。
func SkipCause(err error) string {
	if err == nil {
		return SkipCauseReadFail
	}
	if IsFileBusy(err) {
		return SkipCauseBusy
	}
	if errors.Is(err, os.ErrPermission) {
		return SkipCausePermission
	}
	if errors.Is(err, os.ErrNotExist) {
		return SkipCauseNotFound
	}
	return SkipCauseText(err.Error())
}

// SkipCauseText 与 SkipCause 相同，但输入是已经格式化好的错误文本，供只能拿到
// 字符串（例如压缩结果里的 warning）的调用方复用同一套映射规则。
func SkipCauseText(text string) string {
	switch {
	case strings.Contains(text, "The process cannot access the file because another process has locked a portion of the file"),
		strings.Contains(text, "ERROR_SHARING_VIOLATION"),
		strings.Contains(text, "ERROR_LOCK_VIOLATION"):
		return SkipCauseBusy
	case strings.Contains(text, "Access is denied"),
		strings.Contains(text, "ERROR_ACCESS_DENIED"),
		strings.Contains(text, "permission denied"):
		return SkipCausePermission
	case strings.Contains(text, "The system cannot find the file specified"),
		strings.Contains(text, "ERROR_FILE_NOT_FOUND"),
		strings.Contains(text, "no such file or directory"):
		return SkipCauseNotFound
	}
	return SkipCauseReadFail
}

// SimplifySkipText 把一条“跳过文件/目录 <路径>: <底层错误>”或“open <路径>: <底层错误>”
// 形式的文本拆成 (文件名, 中文短因)。不是这类 IO 文本时 ok=false，调用方应保留原文。
func SimplifySkipText(text string) (base, cause string, ok bool) {
	text = strings.TrimSpace(text)
	rest := text
	for _, marker := range []string{"跳过特殊文件 ", "跳过文件 ", "跳过目录 "} {
		if strings.HasPrefix(rest, marker) {
			rest = strings.TrimPrefix(rest, marker)
			break
		}
	}
	// 优先从底层 IO 错误开始处切分（“读取文件 x 失败: open x: ...” 这类前缀
	// 不能当文件名）。找不到时再用第一个冒号切分。
	pathPart, errPart, ok := splitSkipError(rest)
	if !ok {
		return "", "", false
	}
	// “open /abs/x: Access is denied” 形式：pathPart 里带有 "open " 前缀。
	if idx := strings.LastIndexAny(pathPart, `/\`); idx >= 0 {
		base = pathPart[idx+1:]
	} else if strings.HasPrefix(pathPart, "open ") || strings.HasPrefix(pathPart, "read ") {
		base = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(pathPart, "open "), "read "))
	} else {
		base = pathPart
	}
	if strings.Contains(base, " ") {
		// "open C:\x" 这类路径里的空格前缀要在上面已处理；这里只清理残留。
		if idx := strings.LastIndex(base, " "); idx >= 0 {
			base = base[idx+1:]
		}
	}
	cause = SkipCauseText(errPart)
	if cause == SkipCauseReadFail && !IsLikelyIOError(errPart) && !IsLikelyIOError(text) {
		return "", "", false
	}
	if cause == SkipCauseReadFail && errPart == "" && !IsLikelyIOError(text) {
		return "", "", false
	}
	return base, cause, true
}

// splitSkipError 把“路径: 底层错误”拆开；如果有“读取文件…失败: open …”这样的
// 包装前缀，优先从底层 IO 动作处切分，让路径部分始终是纯路径。
func splitSkipError(text string) (pathPart, errPart string, ok bool) {
	for _, action := range []string{"open ", "read ", "write ", "stat ", "lstat ", "close "} {
		if idx := strings.LastIndex(text, ": "+action); idx >= 0 {
			pathPart := strings.TrimSuffix(text[:idx], " 失败")
			pathPart = strings.TrimSuffix(pathPart, "失败")
			return strings.TrimSpace(pathPart), text[idx+2:], true
		}
	}
	for _, marker := range []string{": ", "："} {
		if idx := strings.Index(text, marker); idx >= 0 {
			sepLen := len(marker)
			return text[:idx], text[idx+sepLen:], true
		}
	}
	return "", "", false
}

// WarningText 把一条原始 warning 文本改写为推送前端的短文案：
//
//	[任务ID] 跳过 <文件名>：<中文短因>
//
// 仅当 msg 是“跳过文件/目录 <路径>: <IO 错误>”形式时改写；其他业务警告保留
// 原文并补任务前缀。完整原始错误由调用方写日志，不再出现在通知里。
func WarningText(taskID, msg string) string {
	base, cause, ok := SimplifySkipText(msg)
	if !ok {
		if taskID == "" {
			return msg
		}
		return "[" + taskID + "] " + msg
	}
	if taskID == "" {
		return "跳过 " + base + "：" + cause
	}
	return "[" + taskID + "] 跳过 " + base + "：" + cause
}

// IsLikelyIOError 判断一段错误文本是否来自文件 IO（open/read/stat 等）。
// 仅对这类文本套用“读取失败”兜底，避免把“文件名不是合法的 UTF-8”等业务警告
// 错误地简化成“读取失败”。
func IsLikelyIOError(text string) bool {
	for _, prefix := range []string{"open ", "read ", "write ", "stat ", "lstat ", "close ", "chmod ", "chown "} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	for _, marker := range []string{"Access is denied", "ERROR_ACCESS_DENIED", "permission denied",
		"The process cannot access", "ERROR_SHARING_VIOLATION", "ERROR_LOCK_VIOLATION",
		"The system cannot find the file specified", "ERROR_FILE_NOT_FOUND", "no such file or directory"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}
