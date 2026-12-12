package state

import "testing"

// TestClearActivePausedRemovesPlaceholder 验证清除暂停会移除仅由
// SetActivePaused(true) 追加的占位条目（无 StartedAt、无 Phase）。
func TestClearActivePausedRemovesPlaceholder(t *testing.T) {
	b := New(10)
	b.SetActivePaused("a", true)
	if a, ok := b.ActiveByTask("a"); !ok || !a.Paused {
		t.Fatalf("置 true 应追加暂停占位条目: %+v, ok=%v", a, ok)
	}

	before := b.version
	b.ClearActivePaused("a")
	if a, ok := b.ActiveByTask("a"); ok {
		t.Fatalf("占位条目应在清除暂停时移除: %+v", a)
	}
	if got := len(b.Snapshot().Active); got != 0 {
		t.Fatalf("active 条数 = %d, 期望 0", got)
	}
	if b.version != before+1 {
		t.Fatalf("移除占位条目版本增量 = %d, 期望 1", b.version-before)
	}
}

// TestClearActivePausedKeepsRealProgress 验证有真实进度的条目只清除
// Paused，不会被误删。
func TestClearActivePausedKeepsRealProgress(t *testing.T) {
	b := New(10)
	b.UpdateActive(Active{
		TaskID:    "a",
		Phase:     "processing",
		FilesDone: 3,
		StartedAt: "2026-12-12T00:00:00Z",
	})
	b.SetActivePaused("a", true)
	b.ClearActivePaused("a")

	a, ok := b.ActiveByTask("a")
	if !ok {
		t.Fatal("真实进度条目不应被移除")
	}
	if a.Paused {
		t.Fatal("清除暂停后 Paused 应为 false")
	}
	if a.FilesDone != 3 || a.StartedAt == "" {
		t.Fatalf("真实进度字段应保持不变: %+v", a)
	}
}

// TestClearActivePausedKeepsScanProgressWithoutStartedAt 验证增量扫描阶段
// 的条目（有 Phase、无 StartedAt）属于真实进度，不能被当作占位条目删除。
func TestClearActivePausedKeepsScanProgressWithoutStartedAt(t *testing.T) {
	b := New(10)
	b.UpdateActive(Active{TaskID: "a", Phase: "scanning"})
	b.SetActivePaused("a", true)
	b.ClearActivePaused("a")

	a, ok := b.ActiveByTask("a")
	if !ok {
		t.Fatal("扫描阶段进度条目不应被移除")
	}
	if a.Paused || a.Phase != "scanning" {
		t.Fatalf("扫描阶段条目应保留且清除暂停: %+v", a)
	}
}

// TestClearActivePausedOnlyAffectsTarget 验证移除占位条目不影响其他任务。
func TestClearActivePausedOnlyAffectsTarget(t *testing.T) {
	b := New(10)
	b.SetActivePaused("a", true)
	b.SetActivePaused("b", true)

	b.ClearActivePaused("a")

	snap := b.Snapshot()
	if len(snap.Active) != 1 || snap.Active[0].TaskID != "b" || !snap.Active[0].Paused {
		t.Fatalf("应只移除目标任务 a，保留 b: %+v", snap.Active)
	}
}

// TestSetActivePausedFalseKeepsPlaceholder 记录现有语义：SetActivePaused(false)
// 只清标志、不移除占位条目；移除由 ClearActivePaused 负责。
func TestSetActivePausedFalseKeepsPlaceholder(t *testing.T) {
	b := New(10)
	b.SetActivePaused("a", true)
	b.SetActivePaused("a", false)

	a, ok := b.ActiveByTask("a")
	if !ok || a.Paused {
		t.Fatalf("SetActivePaused(false) 应保留条目并清除标志: %+v, ok=%v", a, ok)
	}
}
