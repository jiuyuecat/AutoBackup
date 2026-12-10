package volume

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		want Type
		ok   bool
	}{
		{"task_b0123456789abcdef0123456789abcdef.dblock.zip", TypeBlock, true},
		{"task_i0123456789abcdef0123456789abcdef.dindex.zip", TypeIndex, true},
		{"task_20261208_030405.dlist.zip", TypeList, true},
		{"task_20261208_030405_2.dlist.zip", TypeList, true},
		{"task.dblock.zip", TypeBlock, true}, // Classify 只按后缀分类
		{"task.dblock.zip.bak", "", false},
		{"task.zip", "", false},
		{"notes.txt", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := Classify(tc.name)
		if ok != tc.ok || got != tc.want {
			t.Errorf("Classify(%q) = (%q, %v)，期望 (%q, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestMatchTaskName(t *testing.T) {
	const (
		task    = "task01"
		block   = task + "_b0123456789abcdef0123456789abcdef.dblock.zip"
		index   = task + "_i0123456789abcdef0123456789abcdef.dindex.zip"
		list    = task + "_20261208_030405.dlist.zip"
		listSeq = task + "_20261208_030405_2.dlist.zip"
	)
	cases := []struct {
		taskID string
		name   string
		want   bool
	}{
		{task, block, true},
		{task, index, true},
		{task, list, true},
		{task, listSeq, true},
		{task, task + "_20261208_030405_10.dlist.zip", true},

		// 其他任务与相似前缀。
		{task, "task010_b0123456789abcdef0123456789abcdef.dblock.zip", false},
		{task, "other_b0123456789abcdef0123456789abcdef.dblock.zip", false},
		{task, "task0_20261208_030405.dlist.zip", false},

		// 随机标识格式不符。
		{task, task + "_b0123456789ABCDEF0123456789abcdef.dblock.zip", false},
		{task, task + "_b0123456789abcdef0123456789abcde.dblock.zip", false},
		{task, task + "_b0123456789abcdef0123456789abcdef0.dblock.zip", false},
		{task, task + "_c0123456789abcdef0123456789abcdef.dblock.zip", false},
		{task, task + "_b0123456789abcdef0123456789abcdef.dindex.zip", false},

		// dlist 时间戳/序号不符。
		{task, task + "_2026128_030405.dlist.zip", false},
		{task, task + "_20261208_03000.dlist.zip", false},
		{task, task + "_20261208_030405_.dlist.zip", false},
		{task, task + "_20261208_030405_0.dlist.zip", false},
		{task, task + "_20261208_030405_2_.dlist.zip", false},
		{task, task + "_20261208-030405.dlist.zip", false},

		// 非纯文件名与非法字符。
		{task, "dblock/" + block, false},
		{task, task + "_20261208_030405.dlist.zip/../evil", false},
		{task, task + "_20261208_030405:x.dlist.zip", false},

		{"", list, false},
		{task, "", false},
	}
	for _, tc := range cases {
		if got := MatchTaskName(tc.taskID, tc.name); got != tc.want {
			t.Errorf("MatchTaskName(%q, %q) = %v，期望 %v", tc.taskID, tc.name, got, tc.want)
		}
	}
}

func TestMatchTaskNameRegexpMetachars(t *testing.T) {
	// 任务名中的正则元字符不能影响匹配。
	const task = "task.a+b(c)"
	name := task + "_20261208_030405.dlist.zip"
	if !MatchTaskName(task, name) {
		t.Fatalf("MatchTaskName(%q, %q) = false，期望 true", task, name)
	}
	if MatchTaskName(task, "taskXa+b(c)_20261208_030405.dlist.zip") {
		t.Fatal("任务名的正则元字符不应被当作通配符")
	}
}

func TestParseDListSequence(t *testing.T) {
	const task = "task01"
	cases := []struct {
		name string
		want int
		ok   bool
	}{
		{task + "_20261208_030405.dlist.zip", 1, true},
		{task + "_20261208_030405_2.dlist.zip", 2, true},
		{task + "_20261208_030405_10.dlist.zip", 10, true},
		{task + "_20261208_030405_0.dlist.zip", 0, false},
		{task + "_20261208_030405_.dlist.zip", 0, false},
		{task + "_20261208030405.dlist.zip", 0, false},
		{"other_20261208_030405_2.dlist.zip", 0, false},
		{task + "_b0123456789abcdef0123456789abcdef.dblock.zip", 0, false},
		{task + "_20261208_030405.dlist.zip.bak", 0, false},
	}
	for _, tc := range cases {
		got, ok := ParseDListSequence(task, tc.name)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseDListSequence(%q) = (%d, %v)，期望 (%d, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestValidName(t *testing.T) {
	valid := []string{
		"task_b0123456789abcdef0123456789abcdef.dblock.zip",
		"task_20261208_030405_2.dlist.zip",
		".hidden",
		"a b.zip",
	}
	for _, name := range valid {
		if !ValidName(name) {
			t.Errorf("ValidName(%q) = false，期望 true", name)
		}
	}
	invalid := []string{
		"",
		".",
		"..",
		"../evil",
		"dblock/task_b0123456789abcdef0123456789abcdef.dblock.zip",
		`dblock\task_b0123456789abcdef0123456789abcdef.dblock.zip`,
		`C:evil.dlist.zip`,
		"task_20261208_030405.dlist.zip\x00",
		"..\\..\\windows\\system32",
	}
	for _, name := range invalid {
		if ValidName(name) {
			t.Errorf("ValidName(%q) = true，期望 false", name)
		}
	}
}

func TestSafePath(t *testing.T) {
	target := t.TempDir()

	block := "task_b0123456789abcdef0123456789abcdef.dblock.zip"
	got, err := SafePath(target, block)
	if err != nil {
		t.Fatalf("SafePath(%q) 失败: %v", block, err)
	}
	want := filepath.Join(target, DirBlocks, block)
	if got != want {
		t.Errorf("SafePath(%q) = %q，期望 %q", block, got, want)
	}

	list := "task_20261208_030405_2.dlist.zip"
	got, err = SafePath(target, list)
	if err != nil {
		t.Fatalf("SafePath(%q) 失败: %v", list, err)
	}
	if want := filepath.Join(target, list); got != want {
		t.Errorf("SafePath(%q) = %q，期望 %q", list, got, want)
	}

	for _, name := range []string{"", "..", "../evil.dlist.zip", `dblock\x.dblock.zip`, "x:y.dlist.zip"} {
		if _, err := SafePath(target, name); err == nil {
			t.Errorf("SafePath(%q) 应返回错误", name)
		}
	}
}

func TestValidateSuffixConstantsMatch(t *testing.T) {
	// 三个后缀常量必须各不相同，避免 Classify 分支互相覆盖。
	seen := map[string]bool{}
	for _, suffix := range []string{dblockSuffix, dindexSuffix, dlistSuffix} {
		if suffix == "" || seen[suffix] || !strings.HasPrefix(suffix, ".") {
			t.Errorf("后缀常量异常: %q", suffix)
		}
		seen[suffix] = true
	}
}
