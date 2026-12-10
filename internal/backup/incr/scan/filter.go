package scan

import (
	"autobackup/internal/backup/filter"
	"autobackup/internal/config"
)

// filterSet 把共享过滤器适配到本包既有的 match/excludeDir 调用点。
// 过滤逻辑与错误文案全部在 internal/backup/filter，本类型只做委托，
// 保证增量扫描与全量备份使用同一套 include/exclude/exclude_dir 语义
// （docs/DEVELOPMENT.md 9.2：与全量同一套语义）。
type filterSet struct {
	set *filter.Set
}

// compileFilters 把任务配置转换为共享规则并编译；正则或类型非法时返回错误。
func compileFilters(filters []config.Filter) (*filterSet, error) {
	rules := make([]filter.Rule, 0, len(filters))
	for _, f := range filters {
		rules = append(rules, filter.Rule{Kind: filter.Kind(f.Kind), Pattern: f.Pattern})
	}
	set, err := filter.Compile(rules)
	if err != nil {
		return nil, err
	}
	return &filterSet{set: set}, nil
}

// match 判断相对路径的文件是否应被备份。
//
// include 非空时必须匹配至少一条；随后任一 exclude 命中即排除（排除优先）。
func (f *filterSet) match(relPath string) bool {
	return f.set.MatchFile(relPath)
}

// excludeDir 报告相对目录路径是否命中 exclude_dir。调用方只在处理目录
// 条目时使用；源目录根（relDir == ""）由调用方保证不检查。
func (f *filterSet) excludeDir(relDir string) bool {
	return f.set.SkipDir(relDir)
}
