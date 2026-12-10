package state

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLogRingBuffer(t *testing.T) {
	b := New(3)
	for i := 0; i < 5; i++ {
		b.AddLog(fmt.Sprintf("t%d", i), "info", fmt.Sprintf("m%d", i))
	}
	snap := b.Snapshot()
	if len(snap.Logs) != 3 {
		t.Fatalf("日志条数 = %d, 期望 3", len(snap.Logs))
	}
	for i, want := range []string{"t2", "t3", "t4"} {
		if snap.Logs[i].Time != want {
			t.Errorf("Logs[%d].Time = %q, 期望 %q", i, snap.Logs[i].Time, want)
		}
	}
}

func TestLogRingBufferDefaultSize(t *testing.T) {
	b := New(0)
	for i := 0; i < defaultMaxLogs+1; i++ {
		b.AddLog("00:00:00", "info", fmt.Sprintf("m%d", i))
	}
	snap := b.Snapshot()
	if len(snap.Logs) != defaultMaxLogs {
		t.Fatalf("默认容量日志条数 = %d, 期望 %d", len(snap.Logs), defaultMaxLogs)
	}
	if snap.Logs[0].Msg != "m1" || snap.Logs[len(snap.Logs)-1].Msg != fmt.Sprintf("m%d", defaultMaxLogs) {
		t.Fatalf("溢出后应保留最新 %d 条，实际首条 %q 末条 %q",
			defaultMaxLogs, snap.Logs[0].Msg, snap.Logs[len(snap.Logs)-1].Msg)
	}
}

func TestSnapshotDeepCopy(t *testing.T) {
	b := New(10)
	b.SetTasks([]TaskView{{ID: "a", Name: "A"}})
	b.SetActive([]Active{{TaskID: "a", CurrentFile: "x"}})
	b.AddLog("00:00:00", "info", "one")
	b.AddWarning("warn-one")
	b.SetMessage("hello")
	b.SetCounts(1, 2)

	snap := b.Snapshot()
	snap.Tasks[0].Name = "changed"
	snap.Active[0].CurrentFile = "changed"
	snap.Logs[0].Msg = "changed"
	snap.Warnings[0] = "changed"
	snap.Message = "changed"
	snap.ErrorCount = 99
	snap.WarningCount = 99
	snap.Tasks = append(snap.Tasks, TaskView{ID: "b"})

	fresh := b.Snapshot()
	if fresh.Tasks[0].Name != "A" || len(fresh.Tasks) != 1 {
		t.Errorf("Tasks 被快照修改影响: %+v", fresh.Tasks)
	}
	if fresh.Active[0].CurrentFile != "x" {
		t.Errorf("Active 被快照修改影响: %+v", fresh.Active)
	}
	if fresh.Logs[0].Msg != "one" {
		t.Errorf("Logs 被快照修改影响: %+v", fresh.Logs)
	}
	if fresh.Warnings[0] != "warn-one" {
		t.Errorf("Warnings 被快照修改影响: %+v", fresh.Warnings)
	}
	if fresh.Message != "hello" || fresh.ErrorCount != 1 || fresh.WarningCount != 2 {
		t.Errorf("标量字段被快照修改影响: %+v", fresh)
	}
}

func TestEmptySnapshotJSONIsArrays(t *testing.T) {
	raw, err := json.Marshal(New(0).Snapshot())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	want := `{"tasks":[],"active":[],"logs":[],"warnings":[],"message":"","error_count":0,"warning_count":0}`
	if string(raw) != want {
		t.Fatalf("空快照 JSON\n期望: %s\n实际: %s", want, raw)
	}

	b := New(0)
	b.SetTasks(nil)
	b.SetActive(nil)
	raw, err = json.Marshal(b.Snapshot())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(raw) != want {
		t.Fatalf("SetTasks/SetActive(nil) 后 JSON\n期望: %s\n实际: %s", want, raw)
	}
}

