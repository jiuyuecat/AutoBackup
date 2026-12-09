package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

var taskIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// ValidateTask 对任务做基础字段校验。路径是否为合法绝对路径按当前平台
// 的 filepath 规则判断；正则表达式与路径重叠等上层规则不在此检查。
func ValidateTask(t Task) error {
	if !taskIDPattern.MatchString(t.ID) {
		return fmt.Errorf("任务 ID %q 无效：只能包含字母、数字、下划线、点和短横线，长度 1-64", t.ID)
	}
	if strings.TrimSpace(t.Name) == "" {
		return errors.New("任务名称不能为空")
	}
	switch t.Type {
	case TaskTypeFull, TaskTypeIncremental:
	default:
		return fmt.Errorf("任务类型 %q 无效：必须是 full 或 incremental", t.Type)
	}
	if strings.TrimSpace(t.SourcePath) == "" {
		return errors.New("源路径不能为空")
	}
	if !filepath.IsAbs(t.SourcePath) {
		return fmt.Errorf("源路径 %q 必须是绝对路径", t.SourcePath)
	}
	if strings.TrimSpace(t.TargetPath) == "" {
		return errors.New("目标路径不能为空")
	}
	if !filepath.IsAbs(t.TargetPath) {
		return fmt.Errorf("目标路径 %q 必须是绝对路径", t.TargetPath)
	}
	if strings.TrimSpace(t.Schedule) == "" {
		return errors.New("调度计划不能为空")
	}
	if t.Depth < 0 {
		return fmt.Errorf("目录深度 %d 无效：不能为负数", t.Depth)
	}
	if t.CompressionLevel < 1 || t.CompressionLevel > 9 {
		return fmt.Errorf("压缩级别 %d 无效：必须在 1-9 之间", t.CompressionLevel)
	}
	if t.Blocksize <= 0 {
		return fmt.Errorf("块大小 %d 无效：必须大于 0", t.Blocksize)
	}
	if t.DblockSize <= 0 {
		return fmt.Errorf("数据卷大小 %d 无效：必须大于 0", t.DblockSize)
	}
	if t.KeepCount < 0 {
		return fmt.Errorf("保留份数 %d 无效：不能为负数", t.KeepCount)
	}
	if t.KeepVersions < 0 {
		return fmt.Errorf("保留版本数 %d 无效：不能为负数", t.KeepVersions)
	}
	for i, f := range t.Filters {
		switch f.Kind {
		case FilterKindInclude, FilterKindExclude, FilterKindExcludeDir:
		default:
			return fmt.Errorf("第 %d 个过滤器类型 %q 无效：必须是 include、exclude 或 exclude_dir", i+1, f.Kind)
		}
	}
	return nil
}
