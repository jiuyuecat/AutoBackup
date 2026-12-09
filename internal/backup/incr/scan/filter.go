package scan

import (
	"fmt"
	"regexp"

	"autobackup/internal/config"
)

// filterSet 是编译后的过滤器正则集合。
//
// include/exclude 语义与全量任务一致（docs/DEVELOPMENT.md 9.2）：正则使用
// “部分匹配”（Go regexp.MatchString 等价 Python re.search），区分大小写；
// 匹配对象是相对源目录、以 '/' 分隔的文件路径；只作用于文件，不过滤目录。
// exclude_dir 单独作用于目录：匹配对象是相对源目录、以 '/' 分隔且无结尾
// "/" 的目录路径，命中后整棵子树不扫描、不记录目录条目。
type filterSet struct {
	include     []*regexp.Regexp
	exclude     []*regexp.Regexp
	excludeDirs []*regexp.Regexp
}

// compileFilters 编译过滤规则；正则或类型非法时返回错误。
func compileFilters(filters []config.Filter) (*filterSet, error) {
	set := &filterSet{}
	for _, filter := range filters {
		re, err := regexp.Compile(filter.Pattern)
		if err != nil {
			return nil, fmt.Errorf("过滤器正则无效 %q: %w", filter.Pattern, err)
		}
		switch filter.Kind {
		case config.FilterKindInclude:
			set.include = append(set.include, re)
		case config.FilterKindExclude:
			set.exclude = append(set.exclude, re)
		case config.FilterKindExcludeDir:
			set.excludeDirs = append(set.excludeDirs, re)
		default:
			return nil, fmt.Errorf("过滤器类型无效 %q：必须是 include、exclude 或 exclude_dir", filter.Kind)
		}
	}
	return set, nil
}

// match 判断相对路径的文件是否应被备份。
//
// include 非空时必须匹配至少一条；随后任一 exclude 命中即排除（排除优先）。
func (f *filterSet) match(relPath string) bool {
	if len(f.include) > 0 {
		matched := false
		for _, re := range f.include {
			if re.MatchString(relPath) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, re := range f.exclude {
		if re.MatchString(relPath) {
			return false
		}
	}
	return true
}

// excludeDir 报告相对目录路径是否命中 exclude_dir。调用方只在处理目录
// 条目时使用；源目录根（relDir == ""）由调用方保证不检查。
func (f *filterSet) excludeDir(relDir string) bool {
	for _, re := range f.excludeDirs {
		if re.MatchString(relDir) {
			return true
		}
	}
	return false
}
