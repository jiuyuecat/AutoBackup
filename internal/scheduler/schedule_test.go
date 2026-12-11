package scheduler

import (
	"testing"
	"time"
)

func at(y int, m time.Month, d, hour, minute int) time.Time {
	return time.Date(y, m, d, hour, minute, 0, 0, time.Local)
}

func TestNextRunFixed(t *testing.T) {
	// 2026-12-08 是星期二。
	tests := []struct {
		name     string
		schedule string
		days     string
		from     time.Time
		want     time.Time
	}{
		{
			name:     "当天未到",
			schedule: "12:00",
			days:     "all",
			from:     at(2026, 12, 8, 10, 0),
			want:     at(2026, 12, 8, 12, 0),
		},
		{
			name:     "当天已过",
			schedule: "12:00",
			days:     "all",
			from:     at(2026, 12, 8, 13, 0),
			want:     at(2026, 12, 9, 12, 0),
		},
		{
			name:     "恰好等于计划时间取下一次",
			schedule: "12:00",
			days:     "all",
			from:     at(2026, 12, 8, 12, 0),
			want:     at(2026, 12, 9, 12, 0),
		},
		{
			name:     "跨天午夜",
			schedule: "00:00",
			days:     "",
			from:     at(2026, 12, 8, 23, 30),
			want:     at(2026, 12, 9, 0, 0),
		},
		{
			name:     "星期一只允许周一",
			schedule: "12:00",
			days:     "1",
			from:     at(2026, 12, 8, 13, 0),
			want:     at(2026, 12, 14, 12, 0),
		},
		{
			name:     "周三",
			schedule: "12:00",
			days:     "3",
			from:     at(2026, 12, 8, 13, 0),
			want:     at(2026, 12, 9, 12, 0),
		},
		{
			name:     "周五",
			schedule: "12:00",
			days:     "5",
			from:     at(2026, 12, 8, 13, 0),
			want:     at(2026, 12, 11, 12, 0),
		},
		{
			name:     "7 表示周日",
			schedule: "12:00",
			days:     "7",
			from:     at(2026, 12, 8, 13, 0),
			want:     at(2026, 12, 13, 12, 0),
		},
		{
			name:     "周末组合",
			schedule: "12:00",
			days:     "6,7",
			from:     at(2026, 12, 11, 13, 0),
			want:     at(2026, 12, 12, 12, 0),
		},
		{
			name:     "星期允许空格和重复",
			schedule: "12:00",
			days:     " 1, 3 ,3,5 ",
			from:     at(2026, 12, 8, 13, 0),
			want:     at(2026, 12, 9, 12, 0),
		},
		{
			name:     "当天星期允许且未到点",
			schedule: "12:00",
			days:     "2",
			from:     at(2026, 12, 8, 10, 0),
			want:     at(2026, 12, 8, 12, 0),
		},
		{
			name:     "23:59 合法",
			schedule: "23:59",
			days:     "all",
			from:     at(2026, 12, 8, 10, 0),
			want:     at(2026, 12, 8, 23, 59),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NextRun(tt.schedule, tt.days, tt.from, time.Time{})
			if err != nil {
				t.Fatalf("NextRun 返回错误: %v", err)
			}
			if !got.Equal(tt.want) {
				t.Fatalf("NextRun = %v, 期望 %v", got, tt.want)
			}
			if got.Location() != time.Local {
				t.Fatalf("NextRun 时区 = %v, 期望本地时区", got.Location())
			}
		})
	}
}

func TestNextRunInvalid(t *testing.T) {
	from := at(2026, 12, 8, 10, 0)

	badSchedules := []string{
		"", "24:00", "12:60", "1:00", "12:0", "12:0a", "1200", "12:00:00",
		"10m30s", "0m", "0h", "0d", "-1h", "+1h", "1.5h", "1x", "m", "1D", "abc",
	}
	for _, schedule := range badSchedules {
		if _, err := NextRun(schedule, "all", from, time.Time{}); err == nil {
			t.Errorf("计划 %q 期望报错，实际成功", schedule)
		}
	}

	badDays := []string{"0", "8", "-1", "a", "1,,2", "1,8", "all,1", "1 2", "星期一"}
	for _, days := range badDays {
		if _, err := NextRun("12:00", days, from, time.Time{}); err == nil {
			t.Errorf("星期 %q 期望报错，实际成功", days)
		}
	}
}

func TestNextRunInterval(t *testing.T) {
	from := at(2026, 12, 8, 10, 0)

	tests := []struct {
		name     string
		schedule string
		lastRun  time.Time
		want     time.Time
	}{
		{
			name:     "分钟计划 lastRun 为零立即运行",
			schedule: "30m",
			lastRun:  time.Time{},
			want:     from,
		},
		{
			name:     "分钟计划从 lastRun 起算",
			schedule: "30m",
			lastRun:  from.Add(-10 * time.Minute),
			want:     from.Add(20 * time.Minute),
		},
		{
			name:     "分钟计划间隔已过立即运行",
			schedule: "30m",
			lastRun:  from.Add(-2 * time.Hour),
			want:     from,
		},
		{
			name:     "小时计划恰好到点视为已过",
			schedule: "2h",
			lastRun:  from.Add(-2 * time.Hour),
			want:     from,
		},
		{
			name:     "小时计划未到点",
			schedule: "2h",
			lastRun:  from.Add(-90 * time.Minute),
			want:     from.Add(30 * time.Minute),
		},
		{
			name:     "天计划",
			schedule: "1d",
			lastRun:  from.Add(-12 * time.Hour),
			want:     from.Add(12 * time.Hour),
		},
		{
			name:     "天计划 lastRun 为零立即运行",
			schedule: "1d",
			lastRun:  time.Time{},
			want:     from,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NextRun(tt.schedule, "all", from, tt.lastRun)
			if err != nil {
				t.Fatalf("NextRun 返回错误: %v", err)
			}
			if !got.Equal(tt.want) {
				t.Fatalf("NextRun = %v, 期望 %v", got, tt.want)
			}
		})
	}
}

