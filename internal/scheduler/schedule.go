package scheduler

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// scheduleKind 区分固定时刻计划与间隔计划。
type scheduleKind int

const (
	scheduleFixed scheduleKind = iota
	scheduleInterval
)

// scheduleSpec 是解析后的计划。
type scheduleSpec struct {
	kind     scheduleKind
	hour     int
	minute   int
	interval time.Duration
}

// NextRun 计算 from 之后的下一次运行时间（固定时间使用本地时区）。
//
//   - HH:MM：每天固定时间，严格晚于 from；days 限定星期（1=周一，7=周日）。
//   - Nm/Nh/Nd：从 lastRun 起算的间隔；lastRun 为零值或间隔已过时返回 from。
//
// 无法识别的格式返回中文错误，不做猜测。
func NextRun(schedule, days string, from, lastRun time.Time) (time.Time, error) {
	spec, err := parseSchedule(schedule)
	if err != nil {
		return time.Time{}, err
	}
	if spec.kind == scheduleInterval {
		if lastRun.IsZero() {
			return from, nil
		}
		next := lastRun.Add(spec.interval)
		if !next.After(from) {
			return from, nil
		}
		return next, nil
	}

	allowed, err := parseDays(days)
	if err != nil {
		return time.Time{}, err
	}

	base := from.In(time.Local)
	// 一周 7 天，最多从今天起找 8 天即可覆盖“今天已过 + 下一个允许的星期”。
	for offset := 0; offset < 8; offset++ {
		day := base.AddDate(0, 0, offset)
		candidate := time.Date(day.Year(), day.Month(), day.Day(),
			spec.hour, spec.minute, 0, 0, time.Local)
		if !candidate.After(base) {
			continue
		}
		if allowed[candidate.Weekday()] {
			return candidate, nil
		}
	}
	return time.Time{}, errors.New("无法计算下一次运行时间")
}

// parseSchedule 解析 "HH:MM" 或 "Nm"/"Nh"/"Nd"。
func parseSchedule(schedule string) (scheduleSpec, error) {
	s := strings.TrimSpace(schedule)
	if s == "" {
		return scheduleSpec{}, errors.New("计划不能为空")
	}

	if len(s) == 5 && s[2] == ':' && allDigits(s[:2]) && allDigits(s[3:]) {
		hour, _ := strconv.Atoi(s[:2])
		minute, _ := strconv.Atoi(s[3:])
		if hour > 23 || minute > 59 {
			return scheduleSpec{}, fmt.Errorf("计划时间 %q 超出范围：小时 00-23，分钟 00-59", schedule)
		}
		return scheduleSpec{kind: scheduleFixed, hour: hour, minute: minute}, nil
	}

	base, ok := intervalUnit(s[len(s)-1])
	if !ok {
		return scheduleSpec{}, fmt.Errorf("无效的计划格式 %q：应为 HH:MM、Nm、Nh 或 Nd", schedule)
	}
	number := s[:len(s)-1]
	if !allDigits(number) {
		return scheduleSpec{}, fmt.Errorf("无效的计划格式 %q：应为 HH:MM、Nm、Nh 或 Nd", schedule)
	}
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil || n <= 0 {
		return scheduleSpec{}, fmt.Errorf("计划间隔 %q 必须为正整数", schedule)
	}
	if n > (1<<63-1)/int64(base) {
		return scheduleSpec{}, fmt.Errorf("计划间隔 %q 过大", schedule)
	}
	return scheduleSpec{kind: scheduleInterval, interval: time.Duration(n) * base}, nil
}

// intervalUnit 返回间隔单位；不支持的字符返回 false。
func intervalUnit(c byte) (time.Duration, bool) {
	switch c {
	case 'm':
		return time.Minute, true
	case 'h':
		return time.Hour, true
	case 'd':
		return 24 * time.Hour, true
	default:
		return 0, false
	}
}

// parseDays 解析 schedule_days：空或 all 表示每天，否则为 1-7 的逗号分隔列表。
// 返回按下标（time.Weekday）索引的允许集合。
func parseDays(days string) ([7]bool, error) {
	var allowed [7]bool
	s := strings.TrimSpace(days)
	if s == "" || strings.EqualFold(s, "all") {
		for i := range allowed {
			allowed[i] = true
		}
		return allowed, nil
	}

	for _, part := range strings.Split(s, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			return allowed, fmt.Errorf("无效的计划星期 %q：存在空项", days)
		}
		n, err := strconv.Atoi(item)
		if err != nil || n < 1 || n > 7 {
			return allowed, fmt.Errorf("无效的计划星期 %q：必须是 1-7（1=周一，7=周日）", days)
		}
		// 1=周一 … 6=周六，7=周日；time.Weekday 中周日为 0。
		allowed[time.Weekday(n%7)] = true
	}
	return allowed, nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
