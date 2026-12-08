package app

import (
	"context"
	"fmt"
	"sync"
	"time"

	"autobackup/internal/config"
	"autobackup/internal/logfile"
	"autobackup/internal/state"
)

// demoRunner 是 P0 阶段用于验收调度、取消与 SSE 进度的模拟执行器。
// P1 接入全量引擎后由真实 Runner 替换；它不读写源目录，只产生进度。
type demoRunner struct {
	mu     sync.Mutex
	active map[string]state.Active
	bus    *state.Bus
	log    *logfile.Logger
}

func newDemoRunner(bus *state.Bus, log *logfile.Logger) *demoRunner {
	return &demoRunner{
		active: make(map[string]state.Active),
		bus:    bus,
		log:    log,
	}
}

// RunTask 模拟一次约 2 秒的备份，并周期性推送进度。
func (d *demoRunner) RunTask(ctx context.Context, task config.Task) error {
	d.log.Info("[%s] P0 模拟运行开始（备份引擎将在 P1 接入）", task.ID)
	defer d.clear(task.ID)

	const steps = 10
	for i := 1; i <= steps; i++ {
		select {
		case <-ctx.Done():
			d.log.Warn("[%s] P0 模拟运行已取消", task.ID)
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}

		d.set(task.ID, state.Active{
			TaskID:      task.ID,
			Phase:       "processing",
			FilesTotal:  steps,
			FilesDone:   int64(i),
			BytesTotal:  100,
			BytesDone:   int64(i) * 100 / steps,
			CurrentFile: fmt.Sprintf("demo/%d.bin", i),
			OutputPath:  task.TargetPath,
		})
	}

	d.log.Info("[%s] P0 模拟运行完成", task.ID)
	return nil
}

func (d *demoRunner) set(taskID string, active state.Active) {
	d.mu.Lock()
	d.active[taskID] = active
	list := d.snapshotLocked()
	d.mu.Unlock()
	d.bus.SetActive(list)
}

func (d *demoRunner) clear(taskID string) {
	d.mu.Lock()
	delete(d.active, taskID)
	list := d.snapshotLocked()
	d.mu.Unlock()
	d.bus.SetActive(list)
}

func (d *demoRunner) snapshotLocked() []state.Active {
	list := make([]state.Active, 0, len(d.active))
	for _, item := range d.active {
		list = append(list, item)
	}
	return list
}
