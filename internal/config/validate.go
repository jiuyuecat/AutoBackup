package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var taskIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

var keepTimePattern = regexp.MustCompile(`^([0-9]+)[mhd]$`)

// MaxKeepTimeDays 限制保留时间跨度，避免 Nm/Nh/Nd 转成 time.Duration 时
// 溢出，也避免异常配置删除所有历史版本。
const MaxKeepTimeDays = 3650

// 增量任务的块大小上下界。默认值是 1 MiB / 50 MiB；上界防止单块缓冲直接
// 吃光内存，也避免单个数据卷过大导致封卷时长时间占用内存与磁盘。
//
// 数据卷必须至少容纳两个块：封卷阈值是 dblock_size - blocksize，若
// dblock_size <= blocksize 则阈值 <= 0，ShouldSeal 恒真，退化为“每块封一个
// 卷”，海量小文件会耗尽 inode/磁盘。
const (
	MaxIncrementalBlocksize  = 64 << 20 // 64 MiB
	MaxIncrementalDblockSize = 1 << 30  // 1 GiB
)

// ParseKeepTime 把 Nm/Nh/Nd 解析为时间间隔；空值返回 useTime=false。
// 非法格式、非正数与超出 MaxKeepTimeDays 都返回中文错误。
func ParseKeepTime(value string) (time.Duration, bool, error) {
	s := strings.TrimSpace(value)
	if s == "" {
		return 0, false, nil
	}
	m := keepTimePattern.FindStringSubmatch(s)
	if m == nil {
		return 0, false, fmt.Errorf("保留时间 %q 无效：应为 Nm、Nh 或 Nd（如 30d）", value)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n <= 0 {
		return 0, false, fmt.Errorf("保留时间 %q 无效：间隔必须为正整数", value)
	}
	var unit time.Duration
	switch s[len(s)-1] {
	case 'm':
		unit = time.Minute
	case 'h':
		unit = time.Hour
	case 'd':
		unit = 24 * time.Hour
	}
	if n > int64(MaxKeepTimeDays)*int64(24*time.Hour)/int64(unit) {
		return 0, false, fmt.Errorf("保留时间 %q 无效：不能超过 %dd", value, MaxKeepTimeDays)
	}
	return time.Duration(n) * unit, true, nil
}

// ValidateKeepTime 校验保留时间配置；空值视为未配置。
func ValidateKeepTime(value string) error {
	_, _, err := ParseKeepTime(value)
	return err
}

// ParseScheduleDays 解析星期过滤：空或 all 表示每天，否则为 1-7 的逗号列表
// （1=周一，7=周日）。返回升序去重后的星期编号，非法值返回中文错误。
func ParseScheduleDays(days string) ([]int, error) {
	s := strings.TrimSpace(days)
	if s == "" || strings.EqualFold(s, "all") {
		return []int{1, 2, 3, 4, 5, 6, 7}, nil
	}
	seen := make(map[int]bool)
	result := make([]int, 0)
	for _, part := range strings.Split(s, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			return nil, fmt.Errorf("计划星期 %q 无效：存在空项", days)
		}
		n, err := strconv.Atoi(item)
		if err != nil || n < 1 || n > 7 {
			return nil, fmt.Errorf("计划星期 %q 无效：必须是 all 或 1-7 的逗号分隔列表（1=周一，7=周日）", days)
		}
		if !seen[n] {
			seen[n] = true
			result = append(result, n)
		}
	}
	sort.Ints(result)
	return result, nil
}

// ValidateScheduleDays 校验星期过滤配置；空值或 all 表示每天。
func ValidateScheduleDays(days string) error {
	_, err := ParseScheduleDays(days)
	return err
}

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
	if t.Blocksize > MaxIncrementalBlocksize {
		return newValidationError("blocksize", "块大小 %d 字节无效：不能超过 %d 字节（64 MiB）",
			t.Blocksize, MaxIncrementalBlocksize)
	}
	if t.DblockSize <= 0 {
		return newValidationError("dblock_size", "数据卷大小 %d 无效：必须大于 0", t.DblockSize)
	}
	if t.DblockSize > MaxIncrementalDblockSize {
		return newValidationError("dblock_size", "数据卷大小 %d 字节无效：不能超过 %d 字节（1 GiB）",
			t.DblockSize, MaxIncrementalDblockSize)
	}
	// 仅增量任务使用块/卷大小：数据卷至少要容纳两个块，否则封卷阈值
	// dblock_size-blocksize <= 0 恒真，每个块都会封成一个卷。
	if t.Type == TaskTypeIncremental && t.DblockSize < 2*t.Blocksize {
		return newValidationError("dblock_size",
			"数据卷大小 %d 字节无效：必须至少是块大小 %d 字节的 2 倍", t.DblockSize, t.Blocksize)
	}
	if strings.TrimSpace(t.Schedule) == "" {
		return newValidationError("schedule", "调度计划不能为空")
	}
	if err := ValidateScheduleDays(t.ScheduleDays); err != nil {
		return newValidationError("schedule_days", "%v", err)
	}
	if err := ValidateKeepTime(t.KeepTime); err != nil {
		return newValidationError("keep_time", "%v", err)
	}
	if t.KeepCount < 0 {
		return newValidationError("keep_count", "保留份数 %d 无效：不能为负数", t.KeepCount)
	}
	if t.KeepVersions < 0 {
		return newValidationError("keep_versions", "保留版本数 %d 无效：不能为负数", t.KeepVersions)
	}
	return nil
}
