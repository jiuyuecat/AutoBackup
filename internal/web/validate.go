package web

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/fsutil"
	"autobackup/internal/scheduler"
)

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
	// 目标在源内会导致备份产物被再次扫描；源在目标内同样不允许。
	// 路径关系与符号链接解析统一由 fsutil 处理，避免 Web 与两个引擎各写一套。
	if err := fsutil.CheckSourceTargetOverlap(t.SourcePath, t.TargetPath); err != nil {
		switch {
		case errors.Is(err, fsutil.ErrSameSourceTarget):
			return fail("target_path", 3, "目标目录不能与源目录相同")
		case errors.Is(err, fsutil.ErrTargetInsideSource):
			return fail("target_path", 3, "目标目录 %q 不能位于源目录 %q 之内", t.TargetPath, t.SourcePath)
		case errors.Is(err, fsutil.ErrSourceInsideTarget):
			return fail("source_path", 2, "源目录 %q 不能位于目标目录 %q 之内", t.SourcePath, t.TargetPath)
		default:
			return fail("target_path", 3, "校验源目录与目标目录失败: %v", err)
		}
	}

	if _, err := scheduler.NormalizeSchedule(t.Schedule); err != nil {
		return fail("schedule", 4, "调度计划 %q 无效: %v", t.Schedule, err)
	}
	if err := config.ValidateScheduleDays(t.ScheduleDays); err != nil {
		return fail("schedule_days", 4, "%v", err)
	}
	// keep_time 的格式与上限校验已统一在 config.ValidateTask 中完成，Web 层
	// 不再单独实现，避免两处规则漂移。
	return nil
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
