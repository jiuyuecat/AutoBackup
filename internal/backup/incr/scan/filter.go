package scan

import (
	"fmt"
	"regexp"

	"autobackup/internal/config"
)

// filterSet 是编译后的 include/exclude 正则集合。
//
// 语义与全量任务一致（docs/DEVELOPMENT.md 9.2）：正则使用“部分匹配”
// （Go regexp.MatchString 等价 Python re.search），区分大小写；匹配对象是
// 相对源目录、以 '/' 分隔的文件路径；只作用于文件，不过滤目录。
type filterSet struct {
	include []*regexp.Regexp
	exclude []*regexp.Regexp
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
		default:
			return nil, fmt.Errorf("过滤器类型无效 %q：必须是 include 或 exclude", filter.Kind)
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
