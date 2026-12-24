//go:build linux

package admin

import (
	"os"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const runtimeCgroupMaxReasonableLimit int64 = 1 << 60

func captureRuntimePlatform(containerized bool) runtimePlatformSnapshot {
	cpuCapacity := float64(max(1, runtime.NumCPU()))
	if containerized {
		if quota, ok := linuxCgroupCPUQuota(); ok && quota > 0 && quota < cpuCapacity {
			cpuCapacity = quota
		}
	}
	if cpuCapacity < 0.01 {
		cpuCapacity = 0.01
	}

	snapshot := runtimePlatformSnapshot{
		Distribution:  linuxDistributionName(),
		KernelVersion: linuxKernelVersion(),
		Architecture:  linuxArchitectureName(),
		CPUCapacity:   cpuCapacity,
		MemoryScope:   "system",
	}
	snapshot.MemoryTotalBytes, snapshot.MemoryUsedBytes, snapshot.MemoryScope = linuxRuntimeMemory(containerized)
	if processMemory, ok := linuxProcessMemoryBytes(); ok {
		snapshot.ProcessMemoryBytes = runtimeInt64Value(processMemory)
	}
	if processCPU, ok := linuxProcessCPUSeconds(); ok {
		snapshot.ProcessCPUSeconds = runtimeFloat64Value(processCPU)
	}
	if rx, tx, ok := linuxNetworkBytes(); ok {
		snapshot.NetworkRxBytes = runtimeUint64Value(rx)
		snapshot.NetworkTxBytes = runtimeUint64Value(tx)
	}
	return snapshot
}

func linuxRuntimeMemory(containerized bool) (*int64, *int64, string) {
	hostTotal, hostUsed, hostOK := linuxHostMemory()
	if containerized {
		if cgroupTotal, cgroupUsed, ok := linuxCgroupMemory(); ok && (!hostOK || cgroupTotal <= hostTotal) {
			return runtimeInt64Value(cgroupTotal), runtimeInt64Value(cgroupUsed), "container"
		}
		if hostOK {
			return runtimeInt64Value(hostTotal), runtimeInt64Value(hostUsed), "visible"
		}
		return nil, nil, "visible"
	}
	if hostOK {
		return runtimeInt64Value(hostTotal), runtimeInt64Value(hostUsed), "system"
	}
	return nil, nil, "system"
}

func linuxHostMemory() (int64, int64, bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	var totalKB, availableKB int64
	var hasTotal, hasAvailable bool
	for _, line := range strings.Split(string(data), "\n") {
		name, rawValue, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rawValue)
		if len(fields) == 0 {
			continue
		}
		value, parseErr := strconv.ParseInt(fields[0], 10, 64)
		if parseErr != nil {
			continue
		}
		switch strings.TrimSpace(name) {
		case "MemTotal":
			totalKB, hasTotal = value, true
		case "MemAvailable":
			availableKB, hasAvailable = value, true
		}
	}
	if !hasTotal || !hasAvailable || totalKB <= 0 || availableKB < 0 {
		return 0, 0, false
	}
	totalBytes := totalKB * 1024
	usedBytes := totalBytes - availableKB*1024
	if usedBytes < 0 {
		usedBytes = 0
	}
	return totalBytes, usedBytes, true
}

