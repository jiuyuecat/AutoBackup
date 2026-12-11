// Package orphan 分析并清理增量任务目标目录中“索引库未记录”的卷文件。
//
// 启动对账（reconcile）只对这类文件告警、不自动处理；本包提供可复用的
// 分析与显式清理能力，供 Web API 与作业管理器调用。安全边界：
//   - 只处理目标目录布局中的普通文件（根目录、dblock/、dindex/ 的直接子
//     文件），不递归、不跟随符号链接；
//   - 本任务的正式卷要求文件名严格匹配（volume.Classify + MatchTaskName）
//     且位于正确子目录，未记录的进入 Report.Items；其他文件（其他任务卷、
//     命名不合法、放错子目录、普通文件）进入 Report.Others，只有服务端本次
//     分析列出的相对路径才会被清理；
//   - 未记录的 dlist 可能承载索引库之外的旧版本，默认拒绝清理：本次会处理
//     Items 且目录中存在未记录 dlist 时，Cleanup 直接返回 ErrProtected；调用
//     方确认风险后可用 CleanupOptions.AllowProtected 显式允许把 dlist 一并
//     隔离/删除。只处理 Others 时不受 dlist 保护约束。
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

// Type 是卷类型，取值与 remotevolume.type 的语义对应；无法识别的普通文件
// 归为 TypeOther。
type Type string

const (
	TypeList  Type = "dlist"
	TypeBlock Type = "dblock"
	TypeIndex Type = "dindex"
	TypeOther Type = "other"
)

const (
	// quarantinePrefix 是目标目录下隔离目录的前缀。
	quarantinePrefix = "orphan-"
	// legacyCorruptMarker 是旧版 repair 原地隔离坏卷时追加到文件名中的标记。
	// 这类文件是历史隔离产物，不属于“未记录卷”或“其他文件”。
	legacyCorruptMarker = ".corrupt-"
	// timeLayout 与全量任务命名一致：本地时间 YYYYMMDD_HHMMSS。
	timeLayout = "20060102_150405"

	// protectedReason 在存在未记录 dlist 时填入 Report.BlockedReason。
	protectedReason = "存在未记录的版本清单（dlist），可能是可恢复的旧版本，请先重建索引"
)

// ErrProtected 表示目录中存在索引库未记录的 dlist，清理被拒绝。
var ErrProtected = errors.New("存在索引库未记录的版本清单，请先重建索引")

// ErrNothingToClean 表示没有可清理的未记录卷。
var ErrNothingToClean = errors.New("没有可清理的未记录卷")

// Item 是目标目录中的一个文件。
//
// Rel 始终是相对目标目录的路径（"/" 分隔）：根目录文件就是文件名，
// dblock/dindex 形如 dblock/xxx.dblock.zip。清理接口按 Rel 精确匹配，
// 不接受客户端拼出来的其他路径。
type Item struct {
	Name string `json:"name"`
	Rel  string `json:"rel"`
	Type Type   `json:"type"`
	Size int64  `json:"size"`
}

// Report 是一次分析的汇总。
type Report struct {
	// Items 是按 dlist、dblock、dindex 分组的未记录本任务卷，同组内按文件名
	// 升序。ByType/TotalSize/Recoverable/BlockedReason 只统计 Items。
	Items []Item `json:"items"`
	// Others 是属于目标目录布局、但不属于本任务正式卷的位置或命名的文件
	// （其他任务卷、命名不合法、放错子目录、普通文件），按 Rel 升序。
	Others []Item `json:"others"`
	// ByType 始终包含 dlist/dblock/dindex 三个键。
	ByType        map[string]int `json:"by_type"`
	TotalSize     int64          `json:"total_size"`
	OthersSize    int64          `json:"others_size"`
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
	// Others 是 Report.Others 的相对路径，精确匹配。Names 与 Others 都为空时
	// 处理全部 Items；Others 非空且 Names 为空时只处理 Others，绝不顺带处理
	// Items；Names 非空时只处理点名的 Items，可同时带 Others。
	Others []string
	// AllowProtected 显式允许把未记录的 dlist 一并隔离/删除。默认 false 时，
	// 只要本次会处理 Items 且存在未记录 dlist 就返回 ErrProtected。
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

// Analyze 扫描目标目录，返回索引库未记录的本任务卷（Items）以及目标目录中
// 其他不属于本任务正式卷的文件（Others）。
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

	items, others, err := scanFiles(ctx, target, opts.Task.ID, recorded)
	if err != nil {
		return emptyReport(), fmt.Errorf("[%s] 分析未记录卷失败：%w", opts.Task.ID, err)
	}

	report := emptyReport()
	report.Items = items
	report.Others = others
	for _, item := range items {
		report.ByType[string(item.Type)]++
		report.TotalSize += item.Size
		if item.Type == TypeList {
			report.Recoverable++
		}
	}
	for _, item := range others {
		report.OthersSize += item.Size
	}
	if report.Recoverable > 0 {
		report.BlockedReason = protectedReason
	}
	return report, nil
}

