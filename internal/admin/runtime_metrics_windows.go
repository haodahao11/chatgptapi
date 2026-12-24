//go:build windows

package admin

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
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
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	globalMemoryStatusExProc = kernel32.NewProc("GlobalMemoryStatusEx")
	psapi                    = syscall.NewLazyDLL("psapi.dll")
	getProcessMemoryInfoProc = psapi.NewProc("GetProcessMemoryInfo")
)

func systemRuntimeMetrics(fallback int64) (int64, *float64, *float64) {
	processBytes := fallback
	processPercent := (*float64)(nil)
	systemPercent := (*float64)(nil)

	status := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if result, _, _ := globalMemoryStatusExProc.Call(uintptr(unsafe.Pointer(&status))); result != 0 && status.TotalPhys > 0 {
		value := float64(status.MemoryLoad)
		systemPercent = &value
		counters := processMemoryCounters{CB: uint32(unsafe.Sizeof(processMemoryCounters{}))}
		handle, _ := windows.GetCurrentProcess()
		if result, _, _ := getProcessMemoryInfoProc.Call(uintptr(handle), uintptr(unsafe.Pointer(&counters)), uintptr(unsafe.Sizeof(counters))); result != 0 {
			processBytes = int64(counters.WorkingSetSize)
			percent := float64(counters.WorkingSetSize) * 100 / float64(status.TotalPhys)
			processPercent = &percent
		}
	}
	return processBytes, processPercent, systemPercent
}
