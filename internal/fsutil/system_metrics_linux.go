//go:build linux

package fsutil

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func readSystemCounters() (SystemCounters, error) {
	var counters SystemCounters

	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		return counters, fmt.Errorf("读取 /proc/stat 失败: %w", err)
	}
	line, _, _ := strings.Cut(string(stat), "\n")
	fields := strings.Fields(line)
	if len(fields) < 6 || fields[0] != "cpu" {
		return counters, fmt.Errorf("/proc/stat 首行格式无效: %q", line)
	}
	values := make([]uint64, 0, 8)
	for _, field := range fields[1:] {
		if len(values) == 8 {
			break
		}
		value, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return counters, fmt.Errorf("解析 /proc/stat 失败: %w", err)
		}
		values = append(values, value)
	}
	if len(values) < 5 {
		return counters, fmt.Errorf("/proc/stat CPU 字段不足: %q", line)
	}
	var totalTicks uint64
	for _, value := range values {
		totalTicks += value
	}
	idleTicks := values[3] + values[4]
	counters.MachineCPUTotalTicks = totalTicks
	if totalTicks > idleTicks {
		counters.MachineCPUBusyTicks = totalTicks - idleTicks
	}

	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err == nil {
		seconds := usage.Utime.Sec + usage.Stime.Sec
		micros := usage.Utime.Usec + usage.Stime.Usec
		counters.ProcessCPUTime = time.Duration(seconds)*time.Second +
			time.Duration(micros)*time.Microsecond
	}

	readLinuxMemory(&counters)
	readLinuxProcessMemory(&counters)
	readLinuxNetwork(&counters)
	return counters, nil
}

func readLinuxMemory(counters *SystemCounters) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	var memFree, buffers, cached uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		value *= 1024
		switch fields[0] {
		case "MemTotal:":
			counters.MachineMemoryTotal = value
		case "MemAvailable:":
			counters.MachineMemoryAvailable = value
		case "MemFree:":
			memFree = value
		case "Buffers:":
			buffers = value
		case "Cached:":
			cached = value
		}
	}
	// 旧内核没有 MemAvailable，退回 free + buffers + cached。
	if counters.MachineMemoryAvailable == 0 {
		counters.MachineMemoryAvailable = memFree + buffers + cached
	}
}

func readLinuxProcessMemory(counters *SystemCounters) {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return
	}
	counters.ProcessMemory = pages * uint64(os.Getpagesize())
}

// readLinuxNetwork 汇总 /proc/net/dev 中所有非回环接口的累计收发字节。
// 单行解析失败只跳过该接口，避免一个异常接口让整次采样失败。
func readLinuxNetwork(counters *SystemCounters) {
	data, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue // 表头或空行
		}
		if strings.TrimSpace(name) == "lo" {
			continue
		}
		fields := strings.Fields(rest)
		// 每行 16 列：接收 8 列在前，发送 8 列在后；第 1 列是接收字节，
		// 第 9 列是发送字节。
		if len(fields) < 9 {
			continue
		}
		received, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		sent, err := strconv.ParseUint(fields[8], 10, 64)
		if err != nil {
			continue
		}
		counters.NetworkBytesReceived += received
		counters.NetworkBytesSent += sent
	}
}
