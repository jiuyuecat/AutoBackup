// Package orphan 分析并清理增量任务目标目录中“索引库未记录”的卷文件。
//
// 启动对账（reconcile）只对这类文件告警、不自动处理；本包提供可复用的
// 分析与显式清理能力，供 Web API 与作业管理器调用。安全边界：
//   - 只处理目标目录布局中的普通文件（根目录 dlist、dblock/ 下的 dblock、
//     dindex/ 下的 dindex），且文件名必须是本任务的正式卷
//     （{taskID}_ 前缀 + .dblock.zip/.dindex.zip/.dlist.zip 后缀）；
//   - 未记录的 dlist 可能承载索引库之外的旧版本，默认拒绝清理：只要目录中
//     存在未记录 dlist，Cleanup 直接返回 ErrProtected；调用方确认风险后可用
//     CleanupOptions.AllowProtected 显式允许把 dlist 一并隔离/删除。
//
// 本包不修改索引库，也不依赖 reconcile/repair，避免循环依赖。
package orphan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"autobackup/internal/backup/incr/index"
	"autobackup/internal/backup/incr/volume"
	"autobackup/internal/config"
	"autobackup/internal/logfile"
)

// Type 是卷类型，取值与 remotevolume.type 的语义对应。
type Type string

const (
	TypeList  Type = "dlist"
	TypeBlock Type = "dblock"
	TypeIndex Type = "dindex"
)

const (
	suffixList  = ".dlist.zip"
	suffixBlock = ".dblock.zip"
	suffixIndex = ".dindex.zip"

	// quarantinePrefix 是目标目录下隔离目录的前缀。
	quarantinePrefix = "orphan-"
	// timeLayout 与全量任务命名一致：本地时间 YYYYMMDD_HHMMSS。
	timeLayout = "20060102_150405"

	// protectedReason 在存在未记录 dlist 时填入 Report.BlockedReason。
	protectedReason = "存在未记录的版本清单（dlist），可能是可恢复的旧版本，请先重建索引"
)

// ErrProtected 表示目录中存在索引库未记录的 dlist，清理被拒绝。
var ErrProtected = errors.New("存在索引库未记录的版本清单，请先重建索引")

// ErrNothingToClean 表示没有可清理的未记录卷。
var ErrNothingToClean = errors.New("没有可清理的未记录卷")

// Item 是一个索引库未记录的卷文件。
type Item struct {
	Name string `json:"name"`
	Type Type   `json:"type"`
	Size int64  `json:"size"`
}

// Report 是一次分析的汇总。
type Report struct {
	// Items 按 dlist、dblock、dindex 分组，同组内按文件名升序。
	Items []Item `json:"items"`
	// ByType 始终包含 dlist/dblock/dindex 三个键。
	ByType        map[string]int `json:"by_type"`
	TotalSize     int64          `json:"total_size"`
	Recoverable   int            `json:"recoverable"`
	BlockedReason string         `json:"blocked_reason"`
}

// Options 是 Analyze 的输入。
type Options struct {
	Task config.Task
	// DB 为 nil 表示索引库不存在，此时目录中本任务的卷全部视为未记录。
	DB *index.DB
	// Log 可为 nil。
	Log *logfile.Logger
}

// CleanupMode 决定未记录卷的处置方式。
type CleanupMode string

const (
	ModeQuarantine CleanupMode = "quarantine"
	ModeDelete     CleanupMode = "delete"
)

// CleanupOptions 是 Cleanup 的输入。
type CleanupOptions struct {
	Task config.Task
	DB   *index.DB
	Mode CleanupMode
	// Names 为空表示全部未记录的卷；否则只处理列出的文件名。
	// dlist 只有在 AllowProtected 为 true 时才会被处理。
	Names []string
	// AllowProtected 显式允许把未记录的 dlist 一并隔离/删除。默认 false 时
	// 只要存在未记录 dlist 就返回 ErrProtected。
	AllowProtected bool
	// Now 可注入时钟，nil 表示 time.Now。
	Now func() time.Time
	// Log 可为 nil。
	Log *logfile.Logger
}

// Result 是一次清理的结果。
type Result struct {
	QuarantineDir string   `json:"quarantine_dir,omitempty"`
	Quarantined   int      `json:"quarantined"`
	Deleted       int      `json:"deleted"`
	Skipped       []string `json:"skipped"`
	Bytes         int64    `json:"bytes"`
}

