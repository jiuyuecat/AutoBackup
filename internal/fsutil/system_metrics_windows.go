//go:build windows

package fsutil

import (
	"errors"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32DLL              = windows.NewLazySystemDLL("kernel32.dll")
	psapiDLL                 = windows.NewLazySystemDLL("psapi.dll")
	procGetSystemTimes       = kernel32DLL.NewProc("GetSystemTimes")
	procGlobalMemoryStatus   = kernel32DLL.NewProc("GlobalMemoryStatusEx")
	procGetProcessMemoryInfo = psapiDLL.NewProc("GetProcessMemoryInfo")
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

type processMemoryCounters struct {
	Size                       uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
	PrivateUsage               uintptr
}

func readSystemCounters() (SystemCounters, error) {
	var counters SystemCounters

	var idle, kernel, user windows.Filetime
	ok, _, callErr := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idle)),
		uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)),
	)
	if ok == 0 {
		return counters, errors.New("GetSystemTimes 调用失败: " + callErr.Error())
	}

	idleTicks := filetimeTicks(idle)
	kernelTicks := filetimeTicks(kernel)
	userTicks := filetimeTicks(user)
	// kernel 时间包含 idle 时间。
	totalTicks := kernelTicks + userTicks
	busyTicks := uint64(0)
	if totalTicks > idleTicks {
		busyTicks = totalTicks - idleTicks
	}
	counters.MachineCPUBusyTicks = busyTicks
	counters.MachineCPUTotalTicks = totalTicks

	var creation, exit, processKernel, processUser windows.Filetime
	if err := windows.GetProcessTimes(
		windows.CurrentProcess(), &creation, &exit, &processKernel, &processUser,
	); err == nil {
		ticks := filetimeTicks(processKernel) + filetimeTicks(processUser)
		counters.ProcessCPUTime = time.Duration(ticks) * 100 * time.Nanosecond
	}

	var memory memoryStatusEx
	memory.Length = uint32(unsafe.Sizeof(memory))
	if ok, _, _ := procGlobalMemoryStatus.Call(uintptr(unsafe.Pointer(&memory))); ok != 0 {
		counters.MachineMemoryTotal = memory.TotalPhys
		counters.MachineMemoryAvailable = memory.AvailPhys
	}

	var processMemory processMemoryCounters
	processMemory.Size = uint32(unsafe.Sizeof(processMemory))
	if ok, _, _ := procGetProcessMemoryInfo.Call(
		uintptr(windows.CurrentProcess()),
		uintptr(unsafe.Pointer(&processMemory)),
		uintptr(processMemory.Size),
	); ok != 0 {
		counters.ProcessMemory = uint64(processMemory.WorkingSetSize)
	}

	readWindowsNetwork(&counters)

	return counters, nil
}

// readWindowsNetwork 汇总所有已启用非回环网卡的累计收发字节。
// GetIfTable2Ex 返回的是变长结构，NumEntries 之后的内存也属于同一块分配；
// 失败时静默跳过，网络速率缺失不应影响其他系统指标。
func readWindowsNetwork(counters *SystemCounters) {
	var table *windows.MibIfTable2
	if err := windows.GetIfTable2Ex(windows.MibIfTableNormal, &table); err != nil || table == nil {
		return
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))

	if table.NumEntries == 0 {
		return
	}
	entries := unsafe.Slice(&table.Table[0], int(table.NumEntries))
	var received, sent uint64
	for i := range entries {
		entry := &entries[i]
		if entry.Type == windows.IF_TYPE_SOFTWARE_LOOPBACK ||
			entry.OperStatus != windows.IfOperStatusUp {
			continue
		}
		received += entry.InOctets
		sent += entry.OutOctets
	}
	counters.NetworkBytesReceived = received
	counters.NetworkBytesSent = sent
}

func filetimeTicks(value windows.Filetime) uint64 {
	return uint64(value.HighDateTime)<<32 | uint64(value.LowDateTime)
}
