package fsutil

import "time"

// SystemCounters 是一次系统资源采样的累计值。CPU 使用率必须由调用方保存
// 上一次采样并计算差值，单次采样本身不包含“当前百分比”。
type SystemCounters struct {
	// MachineCPUBusyTicks 与 MachineCPUTotalTicks 是机器级累计 CPU tick。
	MachineCPUBusyTicks  uint64
	MachineCPUTotalTicks uint64
	// ProcessCPUTime 是当前进程累计占用的 CPU 时间。
	ProcessCPUTime time.Duration
	// MachineMemoryTotal / MachineMemoryAvailable 是物理内存字节数。
	MachineMemoryTotal     uint64
	MachineMemoryAvailable uint64
	// ProcessMemory 是当前进程的工作集（Windows）或常驻内存（Linux）。
	ProcessMemory uint64
	// NetworkBytesReceived / NetworkBytesSent 是所有非回环网卡合计的累计
	// 收发字节数。计数为 0 表示未采集到（例如平台不支持或读取失败）。
	NetworkBytesReceived uint64
	NetworkBytesSent     uint64
}

// ReadSystemCounters 读取当前平台的累计资源计数器。
func ReadSystemCounters() (SystemCounters, error) {
	return readSystemCounters()
}
