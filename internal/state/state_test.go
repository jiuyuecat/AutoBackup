package state

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

// setActiveForTest 在测试中整体替换 active；生产代码请使用 UpdateActive/RemoveActive。
func setActiveForTest(b *Bus, active []Active) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.active = cloneActive(active)
	b.speedSamples = make(map[string]activeSpeedSample)
	b.notifyLocked()
}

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
	setActiveForTest(b, []Active{{TaskID: "a", CurrentFile: "x"}})
	b.AddLog("00:00:00", "info", "one")
	b.PublishResult("hello", []string{"warn-one", "warn-two"}, 1)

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
	if fresh.Message != "hello" || fresh.ErrorCount != 1 || fresh.WarningCount != 3 {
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
	setActiveForTest(b, nil)
	raw, err = json.Marshal(b.Snapshot())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(raw) != want {
		t.Fatalf("SetTasks/清空 active 后 JSON\n期望: %s\n实际: %s", want, raw)
	}
}

func TestSnapshotJSONFieldNames(t *testing.T) {
	b := New(10)
	b.SetTasks([]TaskView{{
		ID: "dfk", Name: "dfk", Type: "incremental", Schedule: "02:00",
		Source: `L:\mc\dfk`, NextRun: "2026.12.8 2:00", Status: "idle",
		LastRun: "3:00:02", LastElapsed: "12.3m",
	}})
	setActiveForTest(b, []Active{{
		TaskID: "dfk", Phase: "processing", FilesTotal: 1000, FilesDone: 120,
		BytesTotal: 123, BytesDone: 45, CurrentFile: "world/level.dat",
		ReadSpeed: 1.5, WriteSpeed: 2.5, OutputPath: "out.zip",
	}})
	b.AddLog("03:00:00", "info", "msg")
	b.PublishResult("done", []string{"w", "w2"}, 1)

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
	activeKeys := []string{"task_id", "phase", "files_total", "files_done", "bytes_total", "bytes_done", "current_file", "read_speed", "write_speed", "output_path", "started_at"}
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
	warnings := make([]string, 0, maxWarnings+5)
	for i := 0; i < maxWarnings+5; i++ {
		warnings = append(warnings, fmt.Sprintf("warn-%d", i))
	}
	b.PublishResult("结束", warnings, 0)
	snap := b.Snapshot()
	if len(snap.Warnings) != maxWarnings {
		t.Fatalf("警告条数 = %d, 期望 %d", len(snap.Warnings), maxWarnings)
	}
	if snap.Warnings[0] != "warn-6" {
		t.Errorf("首条警告 = %q, 期望 warn-6", snap.Warnings[0])
	}
	if last := snap.Warnings[len(snap.Warnings)-1]; last != "结束" {
		t.Errorf("末条警告 = %q, 期望摘要「结束」（环形淘汰保留最新）", last)
	}
}