// Cleanup 重新分析目录并隔离或删除未记录的卷文件与选定的其他文件。
//
// 选择语义：
//   - Names 与 Others 都为空：处理全部 Items（dlist 受 AllowProtected 约束）；
//   - Others 非空且 Names 为空：只处理 Others，绝不顺带处理 Items；
//   - Names 非空：只处理点名的 Items，可同时带 Others。
//
// 本次会处理 Items 且目录中存在未记录 dlist、未设置 AllowProtected 时直接
// 返回 ErrProtected，绝不处理任何文件；只处理 Others 时不受 dlist 保护约束。
// AllowProtected 为 true 时 dlist 与 dblock/dindex 按同一模式处理。没有需要
// 处理的文件（含目标目录缺失、Names/Others 全部跳过）时返回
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

	// 只有本次会处理 Items（点名 Items 或两者都为空）才受 dlist 保护约束。
	processItems := len(opts.Names) > 0 || len(opts.Others) == 0
	if processItems && report.Recoverable > 0 && !opts.AllowProtected {
		return result, ErrProtected
	}

	targets := make([]cleanTarget, 0, len(opts.Names)+len(opts.Others))
	if processItems {
		targets = append(targets, selectTargets(report.Items, opts.Names, opts.AllowProtected, &result)...)
	}
	targets = append(targets, selectOthers(report.Others, opts.Others, &result)...)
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
		Items:  make([]Item, 0),
		Others: make([]Item, 0),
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

// scanFiles 扫描目标目录布局（根目录、dblock/、dindex/），把文件分为
// “未记录的本任务正式卷”（items）与“其他文件”（others）。
//
// 正式卷必须同时满足：文件名能被 volume.Classify 识别、匹配本任务前缀、
// 且位于 volume.SubdirForVolume 给出的子目录。其他任务卷、命名不合法、
// 放错子目录的卷与普通文件都进入 others；放错目录的已记录名字也属于
// others（磁盘上的错位副本），不能因为名字已记录而忽略。
func scanFiles(ctx context.Context, target, taskID string, recorded map[string]struct{}) ([]Item, []Item, error) {
	files, err := volume.ScanFiles(target)
	if err != nil {
		return nil, nil, fmt.Errorf("扫描目标目录布局 %s 失败: %w", target, err)
	}

	items := make([]Item, 0)
	others := make([]Item, 0)
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if isLegacyCorrupt(file.Name) {
			// 旧版 repair 把坏卷原地改名为 xxx.corrupt-时间戳；它们是用户
			// 有意保留的历史产物，既不是未记录卷，也不应出现在“其他文件”。
			continue
		}
		typ, classified := classifyVolume(file.Name)
		if classified && volume.MatchTaskName(taskID, file.Name) &&
			relDir(file.Rel) == volume.SubdirForVolume(file.Name) {
			if _, ok := recorded[file.Name]; ok {
				continue
			}
			items = append(items, Item{Name: file.Name, Rel: file.Rel, Type: typ, Size: file.Size})
			continue
		}
		if !classified {
			typ = TypeOther
		}
		others = append(others, Item{Name: file.Name, Rel: file.Rel, Type: typ, Size: file.Size})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].Type != items[j].Type {
			return typeOrder(items[i].Type) < typeOrder(items[j].Type)
		}
		return items[i].Name < items[j].Name
	})
	sort.Slice(others, func(i, j int) bool { return others[i].Rel < others[j].Rel })
	return items, others, nil
}

// isLegacyCorrupt 判断文件名是否为旧版 repair 的历史隔离产物。
func isLegacyCorrupt(name string) bool {
	return strings.Contains(name, legacyCorruptMarker)
}

