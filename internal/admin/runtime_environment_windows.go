//go:build windows

package admin

import (
	"runtime"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const runtimeWindowsIfOperStatusOperational = 5

type runtimeWindowsMemoryStatusEx struct {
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

type runtimeWindowsProcessMemoryCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

var (
	runtimeWindowsKernel32          = syscall.NewLazyDLL("kernel32.dll")
	runtimeGlobalMemoryStatusExProc = runtimeWindowsKernel32.NewProc("GlobalMemoryStatusEx")
	runtimeWindowsPsapi             = syscall.NewLazyDLL("psapi.dll")
	runtimeGetProcessMemoryInfoProc = runtimeWindowsPsapi.NewProc("GetProcessMemoryInfo")
	runtimeWindowsIphlpapi          = syscall.NewLazyDLL("iphlpapi.dll")
	runtimeGetIfTableProc           = runtimeWindowsIphlpapi.NewProc("GetIfTable")
)

func captureRuntimePlatform(containerized bool) runtimePlatformSnapshot {
	kernelVersion := runtimeWindowsKernelRelease()
	distribution := "Windows"
	if kernelVersion != "unknown" {
		distribution += " " + kernelVersion
	}
	memoryScope := "system"
	if containerized {
		memoryScope = "visible"
	}
	cpuCapacity := float64(runtime.NumCPU())
	if cpuCapacity < 0.01 {
		cpuCapacity = 1
	}
	snapshot := runtimePlatformSnapshot{
		Distribution:  distribution,
		KernelVersion: kernelVersion,
		Architecture:  runtime.GOARCH,
		CPUCapacity:   cpuCapacity,
		MemoryScope:   memoryScope,
	}
	if total, used, ok := runtimeWindowsMemory(); ok {
		snapshot.MemoryTotalBytes = runtimeInt64Value(total)
		snapshot.MemoryUsedBytes = runtimeInt64Value(used)
	}
	if processMemory, ok := runtimeWindowsProcessMemory(); ok {
		snapshot.ProcessMemoryBytes = runtimeInt64Value(processMemory)
	}
	if processCPU, ok := runtimeWindowsProcessCPUSeconds(); ok {
		snapshot.ProcessCPUSeconds = runtimeFloat64Value(processCPU)
	}
	if rx, tx, ok := runtimeWindowsNetworkBytes(); ok {
		snapshot.NetworkRxBytes = runtimeUint64Value(rx)
		snapshot.NetworkTxBytes = runtimeUint64Value(tx)
		snapshot.NetworkCounter32Bit = true
	}
	return snapshot
}

func runtimeWindowsKernelRelease() string {
	version := windows.RtlGetVersion()
	if version == nil || version.MajorVersion == 0 {
		return "unknown"
	}
	// Windows 11 仍沿用 NT 10.0 主版本，通过 BuildNumber 区分 10 与 11。
	if version.MajorVersion == 10 && version.BuildNumber >= 22000 {
		return "11"
	}
	return strconv.FormatUint(uint64(version.MajorVersion), 10)
}

func runtimeWindowsMemory() (int64, int64, bool) {
	status := runtimeWindowsMemoryStatusEx{Length: uint32(unsafe.Sizeof(runtimeWindowsMemoryStatusEx{}))}
	result, _, _ := runtimeGlobalMemoryStatusExProc.Call(uintptr(unsafe.Pointer(&status)))
	if result == 0 || status.TotalPhys == 0 {
		return 0, 0, false
	}
	available := status.AvailPhys
	if available > status.TotalPhys {
		available = status.TotalPhys
	}
	return int64(status.TotalPhys), int64(status.TotalPhys - available), true
}

func runtimeWindowsProcessMemory() (int64, bool) {
	counters := runtimeWindowsProcessMemoryCounters{CB: uint32(unsafe.Sizeof(runtimeWindowsProcessMemoryCounters{}))}
	result, _, _ := runtimeGetProcessMemoryInfoProc.Call(
		uintptr(windows.CurrentProcess()),
		uintptr(unsafe.Pointer(&counters)),
		uintptr(unsafe.Sizeof(counters)),
	)
	if result == 0 {
		return 0, false
	}
	return int64(counters.WorkingSetSize), true
}

func runtimeWindowsProcessCPUSeconds() (float64, bool) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &creation, &exit, &kernel, &user); err != nil {
		return 0, false
	}
	return float64(runtimeWindowsFiletimeTicks(kernel)+runtimeWindowsFiletimeTicks(user)) / 1e7, true
}

func runtimeWindowsFiletimeTicks(value windows.Filetime) uint64 {
	return uint64(value.HighDateTime)<<32 | uint64(value.LowDateTime)
}

func runtimeWindowsNetworkBytes() (uint64, uint64, bool) {
	var size uint32
	status, _, _ := runtimeGetIfTableProc.Call(0, uintptr(unsafe.Pointer(&size)), 0)
	if status != 0 && status != 122 {
		return 0, 0, false
	}
	headerSize := int(unsafe.Sizeof(uint32(0)))
	allocated := int(size)
	if allocated < headerSize {
		return 0, 0, false
	}
	buffer := make([]byte, allocated)
	status, _, _ = runtimeGetIfTableProc.Call(
		uintptr(unsafe.Pointer(&buffer[0])),
		uintptr(unsafe.Pointer(&size)),
		0,
	)
	if status != 0 {
		return 0, 0, false
	}
	returnedSize := int(size)
	if returnedSize < headerSize {
		return 0, 0, false
	}
	if returnedSize > allocated {
		returnedSize = allocated
	}
	entryCount := *(*uint32)(unsafe.Pointer(&buffer[0]))
	rowSize := int(unsafe.Sizeof(windows.MibIfRow{}))
	if rowSize <= 0 {
		return 0, 0, false
	}
	maxEntries := (returnedSize - headerSize) / rowSize
	if uint64(entryCount) > uint64(maxEntries) {
		entryCount = uint32(maxEntries)
	}
	if entryCount == 0 {
		return 0, 0, true
	}
	rows := unsafe.Slice((*windows.MibIfRow)(unsafe.Pointer(&buffer[headerSize])), int(entryCount))
	var received, transmitted uint64
	for index := range rows {
		row := &rows[index]
		if row.Type == windows.IF_TYPE_SOFTWARE_LOOPBACK || row.OperStatus != runtimeWindowsIfOperStatusOperational {
			continue
		}
		received += uint64(row.InOctets)
		transmitted += uint64(row.OutOctets)
	}
	runtime.KeepAlive(buffer)
	return received, transmitted, true
}
