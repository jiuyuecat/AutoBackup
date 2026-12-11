package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateTask(t *testing.T) {
	base := newTestTask(t, "valid-task")

	tests := []struct {
		name         string
		mutate       func(*Task)
		wantErr      bool
		wantContains string
	}{
		{name: "合法全量任务", mutate: func(*Task) {}},
		{name: "合法增量任务", mutate: func(task *Task) { task.Type = TaskTypeIncremental }},
		{
			name: "合法边界值",
			mutate: func(task *Task) {
				task.ID = strings.Repeat("a", 64)
				task.Depth = 0
				task.CompressionLevel = 9
				task.KeepCount = 0
				task.KeepVersions = 0
				task.Blocksize = 1
				task.DblockSize = 1
			},
		},
		{name: "ID 为空", mutate: func(task *Task) { task.ID = "" }, wantErr: true, wantContains: "任务 ID"},
		{name: "ID 含非法字符", mutate: func(task *Task) { task.ID = "bad id!" }, wantErr: true, wantContains: "任务 ID"},
		{name: "ID 超长", mutate: func(task *Task) { task.ID = strings.Repeat("a", 65) }, wantErr: true, wantContains: "任务 ID"},
		{name: "名称为空", mutate: func(task *Task) { task.Name = "" }, wantErr: true, wantContains: "任务名称"},
		{name: "名称仅空白", mutate: func(task *Task) { task.Name = "   " }, wantErr: true, wantContains: "任务名称"},
		{name: "类型为空", mutate: func(task *Task) { task.Type = "" }, wantErr: true, wantContains: "任务类型"},
		{name: "类型非法", mutate: func(task *Task) { task.Type = "mirror" }, wantErr: true, wantContains: "任务类型"},
		{name: "源路径为空", mutate: func(task *Task) { task.SourcePath = "" }, wantErr: true, wantContains: "源目录"},
		{
			name:         "源路径为相对路径",
			mutate:       func(task *Task) { task.SourcePath = filepath.Join("relative", "source") },
			wantErr:      true,
			wantContains: "绝对路径",
		},
		{name: "目标路径为空", mutate: func(task *Task) { task.TargetPath = "" }, wantErr: true, wantContains: "目标目录"},
		{
			name:         "目标路径为相对路径",
			mutate:       func(task *Task) { task.TargetPath = filepath.Join("relative", "target") },
			wantErr:      true,
			wantContains: "绝对路径",
		},
		{name: "调度计划为空", mutate: func(task *Task) { task.Schedule = "" }, wantErr: true, wantContains: "调度计划"},
		{name: "调度计划仅空白", mutate: func(task *Task) { task.Schedule = "  " }, wantErr: true, wantContains: "调度计划"},
		{name: "深度为负", mutate: func(task *Task) { task.Depth = -1 }, wantErr: true, wantContains: "深度"},
		{name: "压缩级别为 0", mutate: func(task *Task) { task.CompressionLevel = 0 }, wantErr: true, wantContains: "压缩级别"},
		{name: "压缩级别为 10", mutate: func(task *Task) { task.CompressionLevel = 10 }, wantErr: true, wantContains: "压缩级别"},
		{name: "块大小为 0", mutate: func(task *Task) { task.Blocksize = 0 }, wantErr: true, wantContains: "块大小"},
		{name: "块大小为负", mutate: func(task *Task) { task.Blocksize = -1 }, wantErr: true, wantContains: "块大小"},
		{name: "数据卷大小为 0", mutate: func(task *Task) { task.DblockSize = 0 }, wantErr: true, wantContains: "数据卷大小"},
		{name: "保留份数为负", mutate: func(task *Task) { task.KeepCount = -1 }, wantErr: true, wantContains: "保留份数"},
		{name: "保留版本数为负", mutate: func(task *Task) { task.KeepVersions = -1 }, wantErr: true, wantContains: "保留版本数"},
		{
			name: "过滤器类型非法",
			mutate: func(task *Task) {
				task.Filters = []Filter{{Kind: "skip", Pattern: "*.tmp", Ord: 1}}
			},
			wantErr:      true,
			wantContains: "过滤器",
		},
		{
			name: "过滤器类型为空",
			mutate: func(task *Task) {
				task.Filters = []Filter{{Pattern: "*.tmp", Ord: 1}}
			},
			wantErr:      true,
			wantContains: "过滤器",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			task := base
			tc.mutate(&task)
			err := ValidateTask(task)
			if tc.wantErr {
				if err == nil {
					t.Fatal("ValidateTask 返回 nil, 期望错误")
				}
				if tc.wantContains != "" && !strings.Contains(err.Error(), tc.wantContains) {
					t.Fatalf("错误 %q 未包含 %q", err.Error(), tc.wantContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateTask 返回错误: %v", err)
			}
		})
	}
}

func TestValidateTaskFieldErrors(t *testing.T) {
	base := newTestTask(t, "valid-field-task")
	cases := []struct {
		name      string
		mutate    func(*Task)
		wantField string
	}{
		{name: "ID", mutate: func(task *Task) { task.ID = "bad id!" }, wantField: "id"},
		{name: "名称", mutate: func(task *Task) { task.Name = " " }, wantField: "name"},
		{name: "类型", mutate: func(task *Task) { task.Type = "mirror" }, wantField: "type"},
		{name: "源目录", mutate: func(task *Task) { task.SourcePath = "" }, wantField: "source_path"},
		{name: "深度", mutate: func(task *Task) { task.Depth = -1 }, wantField: "depth"},
		{
			name: "过滤器类型",
			mutate: func(task *Task) {
				task.Filters = []Filter{{Kind: "glob", Pattern: "*.txt"}}
			},
			wantField: "filters",
		},
		{
			name: "过滤器正则",
			mutate: func(task *Task) {
				task.Filters = []Filter{{Kind: FilterKindInclude, Pattern: "("}}
			},
			wantField: "filters",
		},
		{name: "目标目录", mutate: func(task *Task) { task.TargetPath = "" }, wantField: "target_path"},
		{name: "压缩级别", mutate: func(task *Task) { task.CompressionLevel = 10 }, wantField: "compression_level"},
		{name: "块大小", mutate: func(task *Task) { task.Blocksize = 0 }, wantField: "blocksize"},
		{name: "数据卷大小", mutate: func(task *Task) { task.DblockSize = 0 }, wantField: "dblock_size"},
		{name: "调度计划", mutate: func(task *Task) { task.Schedule = "" }, wantField: "schedule"},
		{name: "保留份数", mutate: func(task *Task) { task.KeepCount = -1 }, wantField: "keep_count"},
		{name: "保留版本数", mutate: func(task *Task) { task.KeepVersions = -1 }, wantField: "keep_versions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := base
			tc.mutate(&task)
			err := ValidateTask(task)
			var fieldErr *ValidationError
			if !errors.As(err, &fieldErr) {
				t.Fatalf("ValidateTask 错误类型 = %T (%v)，期望 *ValidationError", err, err)
			}
			if fieldErr.Field != tc.wantField {
				t.Fatalf("Field = %q，期望 %q（msg=%q）", fieldErr.Field, tc.wantField, fieldErr.Msg)
			}
			if fieldErr.Msg == "" {
				t.Fatal("错误消息不能为空")
			}
		})
	}
}