func linuxCgroupMemory() (int64, int64, bool) {
	candidates := []struct{ limitPath, usagePath string }{
		{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory.current"},
		{"/sys/fs/cgroup/memory/memory.limit_in_bytes", "/sys/fs/cgroup/memory/memory.usage_in_bytes"},
		{"/sys/fs/cgroup/memory.limit_in_bytes", "/sys/fs/cgroup/memory.usage_in_bytes"},
	}
	for _, candidate := range candidates {
		rawLimit, err := readLinuxTextFile(candidate.limitPath)
		if err != nil || rawLimit == "" || rawLimit == "max" {
			continue
		}
		limit, parseErr := strconv.ParseInt(rawLimit, 10, 64)
		if parseErr != nil || limit <= 0 || limit >= runtimeCgroupMaxReasonableLimit {
			continue
		}
		rawUsage, usageErr := readLinuxTextFile(candidate.usagePath)
		if usageErr != nil {
			continue
		}
		usage, usageParseErr := strconv.ParseInt(rawUsage, 10, 64)
		if usageParseErr != nil || usage < 0 {
			continue
		}
		return limit, usage, true
	}
	return 0, 0, false
}

func linuxCgroupCPUQuota() (float64, bool) {
	if raw, err := readLinuxTextFile("/sys/fs/cgroup/cpu.max"); err == nil {
		fields := strings.Fields(raw)
		if len(fields) >= 2 && fields[0] != "max" {
			quota, quotaErr := strconv.ParseInt(fields[0], 10, 64)
			period, periodErr := strconv.ParseInt(fields[1], 10, 64)
			if quotaErr == nil && periodErr == nil && quota > 0 && period > 0 {
				return float64(quota) / float64(period), true
			}
		}
	}
	candidates := []struct{ quotaPath, periodPath string }{
		{"/sys/fs/cgroup/cpu/cpu.cfs_quota_us", "/sys/fs/cgroup/cpu/cpu.cfs_period_us"},
		{"/sys/fs/cgroup/cpu.cfs_quota_us", "/sys/fs/cgroup/cpu.cfs_period_us"},
	}
	for _, candidate := range candidates {
		rawQuota, quotaErr := readLinuxTextFile(candidate.quotaPath)
		rawPeriod, periodErr := readLinuxTextFile(candidate.periodPath)
		if quotaErr != nil || periodErr != nil {
			continue
		}
		quota, parseQuotaErr := strconv.ParseInt(rawQuota, 10, 64)
		period, parsePeriodErr := strconv.ParseInt(rawPeriod, 10, 64)
		if parseQuotaErr == nil && parsePeriodErr == nil && quota > 0 && period > 0 {
			return float64(quota) / float64(period), true
		}
	}
	return 0, false
}

func linuxProcessMemoryBytes() (int64, bool) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		name, rawValue, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != "VmRSS" {
			continue
		}
		fields := strings.Fields(rawValue)
		if len(fields) == 0 {
			return 0, false
		}
		kilobytes, parseErr := strconv.ParseInt(fields[0], 10, 64)
		if parseErr != nil {
			return 0, false
		}
		if kilobytes < 0 {
			kilobytes = 0
		}
		return kilobytes * 1024, true
	}
	return 0, false
}

func linuxProcessCPUSeconds() (float64, bool) {
	var usage unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
		return 0, false
	}
	user := float64(usage.Utime.Sec) + float64(usage.Utime.Usec)/1e6
	system := float64(usage.Stime.Sec) + float64(usage.Stime.Usec)/1e6
	if user+system < 0 {
		return 0, false
	}
	return user + system, true
}

func linuxNetworkBytes() (uint64, uint64, bool) {
	data, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, 0, false
	}
	var received, transmitted uint64
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		iface, rawCounters, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(iface) == "lo" {
			continue
		}
		fields := strings.Fields(rawCounters)
		if len(fields) < 9 {
			continue
		}
		rx, rxErr := strconv.ParseUint(fields[0], 10, 64)
		tx, txErr := strconv.ParseUint(fields[8], 10, 64)
		if rxErr != nil || txErr != nil {
			continue
		}
		received += rx
		transmitted += tx
		found = true
	}
	return received, transmitted, found
}

func linuxDistributionName() string {
	for _, path := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		values := map[string]string{}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			key, value, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			value = strings.TrimSpace(value)
			if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
				value = value[1 : len(value)-1]
			}
			values[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
		if pretty := values["PRETTY_NAME"]; pretty != "" {
			return pretty
		}
		name := values["NAME"]
		version := values["VERSION_ID"]
		if name != "" && version != "" {
			return name + " " + version
		}
		if name != "" {
			return name
		}
	}
	return "Linux"
}

func linuxKernelVersion() string {
	if value, err := readLinuxTextFile("/proc/sys/kernel/osrelease"); err == nil && value != "" {
		return value
	}
	return "unknown"
}

func linuxArchitectureName() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "i686"
	case "arm":
		return "armv7l"
	default:
		return runtime.GOARCH
	}
}

func readLinuxTextFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}
