package config

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func newTestTask(t *testing.T, id string) Task {
	t.Helper()
	return Task{
		ID:               id,
		Name:             "任务 " + id,
		Type:             TaskTypeFull,
		Enabled:          true,
		SourcePath:       t.TempDir(),
		TargetPath:       t.TempDir(),
		Depth:            2,
		Schedule:         "02:00",
		ScheduleDays:     "1,3,5",
		CompressionLevel: 6,
		AutoDelete:       true,
		KeepCount:        3,
		KeepVersions:     2,
		KeepTime:         "30d",
		Blocksize:        1024 * 1024,
		DblockSize:       50 * 1024 * 1024,
		CreatedAt:        "2026-12-01T01:02:03Z",
		UpdatedAt:        "2026-12-01T01:02:03Z",
		Filters: []Filter{
			{Kind: FilterKindInclude, Pattern: `.*\.txt$`, Ord: 10},
			{Kind: FilterKindExclude, Pattern: `^cache/`, Ord: 20},
		},
	}
}

func TestTaskCRUDAndFilters(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	empty, err := s.ListTasks(ctx)
	if err != nil {
		t.Fatalf("空库 ListTasks 失败: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("空库任务数 = %d, 期望 0", len(empty))
	}

	task := newTestTask(t, "task-b")
	if err := s.CreateTask(ctx, &task); err != nil {
		t.Fatalf("CreateTask 失败: %v", err)
	}
	for i, f := range task.Filters {
		if f.ID == 0 {
			t.Fatalf("第 %d 个过滤器 ID 未回填", i+1)
		}
		if f.TaskID != task.ID {
			t.Fatalf("第 %d 个过滤器 TaskID = %q, 期望 %q", i+1, f.TaskID, task.ID)
		}
	}

	got, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask 失败: %v", err)
	}
	if !reflect.DeepEqual(got, task) {
		t.Fatalf("GetTask 结果与写入不一致:\n got=%#v\nwant=%#v", got, task)
	}

	another := newTestTask(t, "task-a")
	if err := s.CreateTask(ctx, &another); err != nil {
		t.Fatalf("CreateTask(task-a) 失败: %v", err)
	}
	list, err := s.ListTasks(ctx)
	if err != nil {
		t.Fatalf("ListTasks 失败: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("任务数 = %d, 期望 2", len(list))
	}
	// 排序按创建顺序（sort_order），而不是 id 字典序。
	if list[0].ID != "task-b" || list[1].ID != "task-a" {
		t.Fatalf("任务排序 = [%s %s], 期望 [task-b task-a]", list[0].ID, list[1].ID)
	}
	if len(list[0].Filters) != 2 {
		t.Fatalf("ListTasks 返回的过滤器数 = %d, 期望 2", len(list[0].Filters))
	}
	if list[0].Filters[0].Pattern != `.*\.txt$` || list[0].Filters[1].Pattern != `^cache/` {
		t.Fatalf("过滤器顺序不正确: %#v", list[0].Filters)
	}

	updated := got
	updated.Name = "更新后的任务"
	updated.Enabled = false
	updated.Depth = 0
	updated.UpdatedAt = "2026-12-02T04:05:06Z"
	updated.Filters = []Filter{{Kind: FilterKindExclude, Pattern: "temp/**", Ord: 7}}
	if err := s.UpdateTask(ctx, &updated); err != nil {
		t.Fatalf("UpdateTask 失败: %v", err)
	}
	reloaded, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("更新后 GetTask 失败: %v", err)
	}
	if reloaded.Name != "更新后的任务" || reloaded.Enabled || reloaded.Depth != 0 {
		t.Fatalf("更新后的任务字段不正确: %#v", reloaded)
	}
	if reloaded.CreatedAt != task.CreatedAt {
		t.Fatalf("created_at 被修改: %q, 期望 %q", reloaded.CreatedAt, task.CreatedAt)
	}
	if reloaded.UpdatedAt != updated.UpdatedAt {
		t.Fatalf("updated_at = %q, 期望 %q", reloaded.UpdatedAt, updated.UpdatedAt)
	}
	if len(reloaded.Filters) != 1 {
		t.Fatalf("更新后过滤器数 = %d, 期望 1", len(reloaded.Filters))
	}
	if reloaded.Filters[0].Kind != FilterKindExclude ||
		reloaded.Filters[0].Pattern != "temp/**" ||
		reloaded.Filters[0].Ord != 7 ||
		reloaded.Filters[0].ID == 0 ||
		reloaded.Filters[0].TaskID != task.ID {
		t.Fatalf("更新后过滤器不正确: %#v", reloaded.Filters[0])
	}
}