// Analyze 扫描目标目录，返回索引库未记录的卷文件。
//
// 目标路径为空或目录不存在时返回空 Report 且不报错；目标路径不是目录
// 或任务 ID 为空时返回错误。目录中单个文件读取失败只告警并跳过。
func Analyze(ctx context.Context, opts Options) (Report, error) {
	if err := ctx.Err(); err != nil {
		return emptyReport(), err
	}

	target := opts.Task.TargetPath
	if strings.TrimSpace(target) == "" {
		return emptyReport(), nil
	}
	info, err := os.Stat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return emptyReport(), nil
		}
		return emptyReport(), fmt.Errorf("分析未记录卷失败：读取目标目录 %s 失败: %w", target, err)
	}
	if !info.IsDir() {
		return emptyReport(), fmt.Errorf("分析未记录卷失败：目标路径不是目录 %s", target)
	}
	if strings.TrimSpace(opts.Task.ID) == "" {
		return emptyReport(), errors.New("分析未记录卷失败：任务 ID 不能为空")
	}

	recorded, err := recordedNames(ctx, opts.DB)
	if err != nil {
		return emptyReport(), fmt.Errorf("[%s] 分析未记录卷失败：%w", opts.Task.ID, err)
	}

	items, err := scanItems(ctx, target, opts.Task.ID, recorded)
	if err != nil {
		return emptyReport(), fmt.Errorf("[%s] 分析未记录卷失败：%w", opts.Task.ID, err)
	}

	report := emptyReport()
	report.Items = items
	for _, item := range items {
		report.ByType[string(item.Type)]++
		report.TotalSize += item.Size
		if item.Type == TypeList {
			report.Recoverable++
		}
	}
	if report.Recoverable > 0 {
		report.BlockedReason = protectedReason
	}
	return report, nil
}

// Cleanup 重新分析目录并隔离或删除未记录的卷文件。
//
// 目录中存在未记录 dlist 且未设置 AllowProtected 时直接返回 ErrProtected，
// 绝不处理任何文件；AllowProtected 为 true 时 dlist 与 dblock/dindex 按同一
// 模式处理。没有需要处理的文件（含目标目录缺失、Names 全部跳过）时返回
// ErrNothingToClean。ctx 在处理中途取消时返回已完成部分的 Result 与
// ctx.Err()。
func Cleanup(ctx context.Context, opts CleanupOptions) (Result, error) {
	result := Result{Skipped: make([]string, 0)}
	if opts.Mode != ModeQuarantine && opts.Mode != ModeDelete {
		return result, fmt.Errorf("清理未记录卷失败：未知清理模式 %q", opts.Mode)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	report, err := Analyze(ctx, Options{Task: opts.Task, DB: opts.DB, Log: opts.Log})
	if err != nil {
		return result, err
	}
	if report.Recoverable > 0 && !opts.AllowProtected {
		return result, ErrProtected
	}

	targets := selectTargets(report.Items, opts.Names, opts.AllowProtected, &result)
	if len(targets) == 0 {
		return result, ErrNothingToClean
	}

	c := &cleaner{
		target: opts.Task.TargetPath,
		mode:   opts.Mode,
		now:    opts.Now,
		result: &result,
	}
	if c.now == nil {
		c.now = time.Now
	}
	if err := c.run(ctx, targets); err != nil {
		return result, err
	}

	if result.Quarantined+result.Deleted == 0 {
		return result, ErrNothingToClean
	}
	if opts.Log != nil {
		opts.Log.Info("未记录卷清理完成: 隔离 %d 个、删除 %d 个、跳过 %d 个，共 %d 字节",
			result.Quarantined, result.Deleted, len(result.Skipped), result.Bytes)
	}
	return result, nil
}

// emptyReport 返回带空切片与完整 ByType 键的 Report，保证 JSON 形状稳定。
func emptyReport() Report {
	return Report{
		Items: make([]Item, 0),
		ByType: map[string]int{
			string(TypeList):  0,
			string(TypeBlock): 0,
			string(TypeIndex): 0,
		},
	}
}

// recordedNames 返回索引库中的全部卷名；DB 为 nil 时返回空集合。
func recordedNames(ctx context.Context, db *index.DB) (map[string]struct{}, error) {
	names := make(map[string]struct{})
	if db == nil {
		return names, nil
	}
	volumes, err := db.ListVolumes(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("读取索引库卷列表失败: %w", err)
	}
	for i := range volumes {
		names[volumes[i].Name] = struct{}{}
	}
	return names, nil
}

// scanItems 扫描目标目录布局（根 dlist、dblock/、dindex/），收集未记录的
// 本任务卷文件。
//
// ScanLayout 只返回普通文件；文件名必须同时满足本任务前缀与三类卷后缀。
func scanItems(ctx context.Context, target, taskID string, recorded map[string]struct{}) ([]Item, error) {
	files, err := volume.ScanLayout(target)
	if err != nil {
		return nil, fmt.Errorf("扫描目标目录布局 %s 失败: %w", target, err)
	}

	items := make([]Item, 0)
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		typ, ok := classifyVolume(file.Name, taskID)
		if !ok {
			continue
		}
		if _, ok := recorded[file.Name]; ok {
			continue
		}
		items = append(items, Item{Name: file.Name, Type: typ, Size: file.Size})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].Type != items[j].Type {
			return typeOrder(items[i].Type) < typeOrder(items[j].Type)
		}
		return items[i].Name < items[j].Name
	})
	return items, nil
}

