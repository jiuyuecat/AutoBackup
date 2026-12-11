package config

import (
	"context"
	"errors"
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

func TestListTaskStates(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	taskA := newTestTask(t, "state-list-a")
	taskB := newTestTask(t, "state-list-b")
	for _, task := range []*Task{&taskA, &taskB} {
		if err := s.CreateTask(ctx, task); err != nil {
			t.Fatalf("CreateTask(%s) 失败: %v", task.ID, err)
		}
	}
	if err := s.SetTaskState(ctx, TaskState{
		TaskID:        taskA.ID,
		NextRun:       "2026-12-02T02:00:00Z",
		LastStatus:    "done",
		LastElapsedMS: 1234,
	}); err != nil {
		t.Fatalf("SetTaskState 失败: %v", err)
	}

	states, err := s.ListTaskStates(ctx)
	if err != nil {
		t.Fatalf("ListTaskStates 失败: %v", err)
	}
	stateA, ok := states[taskA.ID]
	if !ok || stateA.LastStatus != "done" || stateA.LastElapsedMS != 1234 {
		t.Fatalf("task-a 状态 = %+v, ok=%v", stateA, ok)
	}
	stateB, ok := states[taskB.ID]
	if !ok || stateB.LastStatus != "" {
		t.Fatalf("task-b 初始状态 = %+v, ok=%v", stateB, ok)
	}
}

func TestRunHistoryInsertAndUpdate(t *testing.T) {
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
}