func TestTaskSortOrderAndReorder(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	first := newTestTask(t, "task-b")
	if err := s.CreateTask(ctx, &first); err != nil {
		t.Fatalf("CreateTask(task-b) 失败: %v", err)
	}
	second := newTestTask(t, "task-a")
	if err := s.CreateTask(ctx, &second); err != nil {
		t.Fatalf("CreateTask(task-a) 失败: %v", err)
	}
	if first.SortOrder != 10 || second.SortOrder != 20 {
		t.Fatalf("新建任务 sort_order = %d/%d，期望 10/20", first.SortOrder, second.SortOrder)
	}
	list, err := s.ListTasks(ctx)
	if err != nil {
		t.Fatalf("ListTasks 失败: %v", err)
	}
	if list[0].ID != "task-b" || list[1].ID != "task-a" {
		t.Fatalf("创建顺序未保持: [%s %s]", list[0].ID, list[1].ID)
	}

	// 向导提交体不带 sort_order：编辑不能把已有顺序清零。
	edited := newTestTask(t, "task-a")
	edited.Name = "改名后"
	if err := s.UpdateTask(ctx, &edited); err != nil {
		t.Fatalf("UpdateTask 失败: %v", err)
	}
	reloaded, err := s.GetTask(ctx, "task-a")
	if err != nil {
		t.Fatalf("GetTask 失败: %v", err)
	}
	if reloaded.SortOrder != 20 || reloaded.Name != "改名后" {
		t.Fatalf("编辑后任务 = %+v，期望 sort_order=20 且名称已更新", reloaded)
	}

	if err := s.ReorderTasks(ctx, []string{"task-a", "task-b"}); err != nil {
		t.Fatalf("ReorderTasks 失败: %v", err)
	}
	list, err = s.ListTasks(ctx)
	if err != nil {
		t.Fatalf("排序后 ListTasks 失败: %v", err)
	}
	if list[0].ID != "task-a" || list[1].ID != "task-b" {
		t.Fatalf("排序后顺序 = [%s %s]", list[0].ID, list[1].ID)
	}
	if list[0].SortOrder != 0 || list[1].SortOrder != 10 {
		t.Fatalf("排序后 sort_order = %d/%d，期望 0/10", list[0].SortOrder, list[1].SortOrder)
	}

	// 非法请求不能留下半提交状态。
	if err := s.ReorderTasks(ctx, nil); err == nil {
		t.Error("空 ids 应返回错误")
	}
	if err := s.ReorderTasks(ctx, []string{"task-a", "task-a"}); err == nil {
		t.Error("重复 id 应返回错误")
	}
	if err := s.ReorderTasks(ctx, []string{"task-b", "missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的 id 错误 = %v，期望 ErrNotFound", err)
	}
	list, err = s.ListTasks(ctx)
	if err != nil {
		t.Fatalf("失败后 ListTasks 失败: %v", err)
	}
	if list[0].ID != "task-a" || list[1].ID != "task-b" ||
		list[0].SortOrder != 0 || list[1].SortOrder != 10 {
		t.Fatalf("失败的重排污染了已有顺序: %+v", list)
	}
}

func TestTaskNotFound(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	if _, err := s.GetTask(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetTask 不存在时错误 = %v, 期望 ErrNotFound", err)
	}

	missing := newTestTask(t, "task-missing")
	if err := s.UpdateTask(ctx, &missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateTask 不存在时错误 = %v, 期望 ErrNotFound", err)
	}
	if err := s.DeleteTask(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteTask 不存在时错误 = %v, 期望 ErrNotFound", err)
	}
}

func TestTaskDeleteCascades(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	task := newTestTask(t, "task-delete")
	if err := s.CreateTask(ctx, &task); err != nil {
		t.Fatalf("CreateTask 失败: %v", err)
	}
	if err := s.DeleteTask(ctx, task.ID); err != nil {
		t.Fatalf("DeleteTask 失败: %v", err)
	}
	if _, err := s.GetTask(ctx, task.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后 GetTask 错误 = %v, 期望 ErrNotFound", err)
	}

	var filterCount, stateCount int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM task_filters WHERE task_id = ?`, task.ID,
	).Scan(&filterCount); err != nil {
		t.Fatalf("统计过滤器失败: %v", err)
	}
	if filterCount != 0 {
		t.Fatalf("级联删除后过滤器数 = %d, 期望 0", filterCount)
	}
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM task_state WHERE task_id = ?`, task.ID,
	).Scan(&stateCount); err != nil {
		t.Fatalf("统计任务状态失败: %v", err)
	}
	if stateCount != 0 {
		t.Fatalf("级联删除后状态行数 = %d, 期望 0", stateCount)
	}
}
