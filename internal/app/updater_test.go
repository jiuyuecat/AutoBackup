package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseUpdaterArgs(t *testing.T) {
	pid, newExe, targetExe, err := parseUpdaterArgs("1234|/tmp/autobackup-new|/opt/autobackup")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if pid != 1234 || newExe != "/tmp/autobackup-new" || targetExe != "/opt/autobackup" {
		t.Fatalf("解析结果 = %d/%q/%q", pid, newExe, targetExe)
	}

	// Windows 路径含盘符与反斜杠，分隔符只有 |，不应被误切。
	pid, newExe, targetExe, err = parseUpdaterArgs(`42|C:\app\tmp\autobackup-new.exe|C:\app\autobackup.exe`)
	if err != nil {
		t.Fatalf("Windows 路径解析失败: %v", err)
	}
	if pid != 42 || newExe != `C:\app\tmp\autobackup-new.exe` || targetExe != `C:\app\autobackup.exe` {
		t.Fatalf("Windows 解析结果 = %d/%q/%q", pid, newExe, targetExe)
	}
}

func TestParseUpdaterArgsInvalid(t *testing.T) {
	cases := []string{
		"",
		"123",
		"123|only-two",
		"abc|a|b",
		"0|a|b",
		"-5|a|b",
		"123||b",
		"123|a|",
	}
	for _, raw := range cases {
		if _, _, _, err := parseUpdaterArgs(raw); err == nil {
			t.Errorf("parseUpdaterArgs(%q) 期望报错", raw)
		}
	}
}

// TestRunUpdaterReplacesAndStarts 用替身模拟“旧进程已退出”，验证替换、
// 启动与临时目录清理。
func TestRunUpdaterReplacesAndStarts(t *testing.T) {
	dir := t.TempDir()
	tmpDir := filepath.Join(dir, updaterTmpDirName)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("创建 tmp 失败: %v", err)
	}
	newExe := filepath.Join(tmpDir, "autobackup-new")
	if err := os.WriteFile(newExe, []byte("new"), 0o755); err != nil {
		t.Fatalf("写新程序失败: %v", err)
	}
	target := filepath.Join(dir, "autobackup")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatalf("写旧程序失败: %v", err)
	}

	oldAlive := updaterProcessAlive
	updaterProcessAlive = func(int) bool { return false }
	t.Cleanup(func() { updaterProcessAlive = oldAlive })

	var started string
	oldStart := updaterStartProcess
	updaterStartProcess = func(path string, _ []string, _ *os.ProcAttr) error {
		started = path
		return nil
	}
	t.Cleanup(func() { updaterStartProcess = oldStart })

	oldTimeout, oldInterval := updaterWaitTimeout, updaterPollInterval
	updaterWaitTimeout, updaterPollInterval = 50*time.Millisecond, time.Millisecond
	t.Cleanup(func() { updaterWaitTimeout, updaterPollInterval = oldTimeout, oldInterval })

	code := RunUpdater("99|" + newExe + "|" + target)
	if code != 0 {
		t.Fatalf("退出码 = %d，期望 0", code)
	}
	if started != target {
		t.Errorf("启动路径 = %q，期望 %q", started, target)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("读取替换后程序失败: %v", err)
	}
	if string(data) != "new" {
		t.Errorf("目标内容 = %q", data)
	}
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Errorf("tmp 目录应被清理，err = %v", err)
	}
}

// TestRunUpdaterTimeout 验证旧进程一直存活时放弃替换并返回非 0。
func TestRunUpdaterTimeout(t *testing.T) {
	dir := t.TempDir()
	newExe := filepath.Join(dir, "autobackup-new")
	if err := os.WriteFile(newExe, []byte("new"), 0o755); err != nil {
		t.Fatalf("写新程序失败: %v", err)
	}

	oldAlive := updaterProcessAlive
	updaterProcessAlive = func(int) bool { return true }
	t.Cleanup(func() { updaterProcessAlive = oldAlive })

	oldTimeout, oldInterval := updaterWaitTimeout, updaterPollInterval
	updaterWaitTimeout, updaterPollInterval = 10*time.Millisecond, time.Millisecond
	t.Cleanup(func() { updaterWaitTimeout, updaterPollInterval = oldTimeout, oldInterval })

	if code := RunUpdater("99|" + newExe + "|" + filepath.Join(dir, "autobackup")); code == 0 {
		t.Fatal("超时应返回非 0")
	}
	if _, err := os.Stat(newExe); !os.IsNotExist(err) {
		t.Errorf("超时后应清理新程序，err = %v", err)
	}
}

func TestRunUpdaterBadArgs(t *testing.T) {
	if code := RunUpdater("bad"); code == 0 {
		t.Fatal("参数非法应返回非 0")
	}
}
