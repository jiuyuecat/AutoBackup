package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autobackup/internal/restorejob"
	"autobackup/internal/state"
)

func writeLogFile(t *testing.T, dataDir, name, content string) {
	t.Helper()
	logsDir := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatalf("创建日志目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(logsDir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("写入日志文件 %s 失败: %v", name, err)
	}
}

func requestLogs(t *testing.T, server *Server, query string) logsBody {
	t.Helper()
	rec := doJSONRequest(t, server, http.MethodGet, "/api/logs"+query, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/logs%s 状态码 = %d，响应 %s", query, rec.Code, rec.Body.String())
	}
	var body logsBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析日志响应失败: %v", err)
	}
	return body
}

func logMessages(body logsBody) []string {
	out := make([]string, 0, len(body.Logs))
	for _, entry := range body.Logs {
		out = append(out, entry.Msg)
	}
	return out
}

func TestLogsAPIReadsFilesAndFilters(t *testing.T) {
	dataDir := t.TempDir()
	writeLogFile(t, dataDir, "2026.12.7_2359.log", `# 启动时间 2026-12-07 23:59:00
# 日志文件 2026.12.7_2359.log

[23:59:58] [INFO] [alpha] 前一天开始
[23:59:59] [WARN] 旧警告

# 关闭时间 2026-12-07 23:59:59
`)
	writeLogFile(t, dataDir, "2026.12.8_1200.log", `# 启动时间 2026-12-08 12:00:00
# 日志文件 2026.12.8_1200.log

[12:00:01] [INFO] [alpha] 开始备份 C:\数据
not a log line
[12:00:02] [DEBUG] 调试信息
[12:00:03] [WARN] [alpha] 警告
[12:00:04] [ERROR] 磁盘已满
[12:00:05] [TRACE] 跟踪
[12:00:06] [INFO] 控制字符`+"\x01"+`和`+"\t"+`制表
[ 12:00:07] [INFO] 缩进错误

# 关闭时间 2026-12-08 12:30:00
`)
	writeLogFile(t, dataDir, "2026.12.8_1200_2.log", `[12:00:07] [INFO] [alpha] 同分钟第二个文件
[12:00:08] [ERROR] [beta] 后一个文件错误
`)
	// 非 .log、非法日期与非约定文件名都应被忽略。
	writeLogFile(t, dataDir, "2026.12.8_1200.txt", "[12:00:09] [INFO] 文本文件\n")
	writeLogFile(t, dataDir, "2026.2.30_1200.log", "[12:00:10] [INFO] 非法日期\n")
	writeLogFile(t, dataDir, "other.log", "[12:00:11] [INFO] 非法文件名\n")

	server := New(Options{Bus: state.New(10), DataDir: dataDir})
	body := requestLogs(t, server, "?limit=100")
	if !body.OK {
		t.Fatal("响应 ok 应为 true")
	}
	if body.Total != 10 || len(body.Logs) != 10 || body.HasMore {
		t.Fatalf("日志总数/条数/has_more = %d/%d/%v，期望 10/10/false", body.Total, len(body.Logs), body.HasMore)
	}
	wantMessages := []string{
		"[alpha] 前一天开始",
		"旧警告",
		"[alpha] 开始备份 C:\\数据",
		"调试信息",
		"[alpha] 警告",
		"磁盘已满",
		"跟踪",
		"控制字符 和 制表",
		"[alpha] 同分钟第二个文件",
		"[beta] 后一个文件错误",
	}
	if got := logMessages(body); strings.Join(got, "|") != strings.Join(wantMessages, "|") {
		t.Errorf("日志顺序 = %q，期望 %q", got, wantMessages)
	}
	wantTimes := []string{
		"23:59:58", "23:59:59", "12:00:01", "12:00:02", "12:00:03",
		"12:00:04", "12:00:05", "12:00:06", "12:00:07", "12:00:08",
	}
	for i, entry := range body.Logs {
		if entry.Time != wantTimes[i] {
			t.Errorf("第 %d 条时间 = %q，期望 %q", i+1, entry.Time, wantTimes[i])
		}
		wantDate := "2026-12-08"
		if i < 2 {
			wantDate = "2026-12-07"
		}
		if entry.Date != wantDate {
			t.Errorf("第 %d 条日期 = %q，期望 %q", i+1, entry.Date, wantDate)
		}
	}
	if body.Logs[2].Level != "info" || body.Logs[5].Level != "error" || body.Logs[4].Level != "warn" {
		t.Errorf("级别未转小写: %+v", body.Logs)
	}

	if got := requestLogs(t, server, "?level=error"); got.Total != 2 {
		t.Errorf("级别 error 总数 = %d，期望 2", got.Total)
	}
	if got := requestLogs(t, server, "?level=WARN&task=alpha"); got.Total != 1 || got.Logs[0].Msg != "[alpha] 警告" {
		t.Errorf("组合过滤结果 = %+v", got.Logs)
	}
	if got := requestLogs(t, server, "?task=alpha"); got.Total != 4 {
		t.Errorf("任务 alpha 总数 = %d，期望 4（含 [alpha] 前缀）", got.Total)
	}
	if got := requestLogs(t, server, "?task=ALPHA"); got.Total != 4 {
		t.Errorf("任务大小写不敏感总数 = %d，期望 4", got.Total)
	}
	if got := requestLogs(t, server, "?task=beta"); got.Total != 1 || got.Logs[0].Msg != "[beta] 后一个文件错误" {
		t.Errorf("任务 beta 结果 = %+v", got.Logs)
	}
	if got := requestLogs(t, server, "?task=unknown"); got.Total != 0 || len(got.Logs) != 0 || got.HasMore {
		t.Errorf("未知任务结果 = %+v", got)
	}

	// 分页从最新往旧：offset=0 是最近 3 条，offset=3 是再往前 3 条。
	first := requestLogs(t, server, "?limit=3")
	if first.Total != 10 || len(first.Logs) != 3 || !first.HasMore {
		t.Fatalf("第一页 = %+v", first)
	}
	if got := logMessages(first); strings.Join(got, "|") != "控制字符 和 制表|[alpha] 同分钟第二个文件|[beta] 后一个文件错误" {
		t.Errorf("第一页消息 = %q", got)
	}
	second := requestLogs(t, server, "?limit=3&offset=3")
	if len(second.Logs) != 3 || !second.HasMore {
		t.Fatalf("第二页 = %+v", second)
	}
	if got := logMessages(second); strings.Join(got, "|") != "[alpha] 警告|磁盘已满|跟踪" {
		t.Errorf("第二页消息 = %q", got)
	}
	last := requestLogs(t, server, "?limit=3&offset=9")
	if len(last.Logs) != 1 || last.HasMore || last.Logs[0].Msg != "[alpha] 前一天开始" {
		t.Errorf("最后一页 = %+v", last)
	}
	beyond := requestLogs(t, server, "?limit=3&offset=20")
	if len(beyond.Logs) != 0 || beyond.HasMore || beyond.Total != 10 {
		t.Errorf("超出范围分页 = %+v", beyond)
	}
	if got := requestLogs(t, server, "?limit=9999"); len(got.Logs) != 10 {
		t.Errorf("limit 超上限应截断而不是报错，条数 = %d", len(got.Logs))
	}
}

