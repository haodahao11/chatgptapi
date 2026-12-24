//go:build windows

package admin

import (
	"os"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// readSystemProxyURL 读取当前 Windows 用户或环境变量中配置的系统代理。
func readSystemProxyURL() string {
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	enabled, _, err := key.GetIntegerValue("ProxyEnable")
	if err != nil || enabled != 1 {
		return ""
	}
	server, _, err := key.GetStringValue("ProxyServer")
	if err != nil {
		return ""
	}
	server = strings.TrimSpace(server)
	if server == "" {
		return ""
	}
	// ProxyServer 可能是 "http=host:port;https=host:port" 形式。
	if strings.Contains(server, "=") {
		selected := ""
		for _, part := range strings.Split(server, ";") {
			part = strings.TrimSpace(part)
			lower := strings.ToLower(part)
			switch {
			case strings.HasPrefix(lower, "https="):
				selected = part[len("https="):]
			case strings.HasPrefix(lower, "http=") && selected == "":
				selected = part[len("http="):]
			}
		}
		server = selected
	}
	if server == "" {
		return ""
	}
	if !strings.Contains(server, "://") {
		server = "http://" + server
	}
	return server
}
