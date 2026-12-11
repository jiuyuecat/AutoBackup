package scheduler

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"autobackup/internal/config"
)

// scheduleKind 区分固定时刻计划与间隔计划。
type scheduleKind int

const (
	scheduleFixed scheduleKind = iota
	scheduleInterval
)

// fixedTime 是固定计划中的一个时刻。
type fixedTime struct {
	hour   int
	minute int
}

// scheduleSpec 是解析后的计划。times 仅对固定计划有效，已按时刻升序去重。
type scheduleSpec struct {
	kind     scheduleKind
	times    []fixedTime
	interval time.Duration
}

// NextRun 计算 from 之后的下一次运行时间（固定时间使用本地时区）。
//
//   - HH:MM 或 HH:MM,HH:MM,...：每天固定时间，严格晚于 from；days 限定星期
//     （1=周一，7=周日）。多个时刻取所有候选中最早的一个。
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
	// times 已按升序排列，逐日、逐时刻扫描即可取到最早的候选。
	for offset := 0; offset < 8; offset++ {
		day := base.AddDate(0, 0, offset)
		for _, t := range spec.times {
			candidate := time.Date(day.Year(), day.Month(), day.Day(),
				t.hour, t.minute, 0, 0, time.Local)
			if !candidate.After(base) {
				continue
			}
			if allowed[candidate.Weekday()] {
				return candidate, nil
			}
		}
	}
	return time.Time{}, errors.New("无法计算下一次运行时间")
}

// parseSchedule 解析 "HH:MM"、"HH:MM,HH:MM,..." 或 "Nm"/"Nh"/"Nd"。
// 逗号串只接受固定时间，不能与间隔写法混写；空项与非法时刻直接报错，
// 重复时刻去重后按升序保存。
func parseSchedule(schedule string) (scheduleSpec, error) {
	s := strings.TrimSpace(schedule)
	if s == "" {
		return scheduleSpec{}, errors.New("计划不能为空")
	}

	if strings.Contains(s, ",") {
		times, err := parseFixedTimes(s)
		if err != nil {
			return scheduleSpec{}, err
		}
		return scheduleSpec{kind: scheduleFixed, times: times}, nil
	}

	if t, ok := parseFixedTime(s); ok {
		return scheduleSpec{kind: scheduleFixed, times: []fixedTime{t}}, nil
	}

	base, ok := intervalUnit(s[len(s)-1])
	if !ok {
		return scheduleSpec{}, fmt.Errorf("无效的计划格式 %q：应为 HH:MM、HH:MM,HH:MM,...、Nm、Nh 或 Nd", schedule)
	}
	number := s[:len(s)-1]
	if !allDigits(number) {
		return scheduleSpec{}, fmt.Errorf("无效的计划格式 %q：应为 HH:MM、HH:MM,HH:MM,...、Nm、Nh 或 Nd", schedule)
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

// parseFixedTimes 解析逗号分隔的固定时间列表，返回升序去重后的结果。
func parseFixedTimes(s string) ([]fixedTime, error) {
	parts := strings.Split(s, ",")
	times := make([]fixedTime, 0, len(parts))
	seen := make(map[fixedTime]bool, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			return nil, fmt.Errorf("无效的计划 %q：固定时间列表中存在空项", s)
		}
		t, ok := parseFixedTime(item)
		if !ok {
			return nil, fmt.Errorf("无效的计划 %q：时间 %q 无效，应为 HH:MM（00:00-23:59），且不能与间隔写法混写", s, item)
		}
		if !seen[t] {
			seen[t] = true
			times = append(times, t)
		}
	}
	if len(times) == 0 {
		return nil, fmt.Errorf("无效的计划 %q：至少需要一个固定时间", s)
	}
	sort.Slice(times, func(i, j int) bool {
		if times[i].hour != times[j].hour {
			return times[i].hour < times[j].hour
		}
		return times[i].minute < times[j].minute
	})
	return times, nil
}

// parseFixedTime 严格解析 HH:MM；超出范围或不足两位都视为非法。
func parseFixedTime(s string) (fixedTime, bool) {
	if len(s) != 5 || s[2] != ':' || !allDigits(s[:2]) || !allDigits(s[3:]) {
		return fixedTime{}, false
	}
	hour, _ := strconv.Atoi(s[:2])
	minute, _ := strconv.Atoi(s[3:])
	if hour > 23 || minute > 59 {
		return fixedTime{}, false
	}
	return fixedTime{hour: hour, minute: minute}, true
}

// NormalizeSchedule 把计划规范化：固定时间按升序去重后以逗号连接（不带空格），
// 间隔写法返回去空白后的原值。非法计划返回中文错误。
func NormalizeSchedule(schedule string) (string, error) {
	spec, err := parseSchedule(schedule)
	if err != nil {
		return "", err
	}
	if spec.kind == scheduleInterval {
		return strings.TrimSpace(schedule), nil
	}
	parts := make([]string, 0, len(spec.times))
	for _, t := range spec.times {
		parts = append(parts, fmt.Sprintf("%02d:%02d", t.hour, t.minute))
	}
	return strings.Join(parts, ","), nil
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
	// 星期规则与上限校验统一由 config 提供；调度器只把编号映射到 Weekday。
	values, err := config.ParseScheduleDays(days)
	if err != nil {
		return allowed, err
	}
	for _, n := range values {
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
