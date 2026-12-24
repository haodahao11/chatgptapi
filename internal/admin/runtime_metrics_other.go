//go:build !windows

package admin

// systemRuntimeMetrics 在非 Windows 平台返回 Go 运行时的保守值。
// 具体平台若有实现，可在对应文件中提供进程工作集和系统内存占用率。
func systemRuntimeMetrics(fallback int64) (int64, *float64, *float64) {
	return fallback, nil, nil
}
