// Package filter 提供全量与增量备份共享的文件/目录过滤规则。
//
// 语义与 reference/autobackup/core/engine.py 及 docs/DEVELOPMENT.md 第 8、9.2
// 节一致：
//
//   - include/exclude 是 Go 正则，按“部分匹配”（regexp.MatchString，等价
//     Python re.search）作用于文件相对路径；区分大小写。
//   - 相对路径以 "/" 分隔、无前导分隔符。本包不做分隔符或大小写归一化，
//     调用方必须传入该形式；传入 "\" 时按普通字符参与正则匹配。
//   - include 非空时文件必须匹配至少一条 include；随后任一 exclude 命中即
//     排除，即“先 include 后 exclude，exclude 优先”。
//   - include/exclude 只作用于文件，不影响目录的遍历与记录。
//   - exclude_dir 只作用于目录，命中的目录整棵子树由调用方跳过；匹配对象是
//     以 "/" 分隔、无结尾 "/" 的相对目录路径，同样区分大小写。源目录根
//     （空字符串）由调用方保证不查询。
//
// Set 在 Compile 之后只读，可被多个 goroutine 并发使用。
package filter

import (
	"fmt"
	"regexp"
)

// Kind 是过滤规则类型，取值与 config.Filter.Kind 的持久化字符串一致，
// 由调用方把 config.Filter 转换为 Rule。
type Kind string

const (
	KindInclude    Kind = "include"
	KindExclude    Kind = "exclude"
	KindExcludeDir Kind = "exclude_dir"
)

// Rule 是一条未编译的过滤规则。
type Rule struct {
	Kind    Kind
	Pattern string
}

// Set 是编译后的规则集合。零值等价于“无规则”：所有文件都包含、没有目录被跳过。
type Set struct {
	include     []*regexp.Regexp
	exclude     []*regexp.Regexp
	excludeDirs []*regexp.Regexp
}

// Compile 编译规则；正则或类型非法时返回错误。
//
// 校验顺序与历史实现保持一致：先编译正则，再判断类型。因此同一条规则同时
// 存在非法正则和非法类型时，返回的是正则错误。
func Compile(rules []Rule) (*Set, error) {
	set := &Set{}
	for _, rule := range rules {
		re, err := regexp.Compile(rule.Pattern)
		if err != nil {
			return nil, fmt.Errorf("过滤器正则无效 %q: %w", rule.Pattern, err)
		}
		switch rule.Kind {
		case KindInclude:
			set.include = append(set.include, re)
		case KindExclude:
			set.exclude = append(set.exclude, re)
		case KindExcludeDir:
			set.excludeDirs = append(set.excludeDirs, re)
		default:
			return nil, fmt.Errorf("过滤器类型无效 %q：必须是 include、exclude 或 exclude_dir", rule.Kind)
		}
	}
	return set, nil
}

// MatchFile 报告相对路径的文件是否应被备份。
//
// include 非空时必须匹配至少一条；随后任一 exclude 命中即排除（排除优先）。
// 空模式（""）编译后匹配任意字符串，与 Python/Go 正则语义一致。
func (s *Set) MatchFile(relPath string) bool {
	if len(s.include) > 0 {
		matched := false
		for _, re := range s.include {
			if re.MatchString(relPath) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, re := range s.exclude {
		if re.MatchString(relPath) {
			return false
		}
	}
	return true
}

// SkipDir 报告相对目录路径是否命中 exclude_dir，命中时调用方应跳过整棵子树。
//
// 调用方只在处理目录条目时使用；源目录根（relDir == ""）由调用方保证不检查。
func (s *Set) SkipDir(relDir string) bool {
	for _, re := range s.excludeDirs {
		if re.MatchString(relDir) {
			return true
		}
	}
	return false
}
