package web

import (
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"autobackup/internal/fsutil"
	"autobackup/internal/state"
)

func TestSystemStatus(t *testing.T) {
	bus := state.New(20)
	bus.SetTasks([]state.TaskView{
		{ID: "alpha", Name: "Alpha", Type: "full"},
		{ID: "beta", Name: "Beta", Type: "incremental"},
		{ID: "gamma", Name: "Gamma", Type: "full"},
	})
	bus.UpdateActive(state.Active{TaskID: "alpha", Phase: "processing"})
	// 阶段初始化后速率为 0；用足够长的真实间隔喂入字节增量，
	// 让 UpdateActive 计算出可读/可写的平滑速率。
	time.Sleep(220 * time.Millisecond)
	bus.UpdateActive(state.Active{
		TaskID: "alpha", Phase: "processing", BytesDone: 1000, BytesWritten: 400,
	})
	bus.PublishResult("", []string{"警告一", "警告二"}, 0)

	startedAt := time.Now().Add(-90 * time.Second)
	s := New(Options{
		Bus:       bus,
		Version:   "V1.2.3",
		DataDir:   `D:\AutoBackupData`,
		Listen:    "0.0.0.0:8234",
		StartedAt: startedAt,
	})

	rec := doRequest(s, http.MethodGet, "/api/system")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}

	var body systemBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析 /api/system 响应失败: %v", err)
	}

	if !body.OK {
		t.Error("ok 应为 true")
	}
	if body.Version != "V1.2.3" {
		t.Errorf("version = %q，期望 V1.2.3", body.Version)
	}
	if body.Listen != "0.0.0.0:8234" {
		t.Errorf("listen = %q", body.Listen)
	}
	if body.DataDir != `D:\AutoBackupData` {
		t.Errorf("data_dir = %q", body.DataDir)
	}
	if body.StartedAt != startedAt.UTC().Format(time.RFC3339) {
		t.Errorf("started_at = %q，期望 %q", body.StartedAt, startedAt.UTC().Format(time.RFC3339))
	}
	if !strings.HasSuffix(body.StartedAt, "Z") {
		t.Errorf("started_at 应为 UTC 时间，实际 %q", body.StartedAt)
	}
	if body.UptimeSeconds < 90 || body.UptimeSeconds > 120 {
		t.Errorf("uptime_seconds = %d，期望约 90", body.UptimeSeconds)
	}
	if body.TasksTotal != 3 {
		t.Errorf("tasks_total = %d，期望 3", body.TasksTotal)
	}
	if body.ActiveTasks != 1 {
		t.Errorf("active_tasks = %d，期望 1", body.ActiveTasks)
	}
	if body.Warnings != 2 {
		t.Errorf("warnings = %d，期望 2", body.Warnings)
	}
	if body.Errors != 0 {
		t.Errorf("errors = %d，期望 0", body.Errors)
	}

	if body.GoVersion != runtime.Version() {
		t.Errorf("go_version = %q，期望 %q", body.GoVersion, runtime.Version())
	}
	if body.OS != runtime.GOOS {
		t.Errorf("os = %q，期望 %q", body.OS, runtime.GOOS)
	}
	if body.Arch != runtime.GOARCH {
		t.Errorf("arch = %q，期望 %q", body.Arch, runtime.GOARCH)
	}
	if body.NumCPU != runtime.NumCPU() || body.NumCPU < 1 {
		t.Errorf("num_cpu = %d，期望 %d", body.NumCPU, runtime.NumCPU())
	}
	if body.Goroutines < 1 {
		t.Errorf("goroutines = %d，期望至少 1", body.Goroutines)
	}
	if body.HeapSys == 0 || body.Sys == 0 {
		t.Errorf("heap_sys/sys 应为正数，实际 %d/%d", body.HeapSys, body.Sys)
	}
	if body.CPUUsage < 0 || body.CPUUsage > 1 {
		t.Errorf("cpu_usage = %f，期望 0..1", body.CPUUsage)
	}
	if body.ProcessCPUUsage < 0 || body.ProcessCPUUsage > 1 {
		t.Errorf("process_cpu_usage = %f，期望 0..1", body.ProcessCPUUsage)
	}
	if body.NetworkRxSpeed < 0 || body.NetworkTxSpeed < 0 {
		t.Errorf("network_rx_speed/network_tx_speed = %f/%f，期望 >= 0",
			body.NetworkRxSpeed, body.NetworkTxSpeed)
	}
	if body.MachineMemoryTotal == 0 || body.MachineMemoryAvailable == 0 {
		t.Errorf("机器内存应大于 0，实际 total=%d available=%d",
			body.MachineMemoryTotal, body.MachineMemoryAvailable)
	}
	if body.ProcessMemory == 0 {
		t.Error("process_memory 应大于 0")
	}
	if body.SampleIntervalMS != 1000 {
		t.Errorf("sample_interval_ms = %d，期望 1000", body.SampleIntervalMS)
	}
	if _, err := time.Parse(time.RFC3339, body.SampledAt); err != nil {
		t.Errorf("sampled_at = %q 不是 RFC3339: %v", body.SampledAt, err)
	}
	if len(body.History) != 1 {
		t.Fatalf("history 长度 = %d，首次请求期望 1", len(body.History))
	}
	if body.History[0].Time <= 0 {
		t.Errorf("history[0].time = %d，期望毫秒时间戳", body.History[0].Time)
	}
	if body.History[0].CPUUsage < 0 || body.History[0].CPUUsage > 1 {
		t.Errorf("history[0].cpu_usage = %f，期望 0..1", body.History[0].CPUUsage)
	}
	if body.History[0].ProcessMemory == 0 {
		t.Error("history[0].process_memory 应大于 0")
	}
	if body.History[0].ReadSpeed <= 0 {
		t.Errorf("history[0].read_speed = %f，期望聚合读速度 > 0", body.History[0].ReadSpeed)
	}
	if body.History[0].WriteSpeed <= 0 {
		t.Errorf("history[0].write_speed = %f，期望聚合写速度 > 0", body.History[0].WriteSpeed)
	}

	// 契约要求 snake_case 字段名与数字类型直接输出，避免前端解析差异。
	raw := rec.Body.String()
	for _, want := range []string{
		`"started_at":`,
		`"sampled_at":`,
		`"uptime_seconds":`,
		`"heap_alloc":`,
		`"cpu_usage":`,
		`"process_cpu_usage":`,
		`"network_rx_speed":`,
		`"network_tx_speed":`,
		`"read_speed":`,
		`"write_speed":`,
		`"memory_total":`,
		`"process_memory":`,
		`"sample_interval_ms":`,
		`"tasks_total":`,
		`"active_tasks":`,
		`"history":`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("响应缺少字段 %s", want)
		}
	}
}