func TestUpdateActiveReplacesInPlace(t *testing.T) {
	b := New(10)
	setActiveForTest(b, []Active{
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
	setActiveForTest(b, []Active{{TaskID: "a", FilesDone: 1}})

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
	setActiveForTest(b, []Active{{TaskID: "a"}, {TaskID: "b", FilesDone: 2}})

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

	b.PublishResult("hello", nil, 0)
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
	b.PublishResult("after-cancel", []string{"after-cancel"}, 0)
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
	setActiveForTest(b, nil)
	b.PublishResult("m", []string{"w"}, 1)
	if got := b.version - before; got != 4 {
		t.Fatalf("版本增量 = %d, 期望 4", got)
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
					setActiveForTest(b, []Active{{TaskID: "t", FilesDone: int64(i)}})
				case 3:
					b.PublishResult("m", []string{fmt.Sprintf("warn-%d-%d", g, i)}, i%3)
				case 4:
					b.PublishResult("m", nil, 0)
				case 5:
					b.PublishResult("", nil, i%100)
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

// TestUpdateActiveComputesSpeeds 验证读/写速率按进度增量计算并做平滑，
// 阶段变化时重置采样。
func TestUpdateActiveComputesSpeeds(t *testing.T) {
	b := New(10)
	now := time.Unix(1_700_000_000, 0)
	b.now = func() time.Time { return now }

	activeOf := func() Active {
		for _, item := range b.Snapshot().Active {
			if item.TaskID == "t" {
				return item
			}
		}
		t.Fatal("未找到 active")
		return Active{}
	}

	b.UpdateActive(Active{TaskID: "t", Phase: "processing"})
	if got := activeOf(); got.ReadSpeed != 0 || got.WriteSpeed != 0 {
		t.Fatalf("首次采样速度应为 0: %+v", got)
	}

	now = now.Add(time.Second)
	b.UpdateActive(Active{TaskID: "t", Phase: "processing", BytesDone: 1000, BytesWritten: 200})
	got := activeOf()
	if got.ReadSpeed != 1000 || got.WriteSpeed != 200 {
		t.Fatalf("1 秒增量速度 = %.1f/%.1f, want 1000/200", got.ReadSpeed, got.WriteSpeed)
	}

	now = now.Add(time.Second)
	b.UpdateActive(Active{TaskID: "t", Phase: "processing", BytesDone: 3000, BytesWritten: 600})
	got = activeOf()
	wantRead := 0.6*1000 + 0.4*2000
	wantWrite := 0.6*200 + 0.4*400
	if got.ReadSpeed != wantRead || got.WriteSpeed != wantWrite {
		t.Fatalf("平滑速度 = %.1f/%.1f, want %.1f/%.1f",
			got.ReadSpeed, got.WriteSpeed, wantRead, wantWrite)
	}

	// 间隔不足最小采样窗口时沿用上次速度。
	now = now.Add(50 * time.Millisecond)
	b.UpdateActive(Active{TaskID: "t", Phase: "processing", BytesDone: 5000, BytesWritten: 1000})
	if got = activeOf(); got.ReadSpeed != wantRead {
		t.Fatalf("短间隔后速度 = %.1f, want %.1f", got.ReadSpeed, wantRead)
	}

	// 阶段变化时速率归零。
	now = now.Add(time.Second)
	b.UpdateActive(Active{TaskID: "t", Phase: "finalizing"})
	if got = activeOf(); got.ReadSpeed != 0 || got.WriteSpeed != 0 {
		t.Fatalf("阶段变化后速度 = %.1f/%.1f, want 0/0", got.ReadSpeed, got.WriteSpeed)
	}
}

// TestActiveByTask 验证按任务读取 active 不影响其他任务，且返回值是副本。
func TestActiveByTask(t *testing.T) {
	b := New(10)
	setActiveForTest(b, []Active{
		{TaskID: "a", Phase: "restoring", FilesDone: 3},
		{TaskID: "b", Phase: "processing", FilesDone: 7},
	})

	got, ok := b.ActiveByTask("a")
	if !ok || got.TaskID != "a" || got.Phase != "restoring" || got.FilesDone != 3 {
		t.Fatalf("ActiveByTask(a) = %+v/%v", got, ok)
	}
	got.FilesDone = 99
	if again, _ := b.ActiveByTask("a"); again.FilesDone != 3 {
		t.Fatalf("ActiveByTask 返回值应隔离内部状态: %+v", again)
	}
	if _, ok := b.ActiveByTask("missing"); ok {
		t.Fatal("不存在的任务应返回 false")
	}
	snap := b.Snapshot()
	if len(snap.Active) != 2 || snap.Active[1].TaskID != "b" || snap.Active[1].FilesDone != 7 {
		t.Fatalf("其他任务条目不应对被影响: %+v", snap.Active)
	}
}

// TestPublishResult 验证结束摘要只写一次、警告跨调用去重并设置计数。
func TestPublishResult(t *testing.T) {
	b := New(10)
	b.PublishResult("[task] 完成", []string{"w1", "w1", " ", "w2"}, 2)

	snap := b.Snapshot()
	if snap.Message != "[task] 完成" {
		t.Fatalf("message = %q", snap.Message)
	}
	// warningCount 等于列表条数：w1、w2 与摘要 [task] 完成 各一条。
	if snap.ErrorCount != 2 || snap.WarningCount != 3 {
		t.Fatalf("counts = %d/%d, want 2/3", snap.ErrorCount, snap.WarningCount)
	}
	if len(snap.Warnings) != 3 || snap.Warnings[0] != "w1" || snap.Warnings[1] != "w2" || snap.Warnings[2] != "[task] 完成" {
		t.Fatalf("warnings = %v", snap.Warnings)
	}

	// 跨调用也按内容去重：流式警告已入 Bus 时，结束摘要不会重复推送。
	b.PublishResult("[task] 失败", []string{"w1"}, 1)
	snap = b.Snapshot()
	if snap.WarningCount != 4 || snap.ErrorCount != 1 {
		t.Fatalf("第二次 counts = %d/%d, want 1/4", snap.ErrorCount, snap.WarningCount)
	}
	if len(snap.Warnings) != 4 {
		t.Fatalf("重复警告不应追加，但新摘要应入列: %v", snap.Warnings)
	}

	b.PublishResult("no warnings", nil, -1)
	snap = b.Snapshot()
	if snap.WarningCount != 5 || snap.ErrorCount != 0 {
		t.Fatalf("空结果 counts = %d/%d, want 0/5", snap.ErrorCount, snap.WarningCount)
	}
}

// TestPublishResultMessageEntersWarnings 验证结束摘要作为一条普通通知
// 进入 warnings 列表，且 toast 字段 message 保持独立。
func TestPublishResultMessageEntersWarnings(t *testing.T) {
	b := New(10)
	const summary = "[dfk] 完成 — 120 files, 用时 0.2m, D:\\backup\\dfk_xxx.zip"
	b.PublishResult(summary, nil, 0)

	snap := b.Snapshot()
	if snap.Message != summary {
		t.Fatalf("message = %q, want %q（toast 字段应保留原文）", snap.Message, summary)
	}
	if len(snap.Warnings) != 1 || snap.Warnings[0] != summary {
		t.Fatalf("摘要未进入通知列表: %v", snap.Warnings)
	}
	if snap.WarningCount != 1 {
		t.Fatalf("warning_count = %d, want 1（warningCount 即列表条数）", snap.WarningCount)
	}
	if snap.ErrorCount != 0 {
		t.Fatalf("error_count = %d, want 0（摘要不应影响错误计数）", snap.ErrorCount)
	}
}

// TestPublishResultMessageDedup 验证摘要按内容去重：重复摘要不重复追加，
// 且摘要与 warnings 中已有条目相同时也不重复。
func TestPublishResultMessageDedup(t *testing.T) {
	b := New(10)
	const summary = "[dfk] 完成"

	b.PublishResult(summary, nil, 0)
	b.PublishResult(summary, nil, 0)
	b.PublishResult(summary, nil, 0)
	if snap := b.Snapshot(); len(snap.Warnings) != 1 {
		t.Fatalf("重复摘要不应重复追加: %v", snap.Warnings)
	}

	// 摘要与流式警告内容相同：只保留先到达的那条。
	b2 := New(10)
	b2.AddWarning(summary)
	b2.PublishResult(summary, nil, 0)
	if snap := b2.Snapshot(); len(snap.Warnings) != 1 || snap.Warnings[0] != summary {
		t.Fatalf("摘要与已有警告重复: %v", snap.Warnings)
	}

	// 摘要出现在 warnings 参数里：与 message 合并后只追加一条。
	b3 := New(10)
	b3.PublishResult(summary, []string{summary}, 0)
	if snap := b3.Snapshot(); len(snap.Warnings) != 1 || snap.Warnings[0] != summary {
		t.Fatalf("warnings 中的摘要应只追加一次: %v", snap.Warnings)
	}
}

// TestPublishResultEmptyMessageNotAppended 验证空 message 不追加通知，
// toast 字段为空，且不影响既有 warnings。
func TestPublishResultEmptyMessageNotAppended(t *testing.T) {
	b := New(10)
	b.PublishResult("", nil, 0)
	snap := b.Snapshot()
	if len(snap.Warnings) != 0 || snap.WarningCount != 0 {
		t.Fatalf("空 message 不应追加通知: %v / %d", snap.Warnings, snap.WarningCount)
	}
	if snap.Message != "" {
		t.Fatalf("空 message 的 toast 字段应为空: %q", snap.Message)
	}

	b.AddWarning("已有警告")
	b.PublishResult("   ", nil, 0)
	snap = b.Snapshot()
	if len(snap.Warnings) != 1 || snap.Warnings[0] != "已有警告" {
		t.Fatalf("空白 message 不应追加且不影响既有警告: %v", snap.Warnings)
	}
}

// TestPublishResultMessageCleared 验证 ClearWarnings 后摘要与 warnings 一并清空，
// toast 状态也回到干净（无需额外改动）。
func TestPublishResultMessageCleared(t *testing.T) {
	b := New(10)
	b.PublishResult("[dfk] 完成", []string{"警告一"}, 1)
	if snap := b.Snapshot(); len(snap.Warnings) != 2 || snap.Message == "" {
		t.Fatalf("前置状态异常: %+v", snap)
	}

	b.ClearWarnings()
	snap := b.Snapshot()
	if len(snap.Warnings) != 0 || snap.WarningCount != 0 || snap.ErrorCount != 0 || snap.Message != "" {
		t.Fatalf("ClearWarnings 后应全部清空: %+v", snap)
	}
}

// TestPublishResultMessageMixedOrder 验证 message 与 warnings 混合时的
// 顺序与去重规则：warnings 按传入顺序先追加，摘要随后追加（去重后），
// 淘汰在列表头部、尾部为最新。
func TestPublishResultMessageMixedOrder(t *testing.T) {
	b := New(10)
	// 同一批调用：warnings 按传入顺序先入列，摘要作为新条目最后入列；
	// 重复项与空项被跳过。
	b.PublishResult("summary-A", []string{"w1", "w2", "w1", " "}, 3)
	snap := b.Snapshot()
	want := []string{"w1", "w2", "summary-A"}
	if len(snap.Warnings) != len(want) {
		t.Fatalf("混合通知条数 = %d, want %d: %v", len(snap.Warnings), len(want), snap.Warnings)
	}
	for i := range want {
		if snap.Warnings[i] != want[i] {
			t.Errorf("warnings[%d] = %q, want %q", i, snap.Warnings[i], want[i])
		}
	}
	if snap.WarningCount != 3 || snap.ErrorCount != 3 {
		t.Fatalf("counts = %d/%d, want 3/3", snap.ErrorCount, snap.WarningCount)
	}

	// 后续不同摘要追加到末尾；重复旧摘要不再出现。
	b.PublishResult("summary-B", []string{"w3"}, 0)
	b.PublishResult("summary-A", nil, 0)
	snap = b.Snapshot()
	want = []string{"w1", "w2", "summary-A", "w3", "summary-B"}
	if len(snap.Warnings) != len(want) {
		t.Fatalf("追加后条数 = %d, want %d: %v", len(snap.Warnings), len(want), snap.Warnings)
	}
	for i := range want {
		if snap.Warnings[i] != want[i] {
			t.Errorf("追加后 warnings[%d] = %q, want %q", i, snap.Warnings[i], want[i])
		}
	}
	if snap.Message != "summary-A" {
		t.Fatalf("toast 字段应为最近一次 message: %q", snap.Message)
	}
}

func TestAddWarningAndClear(t *testing.T) {
	b := New(10)
	ch, cancel := b.Subscribe()
	defer cancel()

	b.AddWarning("  [task] 跳过 session.lock：文件被其他程序占用  ")
	expectSignal(t, ch, "AddWarning")
	b.AddWarning("[task] 跳过 session.lock：文件被其他程序占用") // 重复，不应追加
	b.AddWarning(" [task] 跳过 other.txt：没有读取权限 ")

	snap := b.Snapshot()
	if len(snap.Warnings) != 2 || snap.WarningCount != 2 {
		t.Fatalf("warnings = %v, count = %d", snap.Warnings, snap.WarningCount)
	}
	if snap.Warnings[0] != "[task] 跳过 session.lock：文件被其他程序占用" {
		t.Fatalf("AddWarning 应 trim 空白: %q", snap.Warnings[0])
	}
	if snap.Message != "" || snap.ErrorCount != 0 {
		t.Fatalf("AddWarning 不应改写 message/error_count: %+v", snap)
	}

	// 结束摘要使用已推送的警告时不会造成重复；摘要本身作为新条目入列。
	b.PublishResult("[task] 完成", snap.Warnings, 0)
	after := b.Snapshot()
	if len(after.Warnings) != 3 || after.WarningCount != 3 {
		t.Fatalf("流式警告不重复、摘要应入列: %v / %d", after.Warnings, after.WarningCount)
	}

	b.ClearWarnings()
	expectSignal(t, ch, "ClearWarnings")
	after = b.Snapshot()
	if len(after.Warnings) != 0 || after.WarningCount != 0 || after.Message != "" {
		t.Fatalf("ClearWarnings 后应清空: %+v", after)
	}
}
