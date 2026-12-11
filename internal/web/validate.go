package web

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/scheduler"
)

var keepTimePattern = regexp.MustCompile(`^([0-9]+)[mhd]$`)

// validationError 是任务字段校验失败，Field/Step 对应前端向导的字段与步骤。
type validationError struct {
	Field string
	Step  int
	Msg   string
}

func (e *validationError) Error() string { return e.Msg }

type validationErrorBody struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
	Field string `json:"field"`
	Step  int    `json:"step"`
}

func writeValidationError(w http.ResponseWriter, r *http.Request, e *validationError) {
	writeJSON(w, r, http.StatusBadRequest, validationErrorBody{
		OK:    false,
		Error: e.Msg,
		Field: e.Field,
		Step:  e.Step,
	})
}

// validationStepForField 把 config.ValidateTask 的字段名映射到向导步骤：
// 1 General、2 Source Data、3 Destination、4 Schedule、5 Options。
func validationStepForField(field string) int {
	switch field {
	case "id", "name", "type":
		return 1
	case "source_path", "depth", "filters":
		return 2
	case "target_path", "compression_level", "blocksize", "dblock_size":
		return 3
	case "schedule", "schedule_days":
		return 4
	case "keep_count", "keep_versions", "keep_time":
		return 5
	default:
		return 1
	}
}

func validationErrorFromConfig(err error) *validationError {
	var fieldErr *config.ValidationError
	if errors.As(err, &fieldErr) {
		return &validationError{
			Field: fieldErr.Field,
			Step:  validationStepForField(fieldErr.Field),
			Msg:   fieldErr.Msg,
		}
	}
	return &validationError{Step: 1, Msg: err.Error()}
}

// validateTaskInput 以 config.ValidateTask 为唯一字段规则来源，Web 层只补
// 目标目录存在性/路径重叠、调度格式与 retain time 等向导级规则。
func validateTaskInput(t config.Task) *validationError {
	if err := config.ValidateTask(t); err != nil {
		return validationErrorFromConfig(err)
	}

	fail := func(field string, step int, format string, args ...any) *validationError {
		return &validationError{Field: field, Step: step, Msg: fmt.Sprintf(format, args...)}
	}

	// 目标目录允许尚不存在（与参考实现一致，备份时自动创建）；已存在但不是
	// 目录时提前报错，避免任务运行到一半才失败。
	if info, err := os.Stat(t.TargetPath); err == nil && !info.IsDir() {
		return fail("target_path", 3, "目标路径 %q 已存在但不是目录", t.TargetPath)
	}
	if samePath(t.SourcePath, t.TargetPath) {
		return fail("target_path", 3, "目标目录不能与源目录相同")
	}
	// 目标在源内会导致备份产物被再次扫描；源在目标内同样不允许。
	if within(t.SourcePath, t.TargetPath) {
		return fail("target_path", 3, "目标目录 %q 不能位于源目录 %q 之内", t.TargetPath, t.SourcePath)
	}
	if within(t.TargetPath, t.SourcePath) {
		return fail("source_path", 2, "源目录 %q 不能位于目标目录 %q 之内", t.SourcePath, t.TargetPath)
	}

	if _, err := scheduler.NextRun(t.Schedule, "all", time.Now(), time.Time{}); err != nil {
		return fail("schedule", 4, "调度计划 %q 无效: %v", t.Schedule, err)
	}
	if err := validateScheduleDays(t.ScheduleDays); err != nil {
		return fail("schedule_days", 4, "%v", err)
	}

	if t.Type == config.TaskTypeIncremental {
		if err := validateKeepTime(t.KeepTime); err != nil {
			return fail("keep_time", 5, "%v", err)
		}
	}
	return nil
}

// validateScheduleDays 校验星期过滤：空或 all 表示每天，否则为 1-7 的逗号列表。
func validateScheduleDays(days string) error {
	s := strings.TrimSpace(days)
	if s == "" || strings.EqualFold(s, "all") {
		return nil
	}
	for _, part := range strings.Split(s, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			return fmt.Errorf("计划星期 %q 无效：存在空项", days)
		}
		n, err := strconv.Atoi(item)
		if err != nil || n < 1 || n > 7 {
			return fmt.Errorf("计划星期 %q 无效：必须是 all 或 1-7 的逗号分隔列表（1=周一，7=周日）", days)
		}
	}
	return nil
}

// validateKeepTime 校验保留时间：空或正整数的 Nm/Nh/Nd。
func validateKeepTime(value string) error {
	s := strings.TrimSpace(value)
	if s == "" {
		return nil
	}
	m := keepTimePattern.FindStringSubmatch(s)
	if m == nil {
		return fmt.Errorf("保留时间 %q 无效：应为 Nm、Nh 或 Nd（如 30d）", value)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n <= 0 {
		return fmt.Errorf("保留时间 %q 无效：间隔必须为正整数", value)
	}
	return nil
}

// samePath 判断两个路径是否指向同一位置；filepath.Rel 在 Windows 下按平台
// 规则忽略大小写。
func samePath(a, b string) bool {
	rel, err := filepath.Rel(a, b)
	return err == nil && rel == "."
}

// within 判断 child 是否位于 parent 之内或与 parent 相同。路径比较交给
// filepath.Rel，Windows 下按平台规则忽略大小写；不同卷返回 false。
func within(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// normalizeTimestamp 把空值替换为 now，其余值规范化为 UTC RFC3339。
func normalizeTimestamp(value string, now time.Time) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return now.UTC().Format(time.RFC3339), nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return "", err
	}
	return t.UTC().Format(time.RFC3339), nil
}