func TestSystemHistoryRetention(t *testing.T) {
	s := New(Options{})

	t0 := time.Now()
	s.collectSystem(t0)
	first, _, _, ok := s.currentSystem()
	if !ok || len(first.History) != 0 {
		t.Fatalf("collectSystem 返回的 body 不应内嵌历史，ok=%v len=%d", ok, len(first.History))
	}

	// 6 分钟后的新采样应把 5 分钟窗口之外的旧点裁掉。
	s.collectSystem(t0.Add(6 * time.Minute))
	_, history, _, ok := s.currentSystem()
	if !ok {
		t.Fatal("currentSystem 应返回已采样的数据")
	}
	if len(history) != 1 {
		t.Fatalf("history 长度 = %d，期望裁剪后仅剩 1", len(history))
	}
	if history[0].Time != t0.Add(6*time.Minute).UnixMilli() {
		t.Errorf("history[0].time = %d，期望最新采样时间", history[0].Time)
	}
}

func TestSampleSystemNetworkSpeed(t *testing.T) {
	s := New(Options{})
	t0 := time.Unix(1000, 0)

	first := s.sampleSystem(fsutil.SystemCounters{
		MachineCPUBusyTicks:  50,
		MachineCPUTotalTicks: 100,
		NetworkBytesReceived: 1000,
		NetworkBytesSent:     500,
	}, t0)
	if first.networkRxSpeed != 0 || first.networkTxSpeed != 0 {
		t.Errorf("首次采样速率应为 0，实际 rx=%f tx=%f",
			first.networkRxSpeed, first.networkTxSpeed)
	}

	second := s.sampleSystem(fsutil.SystemCounters{
		MachineCPUBusyTicks:  550,
		MachineCPUTotalTicks: 1100,
		NetworkBytesReceived: 3000,
		NetworkBytesSent:     1500,
	}, t0.Add(2*time.Second))
	if second.networkRxSpeed != 1000 {
		t.Errorf("network_rx_speed = %f，期望 1000 字节/秒", second.networkRxSpeed)
	}
	if second.networkTxSpeed != 500 {
		t.Errorf("network_tx_speed = %f，期望 500 字节/秒", second.networkTxSpeed)
	}

	// 计数器回绕或减小时沿用上一次速率，不能输出负数或抖动。
	third := s.sampleSystem(fsutil.SystemCounters{
		MachineCPUBusyTicks:  600,
		MachineCPUTotalTicks: 1200,
		NetworkBytesReceived: 10,
		NetworkBytesSent:     5,
	}, t0.Add(3*time.Second))
	if third.networkRxSpeed != 1000 || third.networkTxSpeed != 500 {
		t.Errorf("计数器回绕后速率应沿用上一次，实际 rx=%f tx=%f",
			third.networkRxSpeed, third.networkTxSpeed)
	}
}

func TestSystemHead(t *testing.T) {
	s := newTestServer(t, nil)
	rec := doRequest(s, http.MethodHead, "/api/system")

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD 响应不应有 body，实际 %d 字节", rec.Body.Len())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Length"); got == "" || got == "0" {
		t.Errorf("HEAD 应保留 Content-Length，实际 %q", got)
	}
}

func TestSystemMethodNotAllowed(t *testing.T) {
	s := newTestServer(t, nil)
	rec := doRequest(s, http.MethodPost, "/api/system")

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d，期望 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Errorf("Allow = %q，期望 GET, HEAD", got)
	}
	if got, want := rec.Body.String(), `{"ok":false,"error":"method not allowed"}`; got != want {
		t.Errorf("响应体 = %q，期望 %q", got, want)
	}
}

func TestSystemZeroStartedAt(t *testing.T) {
	s := newTestServer(t, nil)
	rec := doRequest(s, http.MethodGet, "/api/system")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	var body systemBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析 /api/system 响应失败: %v", err)
	}
	if body.UptimeSeconds != 0 {
		t.Errorf("started_at 为零值时 uptime_seconds = %d，期望 0", body.UptimeSeconds)
	}
	if _, err := time.Parse(time.RFC3339, body.StartedAt); err != nil {
		t.Errorf("started_at = %q 不是 RFC3339: %v", body.StartedAt, err)
	}
}
