package repairjob

import (
	"context"
	"errors"
	"sync"
	"testing"

	"autobackup/internal/backup/incr/repair"
	"autobackup/internal/config"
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

// TestSubmitRejectsWhenCoordinatorHeldByRestore 验证协调器已登记恢复作业时，
// 即使 RestoreActive 预检为 false，修复提交也会被拒绝。
func TestSubmitRejectsWhenCoordinatorHeldByRestore(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)

	coord := newFakeCoordinator()
	if !coord.TryBegin("inc-task", "restore") {
		t.Fatal("预置 restore 登记失败")
	}
	m := New(Options{
		DataDir: h.dataDir,
		Store:   h.store,
		Run: func(context.Context, repair.Options) (repair.Report, error) {
			return repair.Report{}, nil
		},
		Coordinator: coord,
	})
	startRepairjobManager(t, m)

	_, err := m.Submit("inc-task", ModeVerify)
	if err == nil {
		t.Fatal("协调器被恢复作业持有时提交应失败")
	}
	if !isRepairConflict(err) {
		t.Fatalf("提交错误 = %v，期望冲突错误", err)
	}
	if got := coord.holder("inc-task"); got != "restore" {
		t.Fatalf("协调器登记 = %q，期望 restore", got)
	}
}

// TestCoordinatorReleasedAfterJob 验证作业结束（含取消）后释放协调器登记。
func TestCoordinatorReleasedAfterJob(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)

	coord := newFakeCoordinator()
	started := make(chan struct{}, 1)
	m := New(Options{
		DataDir:     h.dataDir,
		Store:       h.store,
		Coordinator: coord,
		Run: func(ctx context.Context, _ repair.Options) (repair.Report, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return repair.Report{}, ctx.Err()
		},
	})
	startRepairjobManager(t, m)

	job, err := m.Submit("inc-task", ModeVerify)
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	<-started
	if got := coord.holder("inc-task"); got != coordinatorKindRepair {
		t.Fatalf("运行中协调器登记 = %q，期望 %q", got, coordinatorKindRepair)
	}
	if !m.Cancel(job.ID) {
		t.Fatal("取消作业应返回 true")
	}
	if got := coord.holder("inc-task"); got != "" {
		t.Fatalf("作业结束后协调器登记 = %q，期望已释放", got)
	}
	if !coord.TryBegin("inc-task", "restore") {
		t.Fatal("释放后应允许其他类型登记")
	}
}

// TestCoordinatorReleasedWhenQueuedJobCancelled 验证排队作业取消时也释放登记。
func TestCoordinatorReleasedWhenQueuedJobCancelled(t *testing.T) {
	h := newRepairjobHarness(t)
	h.task("inc-task", config.TaskTypeIncremental)

	coord := newFakeCoordinator()
	// 不启动 worker，作业停留在排队状态。
	m := New(Options{
		DataDir:     h.dataDir,
		Store:       h.store,
		Coordinator: coord,
		Run: func(context.Context, repair.Options) (repair.Report, error) {
			return repair.Report{}, nil
		},
	})

	job, err := m.Submit("inc-task", ModeVerify)
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	if !m.Cancel(job.ID) {
		t.Fatal("取消排队作业应返回 true")
	}
	if got := coord.holder("inc-task"); got != "" {
		t.Fatalf("排队作业取消后协调器登记 = %q，期望已释放", got)
	}
}

// isRepairConflict 判断错误是否属于提交冲突（409 语义）。
func isRepairConflict(err error) bool {
	return errors.Is(err, ErrRestoreJobActive) || errors.Is(err, ErrTaskBusy) ||
		errors.Is(err, ErrDuplicateJob)
}