func TestLogsAPITaskFilterByIDAndName(t *testing.T) {
	env := newTaskEnv(t)
	env.createTaskWith("alpha", func(dto *taskDTO) { dto.Name = "阿尔法备份" })
	env.createTaskWith("beta", func(dto *taskDTO) { dto.Name = "贝塔备份" })

	dataDir := t.TempDir()
	writeLogFile(t, dataDir, "2026.12.8_1000.log", `[10:00:01] [INFO] [alpha] 按 ID 匹配
[10:00:02] [INFO] [阿尔法备份] 按名称匹配
[10:00:03] [INFO] [beta] 其它任务
[10:00:04] [INFO] 无任务前缀
`)
	server := New(Options{Bus: env.bus, Store: env.store, DataDir: dataDir})

	for _, query := range []string{"?task=alpha", "?task=阿尔法备份", "?task=ALPHA"} {
		body := requestLogs(t, server, query)
		if body.Total != 2 {
			t.Errorf("%s 总数 = %d，期望 2（ID 与名称）", query, body.Total)
			continue
		}
		if got := logMessages(body); strings.Join(got, "|") != "[alpha] 按 ID 匹配|[阿尔法备份] 按名称匹配" {
			t.Errorf("%s 消息 = %q", query, got)
		}
	}
	if got := requestLogs(t, server, "?task=beta"); got.Total != 1 {
		t.Errorf("任务 beta 总数 = %d，期望 1", got.Total)
	}
	if got := requestLogs(t, server, "?task=不存在的任务"); got.Total != 0 {
		t.Errorf("未知任务总数 = %d，期望 0", got.Total)
	}
}

