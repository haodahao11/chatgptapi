package admin

import (
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const (
	proxyTransportCacheMax = 128
	proxyTransportIdleTTL  = 10 * time.Minute
)

type proxyTransportEntry struct {
	transport *http.Transport
	lastUsed  time.Time
}

// proxyResolution 描述一次请求最终解析到的代理出口。
type proxyResolution struct {
	ProxyURL      string
	Source        string
	Label         string
	SkipSSLVerify bool
}

// HTTPClientForAccount 返回按账号代理配置构建的 HTTP 客户端。
func (s *Store) HTTPClientForAccount(account *UpstreamAccount, timeout time.Duration, resource bool) *http.Client {
	return s.httpClientForResolution(s.resolveProxyForAccount(account, resource), timeout)
}

// HTTPClientFactoryForAccount 固定代理解析结果，并延迟创建客户端和 Transport。
func (s *Store) HTTPClientFactoryForAccount(account *UpstreamAccount, timeout time.Duration, resource bool) func() *http.Client {
	resolution := s.resolveProxyForAccount(account, resource)
	return func() *http.Client { return s.httpClientForResolution(resolution, timeout) }
}

// HTTPClientDefault 返回按默认/回退代理配置构建的 HTTP 客户端。
func (s *Store) HTTPClientDefault(timeout time.Duration, resource bool) *http.Client {
	return s.httpClientForResolution(s.resolveProxyForAccount(nil, resource), timeout)
}

func (s *Store) HTTPClientFactoryDefault(timeout time.Duration, resource bool) func() *http.Client {
	resolution := s.resolveProxyForAccount(nil, resource)
	return func() *http.Client { return s.httpClientForResolution(resolution, timeout) }
}

// HTTPClientSystemProxy 返回显式使用 Windows 系统代理的客户端。
// 仅用于直连失败后的网络兼容重试，不改变当前代理运行模式和持久化配置。
func (s *Store) HTTPClientSystemProxy(timeout time.Duration) (*http.Client, bool) {
	raw := strings.TrimSpace(readSystemProxyURL())
	if raw == "" {
		return nil, false
	}
	normalized, err := normalizeProxyURL(raw)
	if err != nil {
		return nil, false
	}
	return s.httpClientForResolution(proxyResolution{ProxyURL: normalized, Source: "system_fallback", Label: "系统代理"}, timeout), true
}

// resolveProxyForAccount 按 Python 版一致优先级解析生效代理：
// 账号代理 -> 账号分组代理 -> 资源代理 -> 运行模式(全局/系统) -> 默认引用 -> 回退引用 -> 直连。
func (s *Store) resolveProxyForAccount(account *UpstreamAccount, resource bool) proxyResolution {
	effective, _, _, _ := s.settingsSnapshot()
	runtimeConfig, _ := effective["proxy_runtime"].(map[string]any)
	skipSSL, _ := runtimeConfig["skip_ssl_verify"].(bool)
	enabled, _ := runtimeConfig["enabled"].(bool)
	configuration, _ := s.loadProxyConfiguration()

	if account != nil {
		if raw := strings.TrimSpace(textValue(account.Data["proxy"])); raw != "" {
			if resolved, ok := s.resolveProxyReferenceText(raw, "account", configuration, skipSSL); ok {
				return resolved
			}
		}
		if groupID := strings.TrimSpace(textValue(account.Data["group_id"])); groupID != "" {
			if raw := s.accountGroupProxyReference(groupID); raw != "" {
				if resolved, ok := s.resolveProxyReferenceText(raw, "account_group", configuration, skipSSL); ok {
					return resolved
				}
			}
		}
	}
	if enabled && resource {
		if raw := strings.TrimSpace(textValue(runtimeConfig["resource_proxy_url"])); raw != "" {
			if resolved, ok := s.resolveProxyReferenceText(raw, "resource", configuration, skipSSL); ok {
				return resolved
			}
		}
	}
	mode := strings.ToLower(strings.TrimSpace(textValue(runtimeConfig["mode"])))
	switch mode {
	case "configured":
		raw := strings.TrimSpace(textValue(runtimeConfig["configured_proxy_url"]))
		if raw == "" {
			raw = strings.TrimSpace(os.Getenv("CHATGPT2API_PROXY_URL"))
		}
		if raw != "" {
			if resolved, ok := s.resolveProxyReferenceText(raw, "configured", configuration, skipSSL); ok {
				return resolved
			}
		}
	case "system":
		if raw := readSystemProxyURL(); raw != "" {
			if normalized, err := normalizeProxyURL(raw); err == nil {
				return proxyResolution{ProxyURL: normalized, Source: "system", Label: "系统代理", SkipSSLVerify: skipSSL}
			}
		}
	case "direct":
		// 直连是明确的运行模式，不再因为旧版 allow_system_proxy 字段隐式切换到系统代理。
		return proxyResolution{Source: "direct", Label: "直连", SkipSSLVerify: skipSSL}
	}
	if resolved, ok := s.resolveProxyReferenceMap(configuration.DefaultReference, "default", configuration, skipSSL); ok {
		return resolved
	}
	if resolved, ok := s.resolveProxyReferenceMap(configuration.FallbackReference, "fallback", configuration, skipSSL); ok {
		return resolved
	}
	return proxyResolution{Source: "direct", Label: "直连", SkipSSLVerify: skipSSL}
}

func (s *Store) accountGroupProxyReference(groupID string) string {
	var proxy, proxyGroupID string
	var enabled int
	err := s.db.QueryRow(`SELECT proxy, proxy_group_id, enabled FROM account_groups WHERE id=?`, strings.TrimSpace(groupID)).Scan(&proxy, &proxyGroupID, &enabled)
	if err != nil || enabled == 0 {
		return ""
	}
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		return proxy
	}
	if proxyGroupID = strings.TrimSpace(proxyGroupID); proxyGroupID != "" {
		return "group:" + proxyGroupID
	}
	return ""
}