// classifyVolume 按文件名判断本任务卷类型。
func classifyVolume(name, taskID string) (Type, bool) {
	if taskID == "" || name != filepath.Base(name) {
		return "", false
	}
	if !strings.HasPrefix(name, taskID+"_") {
		return "", false
	}
	switch {
	case strings.HasSuffix(name, suffixList):
		return TypeList, true
	case strings.HasSuffix(name, suffixBlock):
		return TypeBlock, true
	case strings.HasSuffix(name, suffixIndex):
		return TypeIndex, true
	default:
		return "", false
	}
}

// typeOrder 定义 Report.Items 的类型分组顺序：dlist、dblock、dindex。
func typeOrder(t Type) int {
	switch t {
	case TypeList:
		return 0
	case TypeBlock:
		return 1
	case TypeIndex:
		return 2
	default:
		return 3
	}
}

// selectTargets 根据 Names 从分析结果中挑选待处理项，并把被排除的名字
// 放入 Skipped。Names 为空时选择全部未记录卷；dlist 只有在 allowProtected
// 为 true 时才会被选中。
func selectTargets(items []Item, names []string, allowProtected bool, result *Result) []Item {
	if len(names) == 0 {
		targets := make([]Item, 0, len(items))
		for _, item := range items {
			if item.Type == TypeList && !allowProtected {
				continue
			}
			targets = append(targets, item)
		}
		return targets
	}

	byName := make(map[string]Item, len(items))
	for _, item := range items {
		byName[item.Name] = item
	}
	targets := make([]Item, 0, len(names))
	for _, name := range names {
		item, ok := byName[name]
		if !ok || (item.Type == TypeList && !allowProtected) {
			result.Skipped = append(result.Skipped, name)
			continue
		}
		delete(byName, name)
		targets = append(targets, item)
	}
	return targets
}

type cleaner struct {
	target        string
	mode          CleanupMode
	now           func() time.Time
	result        *Result
	quarantineDir string
}

// run 逐个处理目标文件，遇到第一个无法处理的文件即返回错误。
func (c *cleaner) run(ctx context.Context, targets []Item) error {
	for _, item := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		src := volume.Path(c.target, item.Name)
		switch c.mode {
		case ModeQuarantine:
			dst, err := c.ensureQuarantineDir()
			if err != nil {
				return err
			}
			if err := os.Rename(src, filepath.Join(dst, item.Name)); err != nil {
				if os.IsNotExist(err) {
					c.result.Skipped = append(c.result.Skipped, item.Name)
					continue
				}
				return fmt.Errorf("隔离未记录卷 %s 失败: %w", src, err)
			}
			c.result.Quarantined++
			c.result.Bytes += item.Size
		case ModeDelete:
			if err := os.Remove(src); err != nil {
				if os.IsNotExist(err) {
					c.result.Skipped = append(c.result.Skipped, item.Name)
					continue
				}
				return fmt.Errorf("删除未记录卷 %s 失败: %w", src, err)
			}
			c.result.Deleted++
			c.result.Bytes += item.Size
		}
	}
	return nil
}

// ensureQuarantineDir 惰性创建隔离目录；同一秒内已存在时追加 _2、_3…
func (c *cleaner) ensureQuarantineDir() (string, error) {
	if c.quarantineDir != "" {
		return c.quarantineDir, nil
	}
	base := filepath.Join(c.target, quarantinePrefix+c.now().Format(timeLayout))
	for i := 1; ; i++ {
		dir := base
		if i > 1 {
			dir = fmt.Sprintf("%s_%d", base, i)
		}
		err := os.Mkdir(dir, 0o755)
		if err == nil {
			c.quarantineDir = dir
			// 立即写回，保证中途失败/取消时已完成的隔离仍能被调用方定位。
			c.result.QuarantineDir = dir
			return dir, nil
		}
		if !os.IsExist(err) {
			return "", fmt.Errorf("创建隔离目录 %s 失败: %w", dir, err)
		}
	}
}
