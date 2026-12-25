package admin

import (
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

const runtimeSnapshotTTL = time.Second

var (
	runtimeProcessStartedAt = time.Now()
	runtimeEnvironmentCache struct {
		mu                sync.Mutex
		capturedAt        time.Time
		dataDirectory     string
		snapshot          dashboardRuntime
		hasSnapshot       bool
		hasNetwork        bool
		networkAt         time.Time
		networkRx         uint64
		networkTx         uint64
		hasProcessCPU     bool
		processCPUAt      time.Time
		processCPUSeconds float64
	}
)

// runtimePlatformSnapshot 是各平台采集到的原始运行环境数据。
type runtimePlatformSnapshot struct {
	Distribution        string
	KernelVersion       string
	Architecture        string
	CPUCapacity         float64
	ProcessMemoryBytes  *int64
	ProcessCPUSeconds   *float64
	MemoryScope         string
	MemoryTotalBytes    *int64
	MemoryUsedBytes     *int64
	NetworkRxBytes      *uint64
	NetworkTxBytes      *uint64
	NetworkCounter32Bit bool
}

// runtimeEnvironmentSnapshot 对齐 Python runtime_environment_service：
// 返回一份短期缓存的环境快照，首次采集只建立基线，后续采集再计算 CPU 与网速。
func runtimeEnvironmentSnapshot(dataDirectory string) dashboardRuntime {
	cache := &runtimeEnvironmentCache
	cache.mu.Lock()
	defer cache.mu.Unlock()

	now := time.Now()
	if cache.hasSnapshot && cache.dataDirectory == dataDirectory && now.Sub(cache.capturedAt) < runtimeSnapshotTTL {
		return cache.snapshot
	}

	containerized := runtimeIsContainerized()
	platform := captureRuntimePlatform(containerized)
	runtimeMode := "native"
	if containerized {
		runtimeMode = "docker"
	}
	hostName, _ := os.Hostname()
	hostName = strings.TrimSpace(hostName)
	if hostName == "" {
		hostName = "unknown"
	}

	cpuCapacity := platform.CPUCapacity
	if cpuCapacity <= 0 || math.IsNaN(cpuCapacity) || math.IsInf(cpuCapacity, 0) {
		cpuCapacity = float64(max(1, runtime.NumCPU()))
	}
	cpuCapacity = roundRuntimeValue(math.Max(0.01, cpuCapacity), 2)

	var processCPUPercent *float64
	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	if platform.ProcessCPUSeconds != nil {
		if cache.hasProcessCPU {
			elapsed := now.Sub(cache.processCPUAt).Seconds()
			cpuDelta := *platform.ProcessCPUSeconds - cache.processCPUSeconds
			if elapsed > 0 && cpuDelta >= 0 {
				value := roundRuntimeValue(runtimeClamp(cpuDelta*100/elapsed/cpuCapacity, 0, 100), 1)
				processCPUPercent = &value
			}
		}
		cache.hasProcessCPU = true
		cache.processCPUAt = now
		cache.processCPUSeconds = *platform.ProcessCPUSeconds
	} else {
		cache.hasProcessCPU = false
	}

	var networkRxBytesPerSec, networkTxBytesPerSec *float64
	if platform.NetworkRxBytes != nil && platform.NetworkTxBytes != nil {
		if cache.hasNetwork {
			elapsed := now.Sub(cache.networkAt).Seconds()
			if elapsed > 0 {
				rxDelta := runtimeCounterDelta(*platform.NetworkRxBytes, cache.networkRx, platform.NetworkCounter32Bit)
				txDelta := runtimeCounterDelta(*platform.NetworkTxBytes, cache.networkTx, platform.NetworkCounter32Bit)
				rxRate := roundRuntimeValue(math.Max(0, rxDelta/elapsed), 1)
				txRate := roundRuntimeValue(math.Max(0, txDelta/elapsed), 1)
				networkRxBytesPerSec = &rxRate
				networkTxBytesPerSec = &txRate
			}
		}
		cache.hasNetwork = true
		cache.networkAt = now
		cache.networkRx = *platform.NetworkRxBytes
		cache.networkTx = *platform.NetworkTxBytes
	} else {
		cache.hasNetwork = false
	}

	snapshot := dashboardRuntime{
		RuntimeMode:          runtimeMode,
		InstanceName:         hostName,
		Distribution:         runtimeFallbackText(platform.Distribution, runtime.GOOS),
		KernelVersion:        runtimeFallbackText(platform.KernelVersion, "unknown"),
		Architecture:         runtimeFallbackText(platform.Architecture, runtime.GOARCH),
		PythonVersion:        runtime.Version(),
		CPUCapacity:          cpuCapacity,
		ServiceStartedAt:     runtimeProcessStartedAt.In(beijingTime).Format(time.RFC3339),
		ServiceUptimeSeconds: max(int64(0), int64(now.Sub(runtimeProcessStartedAt).Seconds())),
		ProcessCPUPercent:    processCPUPercent,
		ProcessMemoryBytes:   platform.ProcessMemoryBytes,
		ProcessMemoryPercent: runtimePercentage(platform.ProcessMemoryBytes, platform.MemoryTotalBytes),
		MemoryScope:          runtimeFallbackText(platform.MemoryScope, "system"),
		MemoryPercent:        runtimePercentage(platform.MemoryUsedBytes, platform.MemoryTotalBytes),
		StoragePercent:       runtimeStoragePercent(dataDirectory),
		NetworkRxBytesPerSec: networkRxBytesPerSec,
		NetworkTxBytesPerSec: networkTxBytesPerSec,
		HeapAllocBytes:       runtimeInt64Value(int64(memStats.HeapAlloc)),
		HeapInuseBytes:       runtimeInt64Value(int64(memStats.HeapInuse)),
		HeapIdleBytes:        runtimeInt64Value(int64(memStats.HeapIdle)),
		HeapReleasedBytes:    runtimeInt64Value(int64(memStats.HeapReleased)),
		HeapSysBytes:         runtimeInt64Value(int64(memStats.HeapSys)),
		NumGoroutine:         runtime.NumGoroutine(),
		NumGC:                memStats.NumGC,
	}
	cache.snapshot = snapshot
	cache.capturedAt = now
	cache.dataDirectory = dataDirectory
	cache.hasSnapshot = true
	return snapshot
}

func runtimeIsContainerized() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if info, err := os.Stat(marker); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func runtimeCounterDelta(current, previous uint64, wrap32 bool) float64 {
	delta := float64(current) - float64(previous)
	if delta < 0 && wrap32 {
		delta += 1 << 32
	}
	if delta < 0 {
		return 0
	}
	return delta
}

func runtimePercentage(usedBytes, totalBytes *int64) *float64 {
	if usedBytes == nil || totalBytes == nil || *totalBytes <= 0 {
		return nil
	}
	value := runtimeClamp(float64(*usedBytes)*100/float64(*totalBytes), 0, 100)
	value = roundRuntimeValue(value, 1)
	return &value
}

func runtimeStoragePercent(dataDirectory string) *float64 {
	if strings.TrimSpace(dataDirectory) == "" {
		return nil
	}
	total, available, err := diskSpaceBytes(dataDirectory)
	if err != nil || total <= 0 {
		return nil
	}
	used := total - available
	if used < 0 {
		used = 0
	}
	value := roundRuntimeValue(runtimeClamp(float64(used)*100/float64(total), 0, 100), 1)
	return &value
}

func runtimeClamp(value, minimum, maximum float64) float64 {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

func roundRuntimeValue(value float64, digits int) float64 {
	factor := math.Pow10(digits)
	return math.Round(value*factor) / factor
}

func runtimeFallbackText(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}

func runtimeInt64Value(value int64) *int64       { return &value }
func runtimeUint64Value(value uint64) *uint64    { return &value }
func runtimeFloat64Value(value float64) *float64 { return &value }