func TestNextRunFixedMultipleTimes(t *testing.T) {
	tests := []struct {
		name     string
		schedule string
		days     string
		from     time.Time
		want     time.Time
	}{
		{
			name:     "当天两点之前取第一点",
			schedule: "08:00,20:00",
			days:     "all",
			from:     at(2026, 12, 8, 7, 0),
			want:     at(2026, 12, 8, 8, 0),
		},
		{
			name:     "当天两点之间取第二点",
			schedule: "08:00,20:00",
			days:     "all",
			from:     at(2026, 12, 8, 12, 0),
			want:     at(2026, 12, 8, 20, 0),
		},
		{
			name:     "当天两点都已过取次日第一点",
			schedule: "08:00,20:00",
			days:     "all",
			from:     at(2026, 12, 8, 21, 0),
			want:     at(2026, 12, 9, 8, 0),
		},
		{
			name:     "恰好等于第一点取第二点",
			schedule: "08:00,20:00",
			days:     "all",
			from:     at(2026, 12, 8, 8, 0),
			want:     at(2026, 12, 8, 20, 0),
		},
		{
			name:     "跨午夜取次日零点",
			schedule: "00:00,20:00",
			days:     "",
			from:     at(2026, 12, 8, 23, 30),
			want:     at(2026, 12, 9, 0, 0),
		},
		{
			name:     "星期过滤跨到下一个允许日",
			schedule: "08:00,20:00",
			days:     "3",
			from:     at(2026, 12, 8, 12, 0),
			want:     at(2026, 12, 9, 8, 0),
		},
		{
			name:     "星期过滤当天第二点仍允许",
			schedule: "08:00,20:00",
			days:     "2",
			from:     at(2026, 12, 8, 8, 30),
			want:     at(2026, 12, 8, 20, 0),
		},
		{
			name:     "乱序输入仍按时间先后",
			schedule: "20:00,08:00",
			days:     "all",
			from:     at(2026, 12, 8, 12, 0),
			want:     at(2026, 12, 8, 20, 0),
		},
		{
			name:     "重复时刻去重",
			schedule: "08:00,08:00,20:00",
			days:     "all",
			from:     at(2026, 12, 8, 12, 0),
			want:     at(2026, 12, 8, 20, 0),
		},
		{
			name:     "列表允许空格",
			schedule: " 08:00 , 20:00 ",
			days:     "all",
			from:     at(2026, 12, 8, 7, 30),
			want:     at(2026, 12, 8, 8, 0),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NextRun(tt.schedule, tt.days, tt.from, time.Time{})
			if err != nil {
				t.Fatalf("NextRun 返回错误: %v", err)
			}
			if !got.Equal(tt.want) {
				t.Fatalf("NextRun = %v, 期望 %v", got, tt.want)
			}
		})
	}
}

func TestNextRunInvalidMultipleTimes(t *testing.T) {
	from := at(2026, 12, 8, 10, 0)
	badSchedules := []string{
		"30m,08:00", "08:00,30m", "08:00,20:00,1h",
		"08:00,", ",08:00", "08:00,,20:00", ",",
		"08:60,20:00", "8:00,20:00", "08:0,20:00", "24:00,08:00",
	}
	for _, schedule := range badSchedules {
		if _, err := NextRun(schedule, "all", from, time.Time{}); err == nil {
			t.Errorf("计划 %q 期望报错，实际成功", schedule)
		}
	}
}

func TestNormalizeSchedule(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "08:00", want: "08:00"},
		{in: "08:00,20:00", want: "08:00,20:00"},
		{in: "20:00,08:00", want: "08:00,20:00"},
		{in: " 08:00 , 20:00 , 08:00 ", want: "08:00,20:00"},
		{in: "30m", want: "30m"},
		{in: " 2h ", want: "2h"},
	}
	for _, tt := range tests {
		got, err := NormalizeSchedule(tt.in)
		if err != nil {
			t.Fatalf("NormalizeSchedule(%q) 返回错误: %v", tt.in, err)
		}
		if got != tt.want {
			t.Fatalf("NormalizeSchedule(%q) = %q, 期望 %q", tt.in, got, tt.want)
		}
	}
	for _, in := range []string{"", "08:00,", "30m,08:00", "08:00,,20:00"} {
		if _, err := NormalizeSchedule(in); err == nil {
			t.Errorf("NormalizeSchedule(%q) 期望报错，实际成功", in)
		}
	}
}

func TestParseDaysDedup(t *testing.T) {
	allowed, err := parseDays("1,1,1")
	if err != nil {
		t.Fatalf("parseDays 返回错误: %v", err)
	}
	count := 0
	for _, ok := range allowed {
		if ok {
			count++
		}
	}
	if count != 1 || !allowed[time.Monday] {
		t.Fatalf("parseDays 去重结果错误: %v", allowed)
	}
}
