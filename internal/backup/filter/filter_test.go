package filter

import (
	"strings"
	"testing"
)

// ruleList 构造同一 kind 的多条规则，保持声明顺序。
func ruleList(kind Kind, patterns ...string) []Rule {
	rules := make([]Rule, 0, len(patterns))
	for _, pattern := range patterns {
		rules = append(rules, Rule{Kind: kind, Pattern: pattern})
	}
	return rules
}

func TestMatchFile(t *testing.T) {
	tests := []struct {
		name  string
		rules []Rule
		rel   string
		want  bool
	}{
		{
			name:  "无规则包含所有文件",
			rules: nil,
			rel:   "any/file.txt",
			want:  true,
		},
		{
			name:  "include 后缀匹配",
			rules: ruleList(KindInclude, `\.txt$`),
			rel:   "sub/keep.txt",
			want:  true,
		},
		{
			name:  "include 不匹配时排除",
			rules: ruleList(KindInclude, `\.txt$`),
			rel:   "sub/drop.log",
			want:  false,
		},
		{
			name:  "多条 include 为或关系",
			rules: ruleList(KindInclude, `\.txt$`, `\.log$`),
			rel:   "a/b.log",
			want:  true,
		},
		{
			name:  "多条 include 均不匹配时排除",
			rules: ruleList(KindInclude, `\.txt$`, `\.log$`),
			rel:   "a/b.bin",
			want:  false,
		},
		{
			name:  "正则为部分匹配而非整串",
			rules: ruleList(KindInclude, `keep`),
			rel:   "sub/keep.txt",
			want:  true,
		},
		{
			name:  "exclude 单独生效",
			rules: ruleList(KindExclude, `\.tmp$`),
			rel:   "sub/skip.tmp",
			want:  false,
		},
		{
			name:  "exclude 未命中时保留",
			rules: ruleList(KindExclude, `\.tmp$`),
			rel:   "sub/keep.txt",
			want:  true,
		},
		{
			name:  "include 与 exclude 同时命中时排除优先",
			rules: append(ruleList(KindInclude, `\.txt$`), ruleList(KindExclude, `^sub/`)...),
			rel:   "sub/keep.txt",
			want:  false,
		},
		{
			name:  "include 命中且 exclude 未命中时保留",
			rules: append(ruleList(KindInclude, `\.txt$`), ruleList(KindExclude, `^cache/`)...),
			rel:   "sub/keep.txt",
			want:  true,
		},
		{
			name:  "大小写敏感",
			rules: ruleList(KindInclude, `^KEEP\.TXT$`),
			rel:   "keep.txt",
			want:  false,
		},
		{
			name:  "大小写匹配时不排除",
			rules: ruleList(KindExclude, `^Cache/`),
			rel:   "cache/data.txt",
			want:  true,
		},
		{
			name:  "正则锚定嵌套相对路径",
			rules: ruleList(KindInclude, `^a/map/`),
			rel:   "a/map/inner.txt",
			want:  true,
		},
		{
			name:  "锚定规则不匹配其他层级的同名目录",
			rules: ruleList(KindInclude, `^map/`),
			rel:   "a/map/inner.txt",
			want:  false,
		},
		{
			name:  "反斜杠不做分隔符归一化",
			rules: ruleList(KindInclude, `^sub/`),
			rel:   `sub\keep.txt`,
			want:  false,
		},
		{
			name:  "反斜杠按普通字符参与正则",
			rules: ruleList(KindInclude, `^sub\\`),
			rel:   `sub\keep.txt`,
			want:  true,
		},
		{
			name:  "空 include 模式包含所有路径",
			rules: ruleList(KindInclude, ``),
			rel:   "any/file.bin",
			want:  true,
		},
		{
			name:  "空 exclude 模式排除所有路径",
			rules: ruleList(KindExclude, ``),
			rel:   "any/file.txt",
			want:  false,
		},
		{
			name:  "exclude_dir 规则不影响文件判断",
			rules: ruleList(KindExcludeDir, `^map$`),
			rel:   "map",
			want:  true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			set, err := Compile(test.rules)
			if err != nil {
				t.Fatalf("Compile 失败: %v", err)
			}
			if got := set.MatchFile(test.rel); got != test.want {
				t.Fatalf("MatchFile(%q) = %v, want %v", test.rel, got, test.want)
			}
		})
	}
}