func TestSnapshotJSONFieldNames(t *testing.T) {
	b := New(10)
	b.SetTasks([]TaskView{{
		ID: "dfk", Name: "dfk", Type: "incremental", Schedule: "02:00",
		Source: `L:\mc\dfk`, NextRun: "2026.12.8 2:00", Status: "idle",
		LastRun: "3:00:02", LastElapsed: "12.3m",
	}})
	b.SetActive([]Active{{
		TaskID: "dfk", Phase: "processing", FilesTotal: 1000, FilesDone: 120,
		BytesTotal: 123, BytesDone: 45, CurrentFile: "world/level.dat",
		ReadSpeed: 1.5, WriteSpeed: 2.5, OutputPath: "out.zip",
	}})
	b.AddLog("03:00:00", "info", "msg")
	b.AddWarning("w")
	b.SetMessage("done")
	b.SetCounts(1, 2)

	raw, err := json.Marshal(b.Snapshot())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for _, key := range []string{"tasks", "active", "logs", "warnings", "message", "error_count", "warning_count"} {
		if _, ok := top[key]; !ok {
			t.Errorf("缺少顶层字段 %q: %s", key, raw)
		}
	}
	taskKeys := []string{"id", "name", "type", "schedule", "source", "next_run", "status", "last_run", "last_elapsed"}
	activeKeys := []string{"task_id", "phase", "files_total", "files_done", "bytes_total", "bytes_done", "current_file", "read_speed", "write_speed", "output_path"}
	logKeys := []string{"time", "level", "msg"}

	var tasks []map[string]json.RawMessage
	var active []map[string]json.RawMessage
	var logs []map[string]json.RawMessage
	if err := json.Unmarshal(top["tasks"], &tasks); err != nil {
		t.Fatalf("Unmarshal tasks: %v", err)
	}
	if err := json.Unmarshal(top["active"], &active); err != nil {
		t.Fatalf("Unmarshal active: %v", err)
	}
	if err := json.Unmarshal(top["logs"], &logs); err != nil {
		t.Fatalf("Unmarshal logs: %v", err)
	}
	for _, keys := range []struct {
		name string
		obj  map[string]json.RawMessage
		keys []string
	}{
		{"tasks", tasks[0], taskKeys},
		{"active", active[0], activeKeys},
		{"logs", logs[0], logKeys},
	} {
		for _, k := range keys.keys {
			if _, ok := keys.obj[k]; !ok {
				t.Errorf("%s 缺少字段 %q", keys.name, k)
			}
		}
	}
}

func TestWarningsCap(t *testing.T) {
	b := New(10)
	for i := 0; i < maxWarnings+5; i++ {
		b.AddWarning(fmt.Sprintf("warn-%d", i))
	}
	snap := b.Snapshot()
	if len(snap.Warnings) != maxWarnings {
		t.Fatalf("警告条数 = %d, 期望 %d", len(snap.Warnings), maxWarnings)
	}
	if snap.Warnings[0] != "warn-5" {
		t.Errorf("首条警告 = %q, 期望 warn-5", snap.Warnings[0])
	}
	if last := snap.Warnings[len(snap.Warnings)-1]; last != fmt.Sprintf("warn-%d", maxWarnings+4) {
		t.Errorf("末条警告 = %q, 期望 warn-%d", last, maxWarnings+4)
	}
}

func TestSetCountsAndMessage(t *testing.T) {
	b := New(10)
	b.SetCounts(3, 4)
	b.SetMessage("本次任务结束")
	snap := b.Snapshot()
	if snap.ErrorCount != 3 || snap.WarningCount != 4 || snap.Message != "本次任务结束" {
		t.Fatalf("快照 = %+v", snap)
	}
}

