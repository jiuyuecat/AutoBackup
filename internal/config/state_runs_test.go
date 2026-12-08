package config

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func TestTaskStateInitialUpsertAndNotFound(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	task := newTestTask(t, "task-state")
	if err := s.CreateTask(ctx, &task); err != nil {
		t.Fatalf("CreateTask 失败: %v", err)
	}

	initial, err := s.GetTaskState(ctx, task.ID)
	if err != nil {
		t.Fatalf("初始 GetTaskState 失败: %v", err)
	}
	if initial.TaskID != task.ID {
		t.Fatalf("初始状态 TaskID = %q, 期望 %q", initial.TaskID, task.ID)
	}
	if initial.NextRun != "" || initial.LastRun != "" || initial.LastStatus != "" ||
		initial.LastElapsedMS != 0 || initial.LastError != "" {
		t.Fatalf("初始状态应为空: %#v", initial)
	}

	state := TaskState{
		TaskID:        task.ID,
		NextRun:       "2026-12-02T02:00:00Z",
		LastRun:       "2026-12-01T02:00:00Z",
		LastStatus:    "done",
		LastElapsedMS: 1234,
		LastError:     "旧错误",
	}
	if err := s.SetTaskState(ctx, state); err != nil {
		t.Fatalf("SetTaskState 失败: %v", err)
	}
	got, err := s.GetTaskState(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskState 失败: %v", err)
	}
	if !reflect.DeepEqual(got, state) {
		t.Fatalf("任务状态 = %#v, 期望 %#v", got, state)
	}

	state.NextRun = ""
	state.LastStatus = "error"
	state.LastElapsedMS = 99
	state.LastError = "新错误"
	if err := s.SetTaskState(ctx, state); err != nil {
		t.Fatalf("再次 SetTaskState 失败: %v", err)
	}
	got, err = s.GetTaskState(ctx, task.ID)
	if err != nil {
		t.Fatalf("再次 GetTaskState 失败: %v", err)
	}
	if !reflect.DeepEqual(got, state) {
		t.Fatalf("UPSERT 后任务状态 = %#v, 期望 %#v", got, state)
	}

	var count int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM task_state WHERE task_id = ?`, task.ID,
	).Scan(&count); err != nil {
		t.Fatalf("统计任务状态失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("任务状态行数 = %d, 期望 1", count)
	}

	if _, err := s.GetTaskState(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在任务的状态错误 = %v, 期望 ErrNotFound", err)
	}
	if err := s.SetTaskState(ctx, TaskState{TaskID: "missing"}); err == nil {
		t.Fatal("为不存在的任务写状态应触发外键错误")
	}
}

func TestRunHistoryInsertUpdateAndList(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	taskA := newTestTask(t, "run-task-a")
	taskB := newTestTask(t, "run-task-b")
	if err := s.CreateTask(ctx, &taskA); err != nil {
		t.Fatalf("CreateTask(task-a) 失败: %v", err)
	}
	if err := s.CreateTask(ctx, &taskB); err != nil {
		t.Fatalf("CreateTask(task-b) 失败: %v", err)
	}

	r1 := RunHistory{
		ID:        "run-1",
		TaskID:    taskA.ID,
		Kind:      "backup",
		StartedAt: "2026-12-01T10:00:00Z",
		Status:    "running",
	}
	r2 := RunHistory{
		ID:         "run-2",
		TaskID:     taskA.ID,
		Kind:       "backup",
		StartedAt:  "2026-12-01T11:00:00Z",
		FinishedAt: "2026-12-01T11:00:05Z",
		Status:     "done",
		FilesTotal: 5,
		FilesDone:  5,
		BytesTotal: 500,
		BytesDone:  500,
		Output:     "ok",
		Error:      "",
	}
	r3 := RunHistory{
		ID:         "run-3",
		TaskID:     taskB.ID,
		Kind:       "restore",
		StartedAt:  "2026-12-01T12:00:00Z",
		FinishedAt: "2026-12-01T12:00:10Z",
		Status:     "error",
		FilesTotal: 3,
		FilesDone:  1,
		BytesTotal: 300,
		BytesDone:  100,
		Output:     "partial",
		Error:      "boom",
	}
	for _, r := range []*RunHistory{&r1, &r2, &r3} {
		if err := s.InsertRun(ctx, r); err != nil {
			t.Fatalf("InsertRun(%s) 失败: %v", r.ID, err)
		}
	}

	r1.FinishedAt = "2026-12-01T10:05:00Z"
	r1.Status = "done"
	r1.FilesTotal = 10
	r1.FilesDone = 10
	r1.BytesTotal = 1000
	r1.BytesDone = 900
	r1.Output = "backup ok"
	if err := s.UpdateRun(ctx, &r1); err != nil {
		t.Fatalf("UpdateRun 失败: %v", err)
	}

	runsA, err := s.ListRuns(ctx, taskA.ID, 0)
	if err != nil {
		t.Fatalf("ListRuns(task-a) 失败: %v", err)
	}
	if len(runsA) != 2 {
		t.Fatalf("task-a 运行历史数 = %d, 期望 2", len(runsA))
	}
	if runsA[0].ID != "run-2" || runsA[1].ID != "run-1" {
		t.Fatalf("task-a 运行历史顺序 = [%s %s], 期望 [run-2 run-1]", runsA[0].ID, runsA[1].ID)
	}
	if !reflect.DeepEqual(runsA[1], r1) {
		t.Fatalf("更新后的 run-1 = %#v, 期望 %#v", runsA[1], r1)
	}
	if runsA[0].FinishedAt != r2.FinishedAt || runsA[0].Output != r2.Output {
		t.Fatalf("run-2 读取结果不正确: %#v", runsA[0])
	}

	limited, err := s.ListRuns(ctx, taskA.ID, 1)
	if err != nil {
		t.Fatalf("ListRuns(task-a, 1) 失败: %v", err)
	}
	if len(limited) != 1 || limited[0].ID != "run-2" {
		t.Fatalf("limit=1 结果 = %#v, 期望仅 run-2", limited)
	}

	all, err := s.ListRuns(ctx, "", 2)
	if err != nil {
		t.Fatalf("ListRuns(all, 2) 失败: %v", err)
	}
	if len(all) != 2 || all[0].ID != "run-3" || all[1].ID != "run-2" {
		t.Fatalf("全部运行历史前两条 = %#v, 期望 [run-3 run-2]", all)
	}

	missing := RunHistory{
		ID:        "run-missing",
		TaskID:    taskA.ID,
		Kind:      "backup",
		StartedAt: "2026-12-01T13:00:00Z",
		Status:    "done",
	}
	if err := s.UpdateRun(ctx, &missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateRun 不存在时错误 = %v, 期望 ErrNotFound", err)
	}

	for i := 0; i < 105; i++ {
		r := RunHistory{
			ID:        fmt.Sprintf("many-%03d", i),
			TaskID:    "task-many",
			Kind:      "backup",
			StartedAt: "2026-12-31T00:00:00Z",
			Status:    "done",
		}
		if err := s.InsertRun(ctx, &r); err != nil {
			t.Fatalf("批量 InsertRun(%s) 失败: %v", r.ID, err)
		}
	}
	defaultLimit, err := s.ListRuns(ctx, "", 0)
	if err != nil {
		t.Fatalf("默认 limit ListRuns 失败: %v", err)
	}
	if len(defaultLimit) != 100 {
		t.Fatalf("默认 limit 返回 %d 条, 期望 100", len(defaultLimit))
	}
}