func TestSkipDir(t *testing.T) {
	tests := []struct {
		name  string
		rules []Rule
		rel   string
		want  bool
	}{
		{
			name:  "无规则不跳过目录",
			rules: nil,
			rel:   "map",
			want:  false,
		},
		{
			name:  "根层目录命中",
			rules: ruleList(KindExcludeDir, `^map$`),
			rel:   "map",
			want:  true,
		},
		{
			name:  "根层锚定不匹配嵌套目录",
			rules: ruleList(KindExcludeDir, `^map$`),
			rel:   "a/map",
			want:  false,
		},
		{
			name:  "根层锚定不匹配子目录路径",
			rules: ruleList(KindExcludeDir, `^map$`),
			rel:   "map/nested",
			want:  false,
		},
		{
			name:  "任意层级匹配",
			rules: ruleList(KindExcludeDir, `(^|/)map$`),
			rel:   "a/map",
			want:  true,
		},
		{
			name:  "任意层级匹配不误伤前缀相同的目录",
			rules: ruleList(KindExcludeDir, `(^|/)map$`),
			rel:   "a/map2",
			want:  false,
		},
		{
			name:  "目录规则大小写敏感",
			rules: ruleList(KindExcludeDir, `^Map$`),
			rel:   "map",
			want:  false,
		},
		{
			name:  "反斜杠不做分隔符归一化",
			rules: ruleList(KindExcludeDir, `^a/map$`),
			rel:   `a\map`,
			want:  false,
		},
		{
			name:  "反斜杠按普通字符参与正则",
			rules: ruleList(KindExcludeDir, `^a\\map$`),
			rel:   `a\map`,
			want:  true,
		},
		{
			name:  "空 exclude_dir 模式匹配任意目录",
			rules: ruleList(KindExcludeDir, ``),
			rel:   "any/dir",
			want:  true,
		},
		{
			name:  "文件规则不影响目录判断",
			rules: append(ruleList(KindInclude, `\.txt$`), ruleList(KindExclude, `^map$`)...),
			rel:   "map",
			want:  false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			set, err := Compile(test.rules)
			if err != nil {
				t.Fatalf("Compile 失败: %v", err)
			}
			if got := set.SkipDir(test.rel); got != test.want {
				t.Fatalf("SkipDir(%q) = %v, want %v", test.rel, got, test.want)
			}
		})
	}
}

func TestCompileErrors(t *testing.T) {
	tests := []struct {
		name     string
		rules    []Rule
		wantText string
	}{
		{
			name:     "非法正则",
			rules:    ruleList(KindInclude, `(`),
			wantText: "过滤器正则无效",
		},
		{
			name:     "非法正则包含原始模式",
			rules:    ruleList(KindExclude, `[`),
			wantText: `过滤器正则无效 "["`,
		},
		{
			name:     "非法类型",
			rules:    []Rule{{Kind: "wild", Pattern: `.*`}},
			wantText: `过滤器类型无效 "wild"`,
		},
		{
			name:     "先校验正则再校验类型",
			rules:    []Rule{{Kind: "wild", Pattern: `(`}},
			wantText: "过滤器正则无效",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			set, err := Compile(test.rules)
			if err == nil {
				t.Fatalf("Compile(%+v) 应返回错误", test.rules)
			}
			if set != nil {
				t.Fatalf("Compile 失败时应返回 nil Set，实际 %+v", set)
			}
			if !strings.Contains(err.Error(), test.wantText) {
				t.Fatalf("错误 = %q, want 包含 %q", err, test.wantText)
			}
		})
	}
}

func TestCompileAcceptsEmptyPatterns(t *testing.T) {
	for _, kind := range []Kind{KindInclude, KindExclude, KindExcludeDir} {
		if _, err := Compile([]Rule{{Kind: kind, Pattern: ""}}); err != nil {
			t.Fatalf("kind %q 的空模式应可编译: %v", kind, err)
		}
	}
}

func TestZeroSet(t *testing.T) {
	var set Set
	if !set.MatchFile("any/file.txt") {
		t.Fatal("零值 Set 应包含所有文件")
	}
	if set.SkipDir("any/dir") {
		t.Fatal("零值 Set 不应跳过目录")
	}
}
