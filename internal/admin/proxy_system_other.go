//go:build !windows

package admin

import (
	"os"
	"strings"
)

// readSystemProxyURL 在非 Windows 平台读取环境变量代理。
func readSystemProxyURL() string {
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}