func TestLogsAPIEmptyDataDir(t *testing.T) {
	emptyLogsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(emptyLogsDir, "logs"), 0o755); err != nil {
		t.Fatalf("创建空日志目录失败: %v", err)
	}
	cases := []struct {
		name   string
		server *Server
	}{
		{"未配置", New(Options{Bus: state.New(10)})},
		{"目录不存在", New(Options{Bus: state.New(10), DataDir: filepath.Join(t.TempDir(), "missing")})},
		{"空目录", New(Options{Bus: state.New(10), DataDir: emptyLogsDir})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, tc.server, http.MethodGet, "/api/logs", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 = %d，期望 200，响应 %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"logs":[]`) {
				t.Errorf("空结果应输出 []，实际 %s", rec.Body.String())
			}
			var body logsBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("解析响应失败: %v", err)
			}
			if body.Total != 0 || body.HasMore {
				t.Errorf("空结果 total/has_more = %d/%v，期望 0/false", body.Total, body.HasMore)
			}
		})
	}
}

func TestLogsAPIDataDirFallbackToRestore(t *testing.T) {
	dataDir := t.TempDir()
	writeLogFile(t, dataDir, "2026.12.8_1200.log", "[12:00:00] [INFO] 恢复管理器回退\n")
	manager := restorejob.New(restorejob.Options{DataDir: dataDir})
	server := New(Options{Bus: state.New(10), Restore: manager})
	body := requestLogs(t, server, "")
	if body.Total != 1 || len(body.Logs) != 1 || body.Logs[0].Msg != "恢复管理器回退" {
		t.Errorf("DataDir 回退结果 = %+v", body)
	}
}

func TestLogsAPILimits(t *testing.T) {
	t.Run("最近 10 个文件", func(t *testing.T) {
		dataDir := t.TempDir()
		for minute := 0; minute < 12; minute++ {
			name := fmt.Sprintf("2026.12.8_%02d00.log", minute)
			content := fmt.Sprintf("[%02d:00:00] [INFO] 文件 %02d\n", minute, minute)
			writeLogFile(t, dataDir, name, content)
		}
		server := New(Options{Bus: state.New(10), DataDir: dataDir})
		body := requestLogs(t, server, "?limit=100")
		if body.Total != maxLogFiles || len(body.Logs) != maxLogFiles {
			t.Fatalf("文件数限制后总数 = %d，期望 %d", body.Total, maxLogFiles)
		}
		if body.Logs[0].Msg != "文件 02" || body.Logs[len(body.Logs)-1].Msg != "文件 11" {
			t.Errorf("应只读取最近 10 个文件，首尾 = %q/%q", body.Logs[0].Msg, body.Logs[len(body.Logs)-1].Msg)
		}
	})

	t.Run("超大行跳过", func(t *testing.T) {
		dataDir := t.TempDir()
		huge := "[12:00:01] [INFO] " + strings.Repeat("x", maxLogLineBytes)
		content := "[12:00:00] [INFO] 正常一行\n" + huge + "\n[12:00:02] [INFO] 正常二行\n"
		writeLogFile(t, dataDir, "2026.12.8_1200.log", content)
		server := New(Options{Bus: state.New(10), DataDir: dataDir})
		body := requestLogs(t, server, "?limit=100")
		if body.Total != 2 {
			t.Fatalf("超大行应跳过，总数 = %d，期望 2", body.Total)
		}
		if got := logMessages(body); strings.Join(got, "|") != "正常一行|正常二行" {
			t.Errorf("超大行过滤后消息 = %q", got)
		}
	})

	t.Run("最多解析 5000 行且保留较新行", func(t *testing.T) {
		dataDir := t.TempDir()
		var builder strings.Builder
		for i := 1; i <= maxLogLines+1; i++ {
			fmt.Fprintf(&builder, "[00:00:00] [INFO] line-%04d\n", i)
		}
		writeLogFile(t, dataDir, "2026.12.8_0000.log", builder.String())
		server := New(Options{Bus: state.New(10), DataDir: dataDir})
		body := requestLogs(t, server, "?limit=1000&offset=4000")
		if body.Total != maxLogLines {
			t.Fatalf("行数上限后总数 = %d，期望 %d", body.Total, maxLogLines)
		}
		if len(body.Logs) != 1000 || body.HasMore {
			t.Fatalf("最后一批 = %d 条，has_more=%v", len(body.Logs), body.HasMore)
		}
		if body.Logs[0].Msg != "line-0002" {
			t.Errorf("最早保留行 = %q，期望 line-0002（丢弃最旧一行）", body.Logs[0].Msg)
		}
		if body.Logs[len(body.Logs)-1].Msg != "line-1001" {
			t.Errorf("最后消息 = %q，期望 line-1001", body.Logs[len(body.Logs)-1].Msg)
		}
	})
}

func TestLogsAPIInvalidParameters(t *testing.T) {
	server := New(Options{Bus: state.New(10), DataDir: t.TempDir()})
	for _, target := range []string{
		"/api/logs?limit=0",
		"/api/logs?limit=-1",
		"/api/logs?limit=abc",
		"/api/logs?offset=-1",
		"/api/logs?offset=abc",
		"/api/logs?level=verbose",
	} {
		rec := doJSONRequest(t, server, http.MethodGet, target, nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s 状态码 = %d，期望 400", target, rec.Code)
			continue
		}
		if !strings.Contains(rec.Body.String(), `"ok":false`) {
			t.Errorf("%s 响应 = %s", target, rec.Body.String())
		}
	}
	if rec := doJSONRequest(t, server, http.MethodPost, "/api/logs", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/logs 状态码 = %d，期望 405", rec.Code)
	}
}
