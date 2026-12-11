package restorejob

// JobCoordinator 按任务登记作业类型，保证恢复/导出与校验/修复不会同时
// 登记到同一任务。具体实现由 app 层注入（internal/app.JobCoordinator），
// 这里只声明接口以避免包之间循环依赖。
type JobCoordinator interface {
	// TryBegin 登记 taskID 的一个 kind 类型作业；已被其他类型占用时返回 false。
	TryBegin(taskID, kind string) bool
	// End 释放 taskID 的一个登记。
	End(taskID string)
}

// coordinatorKindRestore 是本管理器在共享协调器中使用的作业类型。
const coordinatorKindRestore = "restore"
