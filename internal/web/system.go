package web

import (
	"context"
	"net/http"
	"runtime"
	"time"

	"autobackup/internal/fsutil"
)

const (
	systemSampleInterval = time.Second
	systemHistoryWindow  = 5 * time.Minute
)

// systemHistoryPoint 是系统状态历史中的一个采样点，字段名与前端图表对应。
type systemHistoryPoint struct {
	Time            int64   `json:"time"`
	CPUUsage        float64 `json:"cpu_usage"`
	ProcessCPUUsage float64 `json:"process_cpu_usage"`
	ProcessMemory   uint64  `json:"process_memory"`
	HeapAlloc       uint64  `json:"heap_alloc"`
	NetworkRxSpeed  float64 `json:"network_rx_speed"`
	NetworkTxSpeed  float64 `json:"network_tx_speed"`
	ReadSpeed       float64 `json:"read_speed"`
	WriteSpeed      float64 `json:"write_speed"`
}

// systemBody 是 /api/system 的响应结构，供前端系统状态页展示只读运行信息。
type systemBody struct {
	OK                     bool                 `json:"ok"`
	Version                string               `json:"version"`
	StartedAt              string               `json:"started_at"`
	SampledAt              string               `json:"sampled_at"`
	UptimeSeconds          int64                `json:"uptime_seconds"`
	DataDir                string               `json:"data_dir"`
	Listen                 string               `json:"listen"`
	GoVersion              string               `json:"go_version"`
	OS                     string               `json:"os"`
	Arch                   string               `json:"arch"`
	NumCPU                 int                  `json:"num_cpu"`
	Goroutines             int                  `json:"goroutines"`
	HeapAlloc              uint64               `json:"heap_alloc"`
	HeapSys                uint64               `json:"heap_sys"`
	Sys                    uint64               `json:"sys"`
	CPUUsage               float64              `json:"cpu_usage"`
	ProcessCPUUsage        float64              `json:"process_cpu_usage"`
	NetworkRxSpeed         float64              `json:"network_rx_speed"`
	NetworkTxSpeed         float64              `json:"network_tx_speed"`
	MachineMemoryTotal     uint64               `json:"memory_total"`
	MachineMemoryAvailable uint64               `json:"memory_available"`
	ProcessMemory          uint64               `json:"process_memory"`
	SampleIntervalMS       int                  `json:"sample_interval_ms"`
	TasksTotal             int                  `json:"tasks_total"`
	ActiveTasks            int                  `json:"active_tasks"`
	Warnings               int                  `json:"warnings"`
	Errors                 int                  `json:"errors"`
	History                []systemHistoryPoint `json:"history"`
}

// StartSystemSampling 启动后台采样循环。它只启动一次，并在进程退出时随 ctx 结束。
// 采样独立于 WebUI 请求，浏览器切到后台或关闭页面时仍会持续填充最近 5 分钟历史。
func (s *Server) StartSystemSampling(ctx context.Context) {
	s.systemStartOnce.Do(func() {
		s.collectSystem(time.Now())
		go func() {
			ticker := time.NewTicker(systemSampleInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case now := <-ticker.C:
					s.collectSystem(now)
				}
			}
		}()
	})
}

// handleSystem 输出进程、机器资源与运行时概况。数据全部来自只读查询，
// 不触发任何作业；历史点由后台采样循环维护。
func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET, HEAD")
		return
	}

	body, history, latestAt, ok := s.currentSystem()
	if !ok || time.Since(latestAt) > 2*systemSampleInterval {
		body = s.collectSystem(time.Now())
		_, history, _, _ = s.currentSystem()
	}
	body.History = history
	writeJSON(w, r, http.StatusOK, body)
}