func TestUpdateActiveReplacesInPlace(t *testing.T) {
	b := New(10)
	b.SetActive([]Active{
		{TaskID: "a", Phase: "scanning", FilesDone: 1},
		{TaskID: "b", Phase: "processing", FilesDone: 2},
	})

	b.UpdateActive(Active{TaskID: "a", Phase: "processing", FilesDone: 9})

	snap := b.Snapshot()
	if len(snap.Active) != 2 {
		t.Fatalf("active 条数 = %d, 期望 2: %+v", len(snap.Active), snap.Active)
	}
	if snap.Active[0].TaskID != "a" || snap.Active[0].Phase != "processing" || snap.Active[0].FilesDone != 9 {
		t.Errorf("同 TaskID 应原位替换: %+v", snap.Active[0])
	}
	if snap.Active[1].TaskID != "b" || snap.Active[1].Phase != "processing" || snap.Active[1].FilesDone != 2 {
		t.Errorf("其他任务应保持不变: %+v", snap.Active[1])
	}
}

func TestUpdateActiveAppendsWithoutDuplicates(t *testing.T) {
	b := New(10)
	b.SetActive([]Active{{TaskID: "a", FilesDone: 1}})

	b.UpdateActive(Active{TaskID: "b", FilesDone: 2})
	b.UpdateActive(Active{TaskID: "b", FilesDone: 3})

	snap := b.Snapshot()
	if len(snap.Active) != 2 {
		t.Fatalf("active 条数 = %d, 期望 2: %+v", len(snap.Active), snap.Active)
	}
	if snap.Active[0].TaskID != "a" || snap.Active[0].FilesDone != 1 {
		t.Errorf("已有任务不应被覆盖: %+v", snap.Active[0])
	}
	if snap.Active[1].TaskID != "b" || snap.Active[1].FilesDone != 3 {
		t.Errorf("新任务应追加且只保留一条: %+v", snap.Active[1])
	}
}

func TestRemoveActiveOnlyRemovesTarget(t *testing.T) {
	b := New(10)
	b.SetActive([]Active{{TaskID: "a"}, {TaskID: "b", FilesDone: 2}})

	before := b.version
	b.RemoveActive("a")

	snap := b.Snapshot()
	if len(snap.Active) != 1 || snap.Active[0].TaskID != "b" || snap.Active[0].FilesDone != 2 {
		t.Fatalf("RemoveActive 应只删除目标任务: %+v", snap.Active)
	}
	if b.version != before+1 {
		t.Fatalf("RemoveActive 命中后版本增量 = %d, 期望 1", b.version-before)
	}

	// 目标不存在时 no-op：状态与版本都不变。
	b.RemoveActive("missing")
	if b.version != before+1 {
		t.Fatalf("RemoveActive 未命中不应递增版本: %d", b.version-before)
	}
	if snap := b.Snapshot(); len(snap.Active) != 1 || snap.Active[0].TaskID != "b" {
		t.Fatalf("RemoveActive 未命中不应改变状态: %+v", snap.Active)
	}
}

func TestConcurrentUpdateActiveKeepsAllTasks(t *testing.T) {
	b := New(16)
	const goroutines = 8
	const iterations = 300

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			taskID := fmt.Sprintf("task-%d", g%2)
			for i := 0; i < iterations; i++ {
				b.UpdateActive(Active{
					TaskID:    taskID,
					Phase:     "processing",
					FilesDone: int64(g*iterations + i),
				})
				if i%10 == 0 {
					_ = b.Snapshot()
				}
			}
		}(g)
	}
	wg.Wait()

	snap := b.Snapshot()
	if len(snap.Active) != 2 {
		t.Fatalf("并发更新后 active 条数 = %d, 期望 2: %+v", len(snap.Active), snap.Active)
	}
	seen := make(map[string]bool, len(snap.Active))
	for _, item := range snap.Active {
		if item.TaskID != "task-0" && item.TaskID != "task-1" {
			t.Errorf("出现未知任务 %q", item.TaskID)
		}
		if seen[item.TaskID] {
			t.Errorf("TaskID %q 出现重复条目: %+v", item.TaskID, snap.Active)
		}
		seen[item.TaskID] = true
	}
	for _, id := range []string{"task-0", "task-1"} {
		if !seen[id] {
			t.Errorf("并发更新后缺少任务 %q: %+v", id, snap.Active)
		}
	}
}

func expectSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: 等待通知超时", what)
	}
}

func TestSubscribeAndCancel(t *testing.T) {
	b := New(10)
	ch1, cancel1 := b.Subscribe()
	ch2, cancel2 := b.Subscribe()
	defer cancel2()

	b.SetMessage("hello")
	expectSignal(t, ch1, "订阅者1")
	expectSignal(t, ch2, "订阅者2")

	// 写侧不阻塞：订阅者不读取时连续变更仍能立即返回。
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			b.AddLog("00:00:00", "info", fmt.Sprintf("m%d", i))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("连续变更被未消费的订阅者阻塞")
	}

	cancel1()
	cancel1() // 幂等

	// cancel 后 channel 已关闭；缓冲里可能还有一次合并通知，排空后必须读到关闭。
	closed := false
	for !closed {
		select {
		case _, ok := <-ch1:
			closed = !ok
		case <-time.After(2 * time.Second):
			t.Fatal("cancel 后 channel 未关闭")
		}
	}

	// 取消后继续写不 panic，且另一个订阅者仍能收到。
	b.AddWarning("after-cancel")
	select {
	case <-ch2:
	case <-time.After(2 * time.Second):
		t.Fatal("取消一个订阅者后，另一个订阅者收不到通知")
	}
}

func TestSubscribeAfterCancelNoLeak(t *testing.T) {
	b := New(10)
	ch, cancel := b.Subscribe()
	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("取消后 channel 应为关闭状态")
	}
	b.mu.Lock()
	n := len(b.subs)
	b.mu.Unlock()
	if n != 0 {
		t.Fatalf("取消后仍有 %d 个订阅者", n)
	}
}

func TestVersionIncrements(t *testing.T) {
	b := New(10)
	before := b.version
	b.AddLog("00:00:00", "info", "m")
	b.SetTasks(nil)
	b.SetActive(nil)
	b.SetMessage("m")
	b.AddWarning("w")
	b.SetCounts(1, 1)
	if got := b.version - before; got != 6 {
		t.Fatalf("版本增量 = %d, 期望 6", got)
	}
}

func TestConcurrentMutations(t *testing.T) {
	b := New(100)
	const goroutines = 8
	const iterations = 200

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			ch, cancel := b.Subscribe()
			defer cancel()
			for i := 0; i < iterations; i++ {
				switch i % 7 {
				case 0:
					b.AddLog("00:00:00", "info", fmt.Sprintf("g%d-%d", g, i))
				case 1:
					b.SetTasks([]TaskView{{ID: fmt.Sprintf("task-%d-%d", g, i)}})
				case 2:
					b.SetActive([]Active{{TaskID: "t", FilesDone: int64(i)}})
				case 3:
					b.AddWarning(fmt.Sprintf("warn-%d-%d", g, i))
				case 4:
					b.SetMessage("m")
				case 5:
					b.SetCounts(i, i)
				case 6:
					snap := b.Snapshot()
					if len(snap.Logs) > 100 {
						t.Errorf("日志超过上限: %d", len(snap.Logs))
					}
				}
				select {
				case <-ch:
				default:
				}
			}
		}(g)
	}
	wg.Wait()

	snap := b.Snapshot()
	if len(snap.Logs) != 100 {
		t.Fatalf("最终日志条数 = %d, 期望 100", len(snap.Logs))
	}
	if len(snap.Warnings) > maxWarnings {
		t.Fatalf("最终警告条数 = %d, 上限 %d", len(snap.Warnings), maxWarnings)
	}
	b.mu.Lock()
	subs := len(b.subs)
	b.mu.Unlock()
	if subs != 0 {
		t.Fatalf("并发取消后仍有 %d 个订阅者", subs)
	}
}
