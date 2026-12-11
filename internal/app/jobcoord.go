package app

import (
	"strings"
	"sync"
)

// JobCoordinator 按任务登记正在排队/运行的维护作业类型，保证校验/修复类
// 作业与恢复/导出类作业不会同时登记到同一任务。
//
// 修复与恢复管理器各自在提交时调用 TryBegin，在作业进入终态（完成、失败、
// 取消或管理器停止）时调用 End。同一类型允许多次登记（恢复允许同任务多个
// 排队作业），不同类型互斥。零值不可用，使用 NewJobCoordinator。
type JobCoordinator struct {
	mu   sync.Mutex
	held map[string]jobHold
}

// jobHold 是单个任务的登记状态；count 为同类型作业数。
type jobHold struct {
	kind  string
	count int
}

// NewJobCoordinator 构造空的作业协调器。
func NewJobCoordinator() *JobCoordinator {
	return &JobCoordinator{held: make(map[string]jobHold)}
}

// TryBegin 为 taskID 登记一个 kind 类型的作业。任务已被其他类型占用时返回
// false；同类型重复登记只增加计数。taskID 或 kind 为空时返回 false。
func (c *JobCoordinator) TryBegin(taskID, kind string) bool {
	taskID = strings.TrimSpace(taskID)
	kind = strings.TrimSpace(kind)
	if taskID == "" || kind == "" {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.held == nil {
		c.held = make(map[string]jobHold)
	}
	hold, ok := c.held[taskID]
	if ok && hold.kind != kind {
		return false
	}
	hold.kind = kind
	hold.count++
	c.held[taskID] = hold
	return true
}

// End 释放 taskID 的一个登记。计数归零后删除该任务，之后其他类型可以登记。
func (c *JobCoordinator) End(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	hold, ok := c.held[taskID]
	if !ok {
		return
	}
	if hold.count <= 1 {
		delete(c.held, taskID)
		return
	}
	hold.count--
	c.held[taskID] = hold
}

// Holder 返回任务当前的登记类型与计数，供诊断与测试使用。
func (c *JobCoordinator) Holder(taskID string) (kind string, count int, ok bool) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return "", 0, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	hold, ok := c.held[taskID]
	if !ok {
		return "", 0, false
	}
	return hold.kind, hold.count, true
}
