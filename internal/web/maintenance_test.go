package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/config"
	"autobackup/internal/repairjob"
	"autobackup/internal/state"
)

// TestMaintenanceAPIManagerUnavailable 验证管理器未配置时维护接口返回 503。
func TestMaintenanceAPIManagerUnavailable(t *testing.T) {
	s := newTestServer(t, nil)
	tests := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/api/tasks/demo/orphans"},
		{http.MethodPost, "/api/tasks/demo/rebuild"},
		{http.MethodPost, "/api/tasks/demo/orphans/cleanup"},
	}
	for _, tt := range tests {
		rec := repairRequest(s, tt.method, tt.target, "")
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s 状态码 = %d，期望 503", tt.method, tt.target, rec.Code)
		}
	}
}

// TestOrphanAnalyzeAndCleanupAPI 覆盖未记录卷分析与清理提交。
func TestOrphanAnalyzeAndCleanupAPI(t *testing.T) {
	store := newRepairWebStore(t)
	createRepairWebTask(t, store, "inc", config.TaskTypeIncremental)
	createRepairWebTask(t, store, "inc2", config.TaskTypeIncremental)
	task, err := store.GetTask(t.Context(), "inc")
	if err != nil {
		t.Fatalf("读取任务失败: %v", err)
	}
	dataDir := t.TempDir()
	mgr := repairjob.New(repairjob.Options{DataDir: dataDir, Store: store})
	s := New(Options{Bus: state.New(10), Store: store, Repair: mgr})

	// 未记录 dlist：分析应标记为可恢复，并阻止清理。
	dlist := filepath.Join(task.TargetPath, "inc_20260101_010101.dlist.zip")
	if err := os.WriteFile(dlist, []byte("dlist"), 0o644); err != nil {
		t.Fatalf("写入 dlist 失败: %v", err)
	}
	rec := repairRequest(s, http.MethodGet, "/api/tasks/inc/orphans", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("分析未记录卷 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"recoverable":1`) ||
		!strings.Contains(rec.Body.String(), `"blocked_reason":"`) {
		t.Errorf("分析结果缺少 dlist 保护信息: %s", rec.Body.String())
	}

	rec = repairRequest(s, http.MethodPost, "/api/tasks/inc/orphans/cleanup", `{"mode":"quarantine"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("存在未记录 dlist 时清理 = %d %s，期望 409", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(dlist); err != nil {
		t.Errorf("清理被拒后 dlist 不应被移动: %v", err)
	}

	// 用户显式确认后允许连同 dlist 一起隔离。
	rec = repairRequest(s, http.MethodPost, "/api/tasks/inc/orphans/cleanup",
		`{"mode":"quarantine","allow_dlist":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("允许 dlist 的清理 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	if job := decodeRepairJob(t, rec); job.Mode != repairjob.ModeCleanup {
		t.Errorf("清理作业模式 = %q", job.Mode)
	}

	// 只有 dblock/dindex 时允许提交清理作业。
	task2, err := store.GetTask(t.Context(), "inc2")
	if err != nil {
		t.Fatalf("读取任务失败: %v", err)
	}
	for name, sub := range map[string]string{
		"inc2_b00000000000000000000000000000000.dblock.zip": "dblock",
		"inc2_i00000000000000000000000000000000.dindex.zip": "dindex",
	} {
		dir := filepath.Join(task2.TargetPath, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建卷目录失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("写入卷失败: %v", err)
		}
	}
	rec = repairRequest(s, http.MethodGet, "/api/tasks/inc2/orphans", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"recoverable":0`) {
		t.Fatalf("分析 dblock/dindex = %d %s", rec.Code, rec.Body.String())
	}
	rec = repairRequest(s, http.MethodPost, "/api/tasks/inc2/orphans/cleanup",
		`{"mode":"quarantine","names":["inc2_b00000000000000000000000000000000.dblock.zip","inc2_i00000000000000000000000000000000.dindex.zip"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("提交清理 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	job := decodeRepairJob(t, rec)
	if job.Mode != repairjob.ModeCleanup || job.Status != repairjob.StatusQueued {
		t.Errorf("清理作业快照不匹配: %+v", job)
	}

	// 非法清理方式。
	rec = repairRequest(s, http.MethodPost, "/api/tasks/inc2/orphans/cleanup", `{"mode":"bogus"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("非法清理方式 = %d，期望 400", rec.Code)
	}
}

// TestOrphanCleanupOthers 验证清理接口透传 others，并且只清理 Others 时不受
// 未记录 dlist 的 409 保护拦截。
func TestOrphanCleanupOthers(t *testing.T) {
	store := newRepairWebStore(t)
	createRepairWebTask(t, store, "inc3", config.TaskTypeIncremental)
	createRepairWebTask(t, store, "inc4", config.TaskTypeIncremental)

	task3, err := store.GetTask(t.Context(), "inc3")
	if err != nil {
		t.Fatalf("读取任务失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(task3.TargetPath, "inc3_20260101_010101.dlist.zip"), []byte("dlist"), 0o644); err != nil {
		t.Fatalf("写入 dlist 失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(task3.TargetPath, "notes.txt"), []byte("notes"), 0o644); err != nil {
		t.Fatalf("写入普通文件失败: %v", err)
	}

	task4, err := store.GetTask(t.Context(), "inc4")
	if err != nil {
		t.Fatalf("读取任务失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(task4.TargetPath, "stray.bin"), []byte("stray"), 0o644); err != nil {
		t.Fatalf("写入普通文件失败: %v", err)
	}

	mgr := repairjob.New(repairjob.Options{DataDir: t.TempDir(), Store: store})
	s := New(Options{Bus: state.New(10), Store: store, Repair: mgr})

	// 存在未记录 dlist 时，只点名 others 不应返回 409。
	rec := repairRequest(s, http.MethodPost, "/api/tasks/inc3/orphans/cleanup",
		`{"mode":"quarantine","others":["notes.txt"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("others-only 清理 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	if job := decodeRepairJob(t, rec); job.Mode != repairjob.ModeCleanup {
		t.Errorf("清理作业模式 = %q", job.Mode)
	}

	// 只有 Other、没有任何 Items 时允许提交（作业提交阶段只校验目录里确实
	// 有可清理项；未知 rel 在实际清理时跳过）。
	rec = repairRequest(s, http.MethodPost, "/api/tasks/inc4/orphans/cleanup",
		`{"mode":"delete","others":["stray.bin"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("only-others 清理 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
}

// TestRebuildAPI 覆盖重建索引作业提交与重复提交。
func TestRebuildAPI(t *testing.T) {
	store := newRepairWebStore(t)
	createRepairWebTask(t, store, "inc", config.TaskTypeIncremental)
	createRepairWebTask(t, store, "full", config.TaskTypeFull)
	mgr := repairjob.New(repairjob.Options{DataDir: t.TempDir(), Store: store})
	s := New(Options{Bus: state.New(10), Store: store, Repair: mgr})

	rec := repairRequest(s, http.MethodPost, "/api/tasks/full/rebuild", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("全量任务重建 = %d，期望 400", rec.Code)
	}

	rec = repairRequest(s, http.MethodPost, "/api/tasks/inc/rebuild", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("重建提交 = %d %s，期望 200", rec.Code, rec.Body.String())
	}
	job := decodeRepairJob(t, rec)
	if job.Mode != repairjob.ModeRebuild || job.Status != repairjob.StatusQueued {
		t.Errorf("重建作业快照不匹配: %+v", job)
	}
	if rec := repairRequest(s, http.MethodPost, "/api/tasks/inc/rebuild", ""); rec.Code != http.StatusConflict {
		t.Errorf("重复重建提交 = %d，期望 409", rec.Code)
	}
	if rec := repairRequest(s, http.MethodGet, "/api/tasks/inc/rebuild", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET 重建 = %d，期望 405", rec.Code)
	}
}
