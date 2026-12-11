package incr

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"autobackup/internal/backup/incr/volume"
)

// pendingJournal 记录“已落盘、尚未记账”的卷名，供进程被强杀后的启动对账
// 精确清理残留。写卷顺序是“文件原子改名 → 索引库事务提交”，两步之间崩溃会
// 留下磁盘有、索引库无记录的卷文件；有了 pending 清单，对账可以只删除本清单
// 列出的文件，而不必猜测目录里哪些文件属于中断的运行。
//
// 每次变更都原子重写整个 JSON 文件（同目录临时文件 + Sync + Rename），保证
// 强杀时文件要么是旧的完整内容、要么是新的完整内容。所有 IO 错误只记 warning，
// 不让备份失败：清单只是清理提示，缺少它时对账仍会按原有方式告警。
//
// taskID 或 target 为空时视为 no-op；只有 tmp 目录无法创建时才放弃记录。
type pendingJournal struct {
	path    string
	taskID  string
	warn    func(format string, args ...any)
	volumes map[string]struct{}
}

// pendingJournalFile 是 pending 清单的磁盘格式。
type pendingJournalFile struct {
	TaskID  string   `json:"task_id"`
	Volumes []string `json:"volumes"`
}

// newPendingJournal 构造 pending 清单并确保 {target}/tmp 存在。
//
// warn 为 nil 时静默；pipeline 传入 run.warn，使 IO 问题进入 Result.Warnings。
func newPendingJournal(target, taskID string, warn func(format string, args ...any)) *pendingJournal {
	j := &pendingJournal{
		taskID:  taskID,
		warn:    warn,
		volumes: make(map[string]struct{}),
	}
	if strings.TrimSpace(target) == "" || strings.TrimSpace(taskID) == "" {
		return j
	}

	tmpDir := volume.TempDir(target)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		j.warning("创建临时卷目录 %s 失败，本次运行的卷不记录 pending 清单: %v", tmpDir, err)
		return j
	}
	j.path = filepath.Join(tmpDir, taskID+".pending.json")
	return j
}

// add 记录一个已落盘但尚未记账的卷名。重复添加不会重写文件。
func (j *pendingJournal) add(name string) {
	if j == nil || j.path == "" || name == "" {
		return
	}
	if _, ok := j.volumes[name]; ok {
		return
	}
	j.volumes[name] = struct{}{}
	j.write()
}

// remove 移除已经记账的卷名；没有任何变化时不重写文件。
func (j *pendingJournal) remove(names ...string) {
	if j == nil || j.path == "" {
		return
	}
	changed := false
	for _, name := range names {
		if _, ok := j.volumes[name]; ok {
			delete(j.volumes, name)
			changed = true
		}
	}
	if changed {
		j.write()
	}
}

// clear 清空内存集合并删除清单文件。正常结束与失败清理都调用它；文件已不存在
// 不算错误。
func (j *pendingJournal) clear() {
	if j == nil || j.path == "" {
		return
	}
	j.volumes = make(map[string]struct{})
	if err := os.Remove(j.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		j.warning("删除 pending 卷清单失败 %s: %v", j.path, err)
	}
}

// write 原子写出当前卷名集合（排序、去重后的 JSON）。
func (j *pendingJournal) write() {
	names := make([]string, 0, len(j.volumes))
	for name := range j.volumes {
		names = append(names, name)
	}
	sort.Strings(names)

	data, err := json.Marshal(pendingJournalFile{TaskID: j.taskID, Volumes: names})
	if err != nil {
		j.warning("编码 pending 卷清单失败: %v", err)
		return
	}

	dir := filepath.Dir(j.path)
	// 临时文件名带 {taskID}_ 与 .tmp，崩溃遗留可由 cleanTmp/对账的临时文件
	// 清理步骤顺带删除。
	tmp, err := os.CreateTemp(dir, j.taskID+"_pending-*.tmp")
	if err != nil {
		j.warning("创建 pending 卷清单临时文件失败: %v", err)
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		j.warning("写入 pending 卷清单失败 %s: %v", tmpName, err)
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		j.warning("同步 pending 卷清单失败 %s: %v", tmpName, err)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		j.warning("关闭 pending 卷清单临时文件失败 %s: %v", tmpName, err)
		return
	}
	if err := os.Rename(tmpName, j.path); err != nil {
		_ = os.Remove(tmpName)
		j.warning("更新 pending 卷清单失败 %s: %v", j.path, err)
	}
}

// warning 通过注入的 warn 记录一条警告。
func (j *pendingJournal) warning(format string, args ...any) {
	if j.warn == nil {
		return
	}
	j.warn(format, args...)
}
