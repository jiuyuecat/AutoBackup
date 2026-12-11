package app

import "testing"

func TestJobCoordinator(t *testing.T) {
	c := NewJobCoordinator()

	if c.TryBegin("", "repair") {
		t.Fatal("空任务 ID 不应登记成功")
	}
	if c.TryBegin("task", "") {
		t.Fatal("空类型不应登记成功")
	}

	if !c.TryBegin("task", "repair") {
		t.Fatal("首次登记 repair 应成功")
	}
	if c.TryBegin("task", "restore") {
		t.Fatal("repair 持有时 restore 不应登记成功")
	}
	if !c.TryBegin("task", "repair") {
		t.Fatal("同类型重复登记应成功")
	}
	if kind, count, ok := c.Holder("task"); !ok || kind != "repair" || count != 2 {
		t.Fatalf("Holder = %q, %d, %v；期望 repair, 2, true", kind, count, ok)
	}

	// 计数未归零前仍互斥。
	c.End("task")
	if c.TryBegin("task", "restore") {
		t.Fatal("repair 仍有计数时 restore 不应登记成功")
	}

	c.End("task")
	if kind, _, ok := c.Holder("task"); ok {
		t.Fatalf("计数归零后不应保留登记，实际 kind=%q", kind)
	}
	if !c.TryBegin("task", "restore") {
		t.Fatal("释放后 restore 应登记成功")
	}

	// 释放未登记的任务与重复释放都应安全。
	c.End("missing")
	c.End("task")
	c.End("task")
	if _, _, ok := c.Holder("task"); ok {
		t.Fatal("重复 End 不应使计数变负或保留登记")
	}
}