func (s *Store) resolveProxyReferenceText(raw, source string, configuration proxyConfiguration, skipSSL bool) (proxyResolution, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return proxyResolution{}, false
	}
	lower := strings.ToLower(raw)
	if lower == "global" {
		return proxyResolution{}, false
	}
	if lower == "direct" {
		return proxyResolution{Source: source + "_direct", Label: "直连", SkipSSLVerify: skipSSL}, true
	}
	if strings.HasPrefix(lower, "group:") {
		groupID := strings.TrimSpace(raw[len("group:"):])
		if proxyURL, label, ok := s.selectProxyGroupNode(groupID, configuration); ok {
			return proxyResolution{ProxyURL: proxyURL, Source: source + "_group", Label: label, SkipSSLVerify: skipSSL}, true
		}
		return proxyResolution{}, false
	}
	normalized, err := normalizeProxyURL(raw)
	if err != nil {
		return proxyResolution{}, false
	}
	return proxyResolution{ProxyURL: normalized, Source: source, Label: "自定义代理", SkipSSLVerify: skipSSL}, true
}

func (s *Store) resolveProxyReferenceMap(reference map[string]any, source string, configuration proxyConfiguration, skipSSL bool) (proxyResolution, bool) {
	if len(reference) == 0 {
		return proxyResolution{}, false
	}
	switch strings.ToLower(strings.TrimSpace(textValue(reference["mode"]))) {
	case "direct":
		return proxyResolution{Source: source + "_direct", Label: "直连", SkipSSLVerify: skipSSL}, true
	case "custom":
		if normalized, err := normalizeProxyURL(textValue(reference["url"])); err == nil {
			return proxyResolution{ProxyURL: normalized, Source: source, Label: "自定义代理", SkipSSLVerify: skipSSL}, true
		}
	case "group":
		if proxyURL, label, ok := s.selectProxyGroupNode(textValue(reference["group_id"]), configuration); ok {
			return proxyResolution{ProxyURL: proxyURL, Source: source + "_group", Label: label, SkipSSLVerify: skipSSL}, true
		}
	}
	return proxyResolution{}, false
}

func (s *Store) selectProxyGroupNode(groupID string, configuration proxyConfiguration) (string, string, bool) {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return "", "", false
	}
	for _, group := range configuration.Groups {
		if textValue(group["id"]) != groupID {
			continue
		}
		if enabled, ok := group["enabled"].(bool); ok && !enabled {
			return "", "", false
		}
		nodes := make([]map[string]any, 0)
		for _, raw := range anySlice(group["nodes"]) {
			node, _ := raw.(map[string]any)
			if node == nil {
				continue
			}
			if enabled, ok := node["enabled"].(bool); ok && !enabled {
				continue
			}
			if strings.TrimSpace(textValue(node["url"])) == "" {
				continue
			}
			nodes = append(nodes, node)
		}
		if len(nodes) == 0 {
			return "", "", false
		}
		selected := nodes[s.pickProxyGroupNodeIndex(groupID, group, len(nodes))]
		label := textValue(group["name"])
		if nodeName := textValue(selected["name"]); nodeName != "" {
			if label != "" {
				label += " / "
			}
			label += nodeName
		}
		if label == "" {
			label = "代理组"
		}
		return textValue(selected["url"]), label, true
	}
	return "", "", false
}

func (s *Store) pickProxyGroupNodeIndex(groupID string, group map[string]any, count int) int {
	if count <= 1 {
		return 0
	}
	strategy := strings.ToLower(strings.TrimSpace(textValue(group["strategy"])))
	switch strategy {
	case "round_robin":
		return s.nextProxyGroupIndex(groupID, count)
	case "time_window":
		intervalMinutes := toInt(group["rotation_interval_minutes"], 0)
		if intervalMinutes <= 0 {
			return s.nextProxyGroupIndex(groupID, count)
		}
		slot := time.Now().Unix() / (int64(intervalMinutes) * 60)
		index := slot % int64(count)
		if index < 0 {
			index += int64(count)
		}
		return int(index)
	default: // request_random
		value, err := rand.Int(rand.Reader, big.NewInt(int64(count)))
		if err != nil {
			return 0
		}
		return int(value.Int64())
	}
}

