package incr

import (
	"errors"
	"testing"
)

func TestSimplifySkipWarning(t *testing.T) {
	cases := []struct {
		taskID string
		path   string
		err    error
		want   string
	}{
		{"plot", "session.lock", errors.New("read session.lock: The process cannot access the file because another process has locked a portion of the file"),
			"[plot] 跳过 session.lock：文件被其他程序占用"},
		{"", "sub/a.txt", errors.New("open a.txt: Access is denied"),
			"跳过 a.txt：没有读取权限"},
		{"t", "x", errors.New("some error"),
			"[t] 跳过 x：读取失败"},
	}
	for _, tc := range cases {
		if got := SimplifySkipWarning(tc.taskID, tc.path, tc.err); got != tc.want {
			t.Errorf("SimplifySkipWarning(%q,%q,%v) = %q, want %q", tc.taskID, tc.path, tc.err, got, tc.want)
		}
	}
}

func TestSimplifySkipWarningText(t *testing.T) {
	if got := SimplifySkipWarningText("t", "跳过文件 x: open x: Access is denied"); got != "[t] 跳过 x：没有读取权限" {
		t.Errorf("got %q", got)
	}
	if got := SimplifySkipWarningText("t", "跳过文件 x: 文件名不是合法的 UTF-8"); got != "[t] 跳过文件 x: 文件名不是合法的 UTF-8" {
		t.Errorf("业务警告应保留原文: %q", got)
	}
	// 用户实测：MC 服务器的 session.lock 被游戏进程锁定，读取时报英文
	// ERROR_SHARING_VIOLATION，推送前端应简化为一句中文短因。
	locked := `跳过文件 aeternum_heat/session.lock: 读取文件 D:\plot\aeternum_heat\session.lock 失败: read D:\plot\aeternum_heat\session.lock: The process cannot access the file because another process has locked a portion of the file.`
	if got := SimplifySkipWarningText("plot", locked); got != "[plot] 跳过 session.lock：文件被其他程序占用" {
		t.Errorf("被占用文件文案 = %q", got)
	}
}

// TestSimplifyRepairWarningText 覆盖校验/修复弹窗与通知里出现的英文重复路径，
// 断言折叠为一句中文短因；业务类警告保持原文。
func TestSimplifyRepairWarningText(t *testing.T) {
	const screenshot = `读取源文件 world/session.lock 失败: 读取文件 D:\plot\world\session.lock 失败: read D:\plot\world\session.lock: The process cannot access the file because another process has locked a portion of the file.`
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"被占用文件（用户截图）", screenshot, "跳过 session.lock：文件被其他程序占用"},
		{
			"已带跳过前缀",
			`跳过文件 world/session.lock: 读取文件 D:\plot\world\session.lock 失败: read D:\plot\world\session.lock: The process cannot access the file because another process has locked a portion of the file.`,
			"跳过 session.lock：文件被其他程序占用",
		},
		{"扫描包装", `扫描源目录: 跳过文件 a.txt: open D:\plot\a.txt: Access is denied`, "跳过 a.txt：没有读取权限"},
		{"业务-仅校验", "仅校验模式：没有修改任何卷或索引库", "仅校验模式：没有修改任何卷或索引库"},
		{"业务-块序列校验", "块序列校验失败", "块序列校验失败"},
		{
			"业务-恢复块",
			"数据卷 dblock-0001.zip 从源目录恢复 3 个块",
			"数据卷 dblock-0001.zip 从源目录恢复 3 个块",
		},
	}
	for _, tc := range cases {
		if got := SimplifyRepairWarningText(tc.raw); got != tc.want {
			t.Errorf("%s: SimplifyRepairWarningText() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
