package restorejob

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

// fakeCoordinator 是测试用的按任务登记器，行为与 app.JobCoordinator 一致。
type fakeCoordinator struct {
	mu   sync.Mutex
	kind map[string]string
}

func newFakeCoordinator() *fakeCoordinator {
	return &fakeCoordinator{kind: make(map[string]string)}
}

func (c *fakeCoordinator) TryBegin(taskID, kind string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if held, ok := c.kind[taskID]; ok && held != kind {
		return false
	}
	c.kind[taskID] = kind
	return true
}

func (c *fakeCoordinator) End(taskID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.kind, taskID)
}

func (c *fakeCoordinator) holder(taskID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kind[taskID]
}

// TestSubmitRejectsWhenCoordinatorHeldByRepair 验证协调器已登记修复作业时，
// 即使 RepairActive 预检为 false，恢复提交也会被拒绝并保持 409 语义。
func TestSubmitRejectsWhenCoordinatorHeldByRepair(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(nil)
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	coord := newFakeCoordinator()
	if !coord.TryBegin(task.ID, "repair") {
		t.Fatal("预置 repair 登记失败")
	}
	m := h.manager(Options{Coordinator: coord})
	restorejobStartManager(t, m)

	_, msg, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore")})
	if err == nil {
		t.Fatal("协调器被修复作业持有时提交应失败")
	}
	if !errors.Is(err, ErrRepairJobActive) || !errors.Is(err, ErrBackupRunning) {
		t.Fatalf("提交错误 = %v，期望同时匹配 ErrRepairJobActive 与 ErrBackupRunning", err)
	}
	if msg == "" {
		t.Fatal("冲突消息不应为空")
	}
	if got := coord.holder(task.ID); got != "repair" {
		t.Fatalf("协调器登记 = %q，期望 repair", got)
	}
}

// TestCoordinatorReleasedAfterRestore 验证恢复作业结束后释放协调器登记。
func TestCoordinatorReleasedAfterRestore(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(nil)
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	coord := newFakeCoordinator()
	m := h.manager(Options{Coordinator: coord})
	restorejobStartManager(t, m)

	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore")})
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	done := restorejobWaitJob(t, m, job.ID)
	if done.Status != StatusDone {
		t.Fatalf("作业状态 = %s，错误 %s", done.Status, done.Error)
	}
	if got := coord.holder(task.ID); got != "" {
		t.Fatalf("作业结束后协调器登记 = %q，期望已释放", got)
	}
	if !coord.TryBegin(task.ID, "repair") {
		t.Fatal("释放后应允许修复类型登记")
	}
}

// TestCoordinatorReleasedWhenQueuedRestoreCancelled 验证排队恢复作业取消时
// 也释放协调器登记。
func TestCoordinatorReleasedWhenQueuedRestoreCancelled(t *testing.T) {
	h := restorejobNewHarness(t)
	task := h.task(nil)
	restorejobWriteZip(t, filepath.Join(h.backupDir, task.ID+"_20261208_030000.zip"), map[string][]byte{
		"a.txt": []byte("alpha"),
	})

	coord := newFakeCoordinator()
	// 不启动 worker，作业停留在排队状态。
	m := h.manager(Options{Coordinator: coord})

	job, _, err := m.Submit(SubmitRequest{TaskID: task.ID, TargetDir: filepath.Join(h.root, "restore")})
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	if !m.Cancel(job.ID) {
		t.Fatal("取消排队作业应返回 true")
	}
	if got := coord.holder(task.ID); got != "" {
		t.Fatalf("排队作业取消后协调器登记 = %q，期望已释放", got)
	}
}