func (s *Store) nextProxyGroupIndex(groupID string, count int) int {
	if value, ok := s.proxyRoundRobin.Load(groupID); ok {
		return int((value.(*atomic.Uint64).Add(1) - 1) % uint64(count))
	}
	// 历史分组可能不断变化，轮询游标只保留有限数量；溢出后共享一个兜底游标。
	if s.proxyRoundRobinCount.Load() >= 256 {
		return int((s.proxyRoundRobinFallback.Add(1) - 1) % uint64(count))
	}
	candidate := &atomic.Uint64{}
	value, loaded := s.proxyRoundRobin.LoadOrStore(groupID, candidate)
	if !loaded {
		s.proxyRoundRobinCount.Add(1)
	}
	return int((value.(*atomic.Uint64).Add(1) - 1) % uint64(count))
}

func (s *Store) httpClientForResolution(resolution proxyResolution, timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: s.transportForResolution(resolution)}
}

func (s *Store) transportForResolution(resolution proxyResolution) *http.Transport {
	key := resolution.ProxyURL + "|" + fmt.Sprint(resolution.SkipSSLVerify)
	s.proxyTransportMu.Lock()
	defer s.proxyTransportMu.Unlock()
	now := time.Now()
	if cached, ok := s.proxyTransports[key]; ok {
		cached.lastUsed = now
		s.proxyTransports[key] = cached
		return cached.transport
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext:       dialer.DialContext,
		ForceAttemptHTTP2: true,
		// 限制单个出口的并发连接，避免高并发请求把上游和本机连接数同时打满。
		MaxConnsPerHost:       64,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if resolution.SkipSSLVerify {
		// 仅在设置中显式开启时跳过证书校验。
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	if resolution.ProxyURL != "" {
		if parsed, err := url.Parse(resolution.ProxyURL); err == nil {
			// 标准库 http.Transport 同时支持 http/https/socks5/socks5h。
			transport.Proxy = http.ProxyURL(parsed)
		}
	}
	// 仅在缓存满时回收长期未获取的连接池，不增加后台定时任务。
	if len(s.proxyTransports) >= proxyTransportCacheMax {
		for cachedKey, cached := range s.proxyTransports {
			if now.Sub(cached.lastUsed) >= proxyTransportIdleTTL {
				// 只关闭空闲连接，已发出的请求继续执行。
				cached.transport.CloseIdleConnections()
				delete(s.proxyTransports, cachedKey)
			}
		}
	}
	if len(s.proxyTransports) >= proxyTransportCacheMax {
		// 超出常驻池的历史代理使用一次性连接，避免空闲连接继续占用句柄。
		transport.DisableKeepAlives = true
		return transport
	}
	if s.proxyTransports == nil {
		s.proxyTransports = make(map[string]proxyTransportEntry)
	}
	s.proxyTransports[key] = proxyTransportEntry{transport: transport, lastUsed: now}
	return transport
}

// proxyRuntimeStatus 返回代理运行时的真实状态，供 /api/proxy/runtime 使用。
func (h *Handler) proxyRuntimeStatus() map[string]any {
	effective, _, _, err := h.store.settingsSnapshot()
	if err != nil {
		return map[string]any{"runtime": defaultSettings()["proxy_runtime"], "status": map[string]any{"enabled": false, "mode": "direct", "has_proxy": false, "clearance_enabled": false, "clearance_mode": "none", "has_clearance_bundle": false, "cached_clearance_hosts": []string{}}}
	}
	runtimeConfig, _ := effective["proxy_runtime"].(map[string]any)
	resolution := h.store.resolveProxyForAccount(nil, false)
	clearance, _ := runtimeConfig["clearance"].(map[string]any)
	clearanceMode := strings.ToLower(strings.TrimSpace(textValue(clearance["mode"])))
	clearanceEnabled := runtimeConfig["enabled"] == true && clearance["enabled"] == true && (clearanceMode == "manual" || clearanceMode == "flaresolverr")
	mode := strings.ToLower(strings.TrimSpace(textValue(runtimeConfig["mode"])))
	modeError := ""
	if mode == "system" && resolution.ProxyURL == "" {
		modeError = "当前环境未检测到可用的系统代理"
	} else if mode == "configured" && resolution.ProxyURL == "" {
		modeError = "未配置全局代理地址"
	}
	return map[string]any{
		"runtime": runtimeConfig,
		"status": map[string]any{
			"enabled":                runtimeConfig["enabled"],
			"mode":                   runtimeConfig["mode"],
			"has_proxy":              resolution.ProxyURL != "",
			"proxy_source":           resolution.Source,
			"proxy_label":            resolution.Label,
			"mode_error":             modeError,
			"clearance_enabled":      clearanceEnabled,
			"clearance_mode":         clearanceMode,
			"has_clearance_bundle":   false,
			"cached_clearance_hosts": []string{},
		},
	}
}
