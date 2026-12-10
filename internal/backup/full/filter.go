package full

import (
	"autobackup/internal/backup/filter"
	"autobackup/internal/config"
)

// filterSet 把共享过滤器适配到本包既有的 match/excludeDir 调用点。
// 过滤逻辑与错误文案全部在 internal/backup/filter，本类型只做委托，
// 避免全量与增量各自维护一套正则语义。
type filterSet struct {
	set *filter.Set
}

// compileFilters 把任务配置转换为共享规则并编译。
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
func (f *filterSet) match(relPath string) bool {
	return f.set.MatchFile(relPath)
}

// excludeDir 报告相对目录路径是否命中 exclude_dir。
func (f *filterSet) excludeDir(relDir string) bool {
	return f.set.SkipDir(relDir)
}
