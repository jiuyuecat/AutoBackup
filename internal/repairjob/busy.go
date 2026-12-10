package repairjob

import "strings"

// ActiveTask 判断任务是否有排队或运行中的校验/修复/重建/清理作业。
// Web 层在删除任务前调用，避免删除作业依赖的任务配置与索引库。
func (m *Manager) ActiveTask(taskID string) bool {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.jobs {
		if entry == nil || entry.job.TaskID != taskID {
			continue
		}
		if entry.job.Status == StatusQueued || entry.job.Status == StatusRunning {
			return true
		}
	}
	return false
}
