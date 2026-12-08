package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"autobackup/internal/config"
)

func insertTestRun(t *testing.T, store *config.Store, run config.RunHistory) {
	t.Helper()
	if err := store.InsertRun(context.Background(), &run); err != nil {
		t.Fatalf("写入运行历史 %s 失败: %v", run.ID, err)
	}
}

func TestTaskRunsAPI(t *testing.T) {
	env := newTaskEnv(t)
	env.createTask("alpha")
	env.createTask("bulk")
	env.createTask("empty")

	insertTestRun(t, env.store, config.RunHistory{
		ID:         "run-done",
		TaskID:     "alpha",
		Kind:       "backup",
		StartedAt:  "2026-12-01T10:00:00Z",
		FinishedAt: "2026-12-01T10:05:00Z",
		Status:     "done",
		FilesTotal: 5,
		FilesDone:  5,
		BytesTotal: 500,
		BytesDone:  500,
		Output:     "ok",
	})
	insertTestRun(t, env.store, config.RunHistory{
		ID:         "run-error",
		TaskID:     "alpha",
		Kind:       "backup",
		StartedAt:  "2026-12-01T11:00:00Z",
		FinishedAt: "2026-12-01T11:01:00Z",
		Status:     "error",
		FilesTotal: 7,
		FilesDone:  3,
		BytesTotal: 700,
		BytesDone:  300,
		Output:     "partial",
		Error:      "boom",
	})
	for i := 0; i < maxQueryLimit+1; i++ {
		insertTestRun(t, env.store, config.RunHistory{
			ID:        fmt.Sprintf("bulk-%03d", i),
			TaskID:    "bulk",
			Kind:      "backup",
			StartedAt: "2026-12-02T00:00:00Z",
			Status:    "done",
		})
	}

	rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/alpha/runs", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("运行历史状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var body runsBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析运行历史失败: %v", err)
	}
	if !body.OK || len(body.Runs) != 2 {
		t.Fatalf("运行历史 = %+v", body)
	}
	if body.Runs[0].ID != "run-error" || body.Runs[1].ID != "run-done" {
		t.Errorf("运行历史顺序 = [%s %s]", body.Runs[0].ID, body.Runs[1].ID)
	}
	for _, want := range []string{
		`"id":"run-error"`,
		`"task_id":"alpha"`,
		`"kind":"backup"`,
		`"started_at":"2026-12-01T11:00:00Z"`,
		`"finished_at":"2026-12-01T11:01:00Z"`,
		`"status":"error"`,
		`"files_total":7`,
		`"files_done":3`,
		`"bytes_total":700`,
		`"bytes_done":300`,
		`"output":"partial"`,
		`"error":"boom"`,
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("运行历史响应缺少 %s", want)
		}
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/alpha/runs?limit=1", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析 limit=1 响应失败: %v", err)
	}
	if len(body.Runs) != 1 || body.Runs[0].ID != "run-error" {
		t.Errorf("limit=1 结果 = %+v", body.Runs)
	}

	for _, target := range []string{
		"/api/tasks/alpha/runs?limit=0",
		"/api/tasks/alpha/runs?limit=-3",
		"/api/tasks/alpha/runs?limit=abc",
	} {
		if rec := doJSONRequest(t, env.server, http.MethodGet, target, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s 状态码 = %d，期望 400", target, rec.Code)
		}
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/bulk/runs?limit=9999", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析上限响应失败: %v", err)
	}
	if len(body.Runs) != maxQueryLimit {
		t.Errorf("limit 上限返回 %d 条，期望 %d", len(body.Runs), maxQueryLimit)
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/bulk/runs", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析默认 limit 响应失败: %v", err)
	}
	if len(body.Runs) != defaultRunsLimit {
		t.Errorf("默认 limit 返回 %d 条，期望 %d", len(body.Runs), defaultRunsLimit)
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/empty/runs", nil)
	if !strings.Contains(rec.Body.String(), `"runs":[]`) {
		t.Errorf("空运行历史应输出 []，实际 %s", rec.Body.String())
	}

	if rec := doJSONRequest(t, env.server, http.MethodGet, "/api/tasks/missing/runs", nil); rec.Code != http.StatusNotFound {
		t.Errorf("不存在任务的运行历史状态码 = %d，期望 404", rec.Code)
	}
}

func TestLogsAPI(t *testing.T) {
	env := newTaskEnv(t)
	env.createTask("alpha")
	env.createTask("beta")

	insertTestRun(t, env.store, config.RunHistory{
		ID:        "log-done",
		TaskID:    "alpha",
		Kind:      "backup",
		StartedAt: "2026-12-01T10:00:00Z",
		Status:    "done",
		Output:    "完成 3 个文件",
	})
	insertTestRun(t, env.store, config.RunHistory{
		ID:        "log-error",
		TaskID:    "alpha",
		Kind:      "backup",
		StartedAt: "2026-12-01T11:00:00Z",
		Status:    "error",
		Error:     "磁盘已满",
	})
	insertTestRun(t, env.store, config.RunHistory{
		ID:        "log-cancelled",
		TaskID:    "alpha",
		Kind:      "backup",
		StartedAt: "2026-12-01T12:00:00Z",
		Status:    "cancelled",
	})
	insertTestRun(t, env.store, config.RunHistory{
		ID:        "log-beta",
		TaskID:    "beta",
		Kind:      "backup",
		StartedAt: "2026-12-01T13:00:00Z",
		Status:    "done",
		Output:    "beta ok",
	})

	rec := doJSONRequest(t, env.server, http.MethodGet, "/api/logs?task=alpha&limit=10", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("日志状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	var body logsBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析日志失败: %v", err)
	}
	if !body.OK || len(body.Logs) != 3 {
		t.Fatalf("日志 = %+v", body)
	}
	want := []logEntry{
		{Time: "2026-12-01T12:00:00Z", Level: "info", Msg: "[alpha] 运行结束 (cancelled)"},
		{Time: "2026-12-01T11:00:00Z", Level: "error", Msg: "磁盘已满"},
		{Time: "2026-12-01T10:00:00Z", Level: "info", Msg: "完成 3 个文件"},
	}
	for i := range want {
		if body.Logs[i] != want[i] {
			t.Errorf("第 %d 条日志 = %+v，期望 %+v", i+1, body.Logs[i], want[i])
		}
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/logs", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析全部日志失败: %v", err)
	}
	if len(body.Logs) != 4 || body.Logs[0].Msg != "beta ok" {
		t.Errorf("全部日志 = %+v", body.Logs)
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/logs?limit=1", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析 limit=1 日志失败: %v", err)
	}
	if len(body.Logs) != 1 {
		t.Errorf("limit=1 日志条数 = %d", len(body.Logs))
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/logs?limit=9999", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析上限日志失败: %v", err)
	}
	if len(body.Logs) != 4 {
		t.Errorf("上限日志条数 = %d，期望 4", len(body.Logs))
	}

	for _, target := range []string{"/api/logs?limit=0", "/api/logs?limit=abc"} {
		if rec := doJSONRequest(t, env.server, http.MethodGet, target, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s 状态码 = %d，期望 400", target, rec.Code)
		}
	}

	rec = doJSONRequest(t, env.server, http.MethodGet, "/api/logs?task=unknown", nil)
	if !strings.Contains(rec.Body.String(), `"logs":[]`) {
		t.Errorf("未知任务日志应输出 []，实际 %s", rec.Body.String())
	}
}
