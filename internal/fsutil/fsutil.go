// Package fsutil 收敛 AutoBackup 的全部平台差异：元数据读取与恢复、文件锁、
// 长路径、目录同步、文件系统根与文件名校验。
//
// 包外代码不得 import syscall，也不得用 runtime.GOOS 判断平台；需要平台行为时
// 调用本包在 build tag 文件中实现的同一套接口。当前支持 linux 与 windows。
package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Meta 是平台无关的文件元数据快照，用于写入清单与索引库。
//
// 平台不支持的字段写 0/空串，保证同一份 Meta 的 JSON 编码稳定，便于计算
// meta_hash。
type Meta struct {
	Type       string `json:"type"` // "file" | "dir" | "symlink"
	Size       int64  `json:"size"`
	MtimeNS    int64  `json:"mtime_ns"`
	Mode       uint32 `json:"mode"`  // Unix 权限位；Windows 只读近似(0444/0644)
	Attrs      uint32 `json:"attrs"` // Windows 文件属性；Unix 为 0
	UID        uint32 `json:"uid"`
	GID        uint32 `json:"gid"`
	LinkTarget string `json:"link_target"`
}

// ErrLocked 表示锁已被其他持有者占用。
var ErrLocked = errors.New("文件锁已被其他进程或任务占用")

// Lock 是跨平台的非阻塞独占文件锁。
//
// Unlock 与 Close 都是幂等的；Close 之后再次 Lock 会返回错误。
type Lock interface {
	Lock() error
	Unlock() error
	Close() error
}

// Stat 返回路径的 lstat 元数据，不跟随符号链接。
//
// 符号链接的 LinkTarget 读取失败时不视为错误（置空），由恢复流程报告。
func Stat(path string) (Meta, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return Meta{}, fmt.Errorf("读取文件元数据失败 %s: %w", path, err)
	}

	m := Meta{
		Size:    fi.Size(),
		MtimeNS: fi.ModTime().UnixNano(),
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		m.Type = "symlink"
		if target, err := os.Readlink(path); err == nil {
			m.LinkTarget = target
		}
	case fi.IsDir():
		m.Type = "dir"
	default:
		m.Type = "file"
	}

	if err := fillMeta(path, fi, &m); err != nil {
		return Meta{}, err
	}
	return m, nil
}

// ApplyMeta 尽力恢复元数据，返回告警列表而不中断调用方。
//
// 文件不存在或权限不足时返回告警；符号链接只按 LinkTarget 重建，权限/属主/
// 时间属于链接目标，不在本函数处理。调用方不知道备份来源系统时（例如全量
// zip 恢复）使用本函数，uid/gid 为 0/0 仍按“未提供”处理。
func ApplyMeta(path string, meta Meta) []error {
	return ApplyMetaWithSource(path, meta, "")
}

// ApplyMetaWithSource 与 ApplyMeta 相同，但传入备份的来源系统。
//
// Linux 目标上，来源为 linux 时 uid/gid=0/0 表示源文件本来就是 root:root，
// 非 root 恢复必须报告“属主未恢复”；来源为 windows 或未知时维持原有行为。
func ApplyMetaWithSource(path string, meta Meta, sourceOS string) []error {
	fi, err := os.Lstat(path)
	if err != nil {
		return []error{fmt.Errorf("恢复元数据失败 %s: %w", path, err)}
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	return applyMeta(path, meta, sourceOS)
}

// caseSensitivityCacheLimit 限制大小写敏感探测缓存的条目数。键按“卷/设备 +
// 目录”区分，备份/恢复遍历大量目录时条目会持续增长，必须设上限。
const caseSensitivityCacheLimit = 512

// caseSensitivityCache 按“卷/设备 + 目录”缓存探测结果，避免对同一目录反复
// 写探针，同时不会把逐目录的大小写敏感特性误合并。
//
// 采用“满则清空”策略而非 LRU：探测结果只影响路径比较的保守/精确程度，
// 清空后重新探测即可，正确性不受影响；这样避免在每次探测时维护链表。
type caseSensitivityCache struct {
	mu      sync.Mutex
	entries map[string]bool
}

var caseSensitivityMemo = &caseSensitivityCache{entries: make(map[string]bool, caseSensitivityCacheLimit)}

func (c *caseSensitivityCache) load(key string) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	value, ok := c.entries[key]
	return value, ok
}

func (c *caseSensitivityCache) store(key string, value bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= caseSensitivityCacheLimit {
		// 清空而不是逐条淘汰：map 重新分配后仍保持 O(1)，且不会因长尾目录
		// 长期占满缓存。
		c.entries = make(map[string]bool, caseSensitivityCacheLimit)
	}
	c.entries[key] = value
}

// len 返回当前缓存条目数，仅用于测试断言容量上限。
func (c *caseSensitivityCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// CaseInsensitiveFS 用临时探测文件判断 dir 所在文件系统是否区分大小写。
//
// 探测失败或目录不可写时按区分大小写处理（保守策略，不会误合并路径）。
// 成功探测的结果按卷/设备 + 目录缓存；探测失败不缓存，避免权限/只读状态
// 变化后长期误判。Windows 通常返回 true；Linux ext4/xfs 等通常返回 false。
func CaseInsensitiveFS(dir string) bool {
	key, cacheable := caseSensitivityKey(dir)
	if cacheable {
		if value, ok := caseSensitivityMemo.load(key); ok {
			return value
		}
	}
	value, probed := probeCaseInsensitiveFS(dir)
	if cacheable && probed {
		caseSensitivityMemo.store(key, value)
	}
	return value
}

func probeCaseInsensitiveFS(dir string) (bool, bool) {
	file, err := os.CreateTemp(dir, ".autobackup-case-AbCd-*")
	if err != nil {
		return false, false
	}
	path := file.Name()
	_ = file.Close()
	defer func() { _ = os.Remove(path) }()

	base := filepath.Base(path)
	lower := strings.ToLower(base)
	if lower == base {
		return false, true
	}
	_, err = os.Lstat(filepath.Join(dir, lower))
	return err == nil, true
}

// openLockFile 创建锁文件及其父目录（Unix 权限 0700/0600），不自动加锁。
func openLockFile(path string) (*os.File, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("创建锁文件目录失败 %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开锁文件失败 %s: %w", path, err)
	}
	return f, nil
}