// collectSystem 采集一次完整指标并写入最新值与 5 分钟历史。
func (s *Server) collectSystem(now time.Time) systemBody {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	snap := s.bus.Snapshot()

	counters, _ := fsutil.ReadSystemCounters()
	sample := s.sampleSystem(counters, now)
	processMemory := counters.ProcessMemory
	if processMemory == 0 {
		processMemory = mem.Sys
	}
	var readSpeed float64
	var writeSpeed float64
	for _, active := range snap.Active {
		readSpeed += active.ReadSpeed
		writeSpeed += active.WriteSpeed
	}

	// 零值表示启动时间未知：started_at 仍输出合法的零时刻，uptime 归零，
	// 避免 time.Since 对零时刻溢出成无意义的大数。
	var uptime int64
	if !s.startedAt.IsZero() {
		uptime = int64(time.Since(s.startedAt) / time.Second)
		if uptime < 0 {
			uptime = 0
		}
	}

	body := systemBody{
		OK:                     true,
		Version:                s.version,
		StartedAt:              s.startedAt.UTC().Format(time.RFC3339),
		SampledAt:              now.UTC().Format(time.RFC3339),
		UptimeSeconds:          uptime,
		DataDir:                s.dataDir,
		Listen:                 s.listen,
		GoVersion:              runtime.Version(),
		OS:                     runtime.GOOS,
		Arch:                   runtime.GOARCH,
		NumCPU:                 runtime.NumCPU(),
		Goroutines:             runtime.NumGoroutine(),
		HeapAlloc:              mem.HeapAlloc,
		HeapSys:                mem.HeapSys,
		Sys:                    mem.Sys,
		CPUUsage:               sample.cpuUsage,
		ProcessCPUUsage:        sample.processCPUUsage,
		NetworkRxSpeed:         sample.networkRxSpeed,
		NetworkTxSpeed:         sample.networkTxSpeed,
		MachineMemoryTotal:     counters.MachineMemoryTotal,
		MachineMemoryAvailable: counters.MachineMemoryAvailable,
		ProcessMemory:          processMemory,
		SampleIntervalMS:       int(systemSampleInterval / time.Millisecond),
		TasksTotal:             len(snap.Tasks),
		ActiveTasks:            len(snap.Active),
		Warnings:               snap.WarningCount,
		Errors:                 snap.ErrorCount,
	}
	point := systemHistoryPoint{
		Time:            now.UnixMilli(),
		CPUUsage:        sample.cpuUsage,
		ProcessCPUUsage: sample.processCPUUsage,
		ProcessMemory:   processMemory,
		HeapAlloc:       mem.HeapAlloc,
		NetworkRxSpeed:  sample.networkRxSpeed,
		NetworkTxSpeed:  sample.networkTxSpeed,
		ReadSpeed:       readSpeed,
		WriteSpeed:      writeSpeed,
	}

	s.systemMu.Lock()
	s.systemLatest = &body
	s.systemLatestAt = now
	cutoff := now.Add(-systemHistoryWindow).UnixMilli()
	kept := s.systemHistory[:0]
	for _, item := range s.systemHistory {
		if item.Time >= cutoff {
			kept = append(kept, item)
		}
	}
	s.systemHistory = append(kept, point)
	s.systemMu.Unlock()

	return body
}

func (s *Server) currentSystem() (systemBody, []systemHistoryPoint, time.Time, bool) {
	s.systemMu.Lock()
	defer s.systemMu.Unlock()
	if s.systemLatest == nil {
		return systemBody{}, nil, time.Time{}, false
	}
	history := append([]systemHistoryPoint(nil), s.systemHistory...)
	return *s.systemLatest, history, s.systemLatestAt, true
}

// systemSample 是一次采样计算出的瞬时指标：CPU 使用率为 0..1，
// 网络速率为字节/秒。
type systemSample struct {
	cpuUsage        float64
	processCPUUsage float64
	networkRxSpeed  float64
	networkTxSpeed  float64
}

// sampleSystem 保存上一采样点并计算机器级/进程级 CPU 使用率与网络速率。
// CPU 过短采样间隔返回上一次结果，避免多个客户端同时请求时基线抖动；
// 网络计数器回绕或减小时同样沿用上一次速率，首次采样速率为 0。
func (s *Server) sampleSystem(counters fsutil.SystemCounters, now time.Time) systemSample {
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()

	previous := s.lastMetrics
	previousAt := s.lastMetricsAt
	s.lastMetrics = counters
	s.lastMetricsAt = now

	result := systemSample{
		cpuUsage:        s.lastCPUUsage,
		processCPUUsage: s.lastProcessCPUUsage,
		networkRxSpeed:  s.lastNetworkRxSpeed,
		networkTxSpeed:  s.lastNetworkTxSpeed,
	}
	if previousAt.IsZero() {
		return systemSample{}
	}
	elapsed := now.Sub(previousAt)
	if elapsed <= 0 {
		return result
	}

	seconds := elapsed.Seconds()
	if counters.NetworkBytesReceived >= previous.NetworkBytesReceived {
		result.networkRxSpeed = float64(counters.NetworkBytesReceived-previous.NetworkBytesReceived) / seconds
	}
	if counters.NetworkBytesSent >= previous.NetworkBytesSent {
		result.networkTxSpeed = float64(counters.NetworkBytesSent-previous.NetworkBytesSent) / seconds
	}

	if elapsed >= 250*time.Millisecond &&
		counters.MachineCPUTotalTicks > previous.MachineCPUTotalTicks {
		totalDelta := counters.MachineCPUTotalTicks - previous.MachineCPUTotalTicks
		machine := 0.0
		if counters.MachineCPUBusyTicks >= previous.MachineCPUBusyTicks {
			busyDelta := counters.MachineCPUBusyTicks - previous.MachineCPUBusyTicks
			machine = float64(busyDelta) / float64(totalDelta)
		}

		process := 0.0
		if counters.ProcessCPUTime > previous.ProcessCPUTime {
			cpuDelta := (counters.ProcessCPUTime - previous.ProcessCPUTime).Seconds()
			process = cpuDelta / (seconds * float64(runtime.NumCPU()))
		}

		result.cpuUsage = clamp01(machine)
		result.processCPUUsage = clamp01(process)
	}

	s.lastCPUUsage = result.cpuUsage
	s.lastProcessCPUUsage = result.processCPUUsage
	s.lastNetworkRxSpeed = result.networkRxSpeed
	s.lastNetworkTxSpeed = result.networkTxSpeed
	return result
}

func clamp01(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}
