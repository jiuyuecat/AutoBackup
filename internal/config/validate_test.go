package config

import (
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
		{name: "源路径为空", mutate: func(task *Task) { task.SourcePath = "" }, wantErr: true, wantContains: "源路径"},
		{
			name:         "源路径为相对路径",
			mutate:       func(task *Task) { task.SourcePath = filepath.Join("relative", "source") },
			wantErr:      true,
			wantContains: "绝对路径",
		},
		{name: "目标路径为空", mutate: func(task *Task) { task.TargetPath = "" }, wantErr: true, wantContains: "目标路径"},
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
