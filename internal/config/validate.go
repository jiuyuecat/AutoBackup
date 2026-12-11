package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

var taskIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// ValidationError 是任务字段校验失败。Field 使用与 Web API 一致的字段名，
// 上层可按向导步骤映射后原样返回 Msg。
type ValidationError struct {
	Field string
	Msg   string
}

func (e *ValidationError) Error() string { return e.Msg }

func newValidationError(field, format string, args ...any) *ValidationError {
	return &ValidationError{Field: field, Msg: fmt.Sprintf(format, args...)}
}

// ValidateTask 对任务做基础字段校验，返回带字段名的结构化错误。路径是否为
// 合法绝对路径按当前平台的 filepath 规则判断；正则表达式与路径重叠等上层
// 规则不在此检查。
func ValidateTask(t Task) error {
	if !taskIDPattern.MatchString(t.ID) {
		return newValidationError("id", "任务 ID %q 无效：只能包含字母、数字、下划线、点和短横线，长度 1-64", t.ID)
	}
	if strings.TrimSpace(t.Name) == "" {
		return newValidationError("name", "任务名称不能为空")
	}
	switch t.Type {
	case TaskTypeFull, TaskTypeIncremental:
	default:
		return newValidationError("type", "任务类型 %q 无效：必须是 full 或 incremental", t.Type)
	}
	if strings.TrimSpace(t.SourcePath) == "" {
		return newValidationError("source_path", "源目录不能为空")
	}
	if !filepath.IsAbs(t.SourcePath) {
		return newValidationError("source_path", "源目录 %q 必须是绝对路径", t.SourcePath)
	}
	if t.Depth < 0 {
		return newValidationError("depth", "目录深度 %d 无效：不能为负数", t.Depth)
	}
	for i, f := range t.Filters {
		switch f.Kind {
		case FilterKindInclude, FilterKindExclude, FilterKindExcludeDir:
		default:
			return newValidationError("filters", "第 %d 个过滤器类型 %q 无效：必须是 include、exclude 或 exclude_dir", i+1, f.Kind)
		}
		if _, err := regexp.Compile(f.Pattern); err != nil {
			return newValidationError("filters", "第 %d 个过滤器正则 %q 无效: %v", i+1, f.Pattern, err)
		}
	}
	if strings.TrimSpace(t.TargetPath) == "" {
		return newValidationError("target_path", "目标目录不能为空")
	}
	if !filepath.IsAbs(t.TargetPath) {
		return newValidationError("target_path", "目标目录 %q 必须是绝对路径", t.TargetPath)
	}
	if t.CompressionLevel < 1 || t.CompressionLevel > 9 {
		return newValidationError("compression_level", "压缩级别 %d 无效：必须在 1-9 之间", t.CompressionLevel)
	}
	if t.Blocksize <= 0 {
		return newValidationError("blocksize", "块大小 %d 无效：必须大于 0", t.Blocksize)
	}
	if t.DblockSize <= 0 {
		return newValidationError("dblock_size", "数据卷大小 %d 无效：必须大于 0", t.DblockSize)
	}
	if strings.TrimSpace(t.Schedule) == "" {
		return newValidationError("schedule", "调度计划不能为空")
	}
	if t.KeepCount < 0 {
		return newValidationError("keep_count", "保留份数 %d 无效：不能为负数", t.KeepCount)
	}
	if t.KeepVersions < 0 {
		return newValidationError("keep_versions", "保留版本数 %d 无效：不能为负数", t.KeepVersions)
	}
	return nil
}
