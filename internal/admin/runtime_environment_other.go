//go:build !windows && !linux

package admin

import "runtime"

func captureRuntimePlatform(containerized bool) runtimePlatformSnapshot {
	memoryScope := "system"
	if containerized {
		memoryScope = "visible"
	}
	cpuCapacity := float64(runtime.NumCPU())
	if cpuCapacity < 0.01 {
		cpuCapacity = 1
	}
	return runtimePlatformSnapshot{
		Distribution:  runtime.GOOS,
		KernelVersion: "unknown",
		Architecture:  runtime.GOARCH,
		CPUCapacity:   cpuCapacity,
		MemoryScope:   memoryScope,
	}
}