// classifyVolume 按文件名判断卷类型，不校验任务前缀与所在目录。
// 无法识别的名字返回 TypeOther。
func classifyVolume(name string) (Type, bool) {
	typ, ok := volume.Classify(name)
	if !ok {
		return TypeOther, false
	}
	switch typ {
	case volume.TypeList:
		return TypeList, true
	case volume.TypeBlock:
		return TypeBlock, true
	case volume.TypeIndex:
		return TypeIndex, true
	default:
		return TypeOther, false
	}
}

// relDir 返回 Rel 的父目录（"/" 分隔）；根目录文件返回空串。
func relDir(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[:i]
	}
	return ""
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

// cleanTarget 是一个待隔离/删除的文件。rel 只来自服务端本次 Analyze 的结果，
// 客户端无法注入任意路径；label 用于 Skipped 与错误信息（Items 用卷名，
// Others 用相对路径）。
type cleanTarget struct {
	rel   string
	size  int64
	label string
}

// selectTargets 根据 Names 从分析结果中挑选待处理项，并把被排除的名字
// 放入 Skipped。Names 为空时选择全部未记录卷；dlist 只有在 allowProtected
// 为 true 时才会被选中。
func selectTargets(items []Item, names []string, allowProtected bool, result *Result) []cleanTarget {
	if len(names) == 0 {
		targets := make([]cleanTarget, 0, len(items))
		for _, item := range items {
			if item.Type == TypeList && !allowProtected {
				continue
			}
			targets = append(targets, cleanTarget{rel: item.Rel, size: item.Size, label: item.Name})
		}
		return targets
	}

	byName := make(map[string]Item, len(items))
	for _, item := range items {
		byName[item.Name] = item
	}
	targets := make([]cleanTarget, 0, len(names))
	for _, name := range names {
		item, ok := byName[name]
		if !ok || (item.Type == TypeList && !allowProtected) {
			result.Skipped = append(result.Skipped, name)
			continue
		}
		delete(byName, name)
		targets = append(targets, cleanTarget{rel: item.Rel, size: item.Size, label: item.Name})
	}
	return targets
}

// selectOthers 按相对路径从分析结果中挑选待处理的 Others；未知路径直接
// 跳过，绝不拼接客户端提供的路径。
func selectOthers(others []Item, rels []string, result *Result) []cleanTarget {
	if len(rels) == 0 {
		return nil
	}
	byRel := make(map[string]Item, len(others))
	for _, item := range others {
		byRel[item.Rel] = item
	}
	targets := make([]cleanTarget, 0, len(rels))
	for _, rel := range rels {
		item, ok := byRel[rel]
		if !ok {
			result.Skipped = append(result.Skipped, rel)
			continue
		}
		delete(byRel, rel)
		targets = append(targets, cleanTarget{rel: item.Rel, size: item.Size, label: item.Rel})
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
//
// 隔离时保留相对目录结构（orphan-时间戳/dblock/xxx），需要时创建父目录；
// 删除时删除 Rel 指向的实际文件。
func (c *cleaner) run(ctx context.Context, targets []cleanTarget) error {
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		src, ok := c.sourcePath(target.rel)
		if !ok {
			c.result.Skipped = append(c.result.Skipped, target.label)
			continue
		}
		switch c.mode {
		case ModeQuarantine:
			dir, err := c.ensureQuarantineDir()
			if err != nil {
				return err
			}
			dst := filepath.Join(dir, filepath.FromSlash(target.rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return fmt.Errorf("创建隔离子目录失败 %s: %w", filepath.Dir(dst), err)
			}
			if err := os.Rename(src, dst); err != nil {
				if os.IsNotExist(err) {
					c.result.Skipped = append(c.result.Skipped, target.label)
					continue
				}
				return fmt.Errorf("隔离未记录文件 %s 失败: %w", src, err)
			}
			c.result.Quarantined++
			c.result.Bytes += target.size
		case ModeDelete:
			if err := os.Remove(src); err != nil {
				if os.IsNotExist(err) {
					c.result.Skipped = append(c.result.Skipped, target.label)
					continue
				}
				return fmt.Errorf("删除未记录文件 %s 失败: %w", src, err)
			}
			c.result.Deleted++
			c.result.Bytes += target.size
		}
	}
	return nil
}

// sourcePath 把相对路径解析为目标目录下的实际路径。rel 必须是本地相对路径，
// 任何绝对路径、.. 或空值都视为非法并跳过。
func (c *cleaner) sourcePath(rel string) (string, bool) {
	local := filepath.FromSlash(rel)
	if local == "" || !filepath.IsLocal(local) {
		return "", false
	}
	return filepath.Join(c.target, local), true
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
