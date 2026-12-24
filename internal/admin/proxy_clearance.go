package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type clearanceCacheEntry struct {
	Cookie    string
	UserAgent string
	ExpiresAt time.Time
}

// ProxyClearanceForTarget 返回当前设置下针对目标站点生效的 Cloudflare clearance。
func (s *Store) ProxyClearanceForTarget(targetURL string) (string, string) {
	effective, _, _, _ := s.settingsSnapshot()
	runtimeConfig, _ := effective["proxy_runtime"].(map[string]any)
	clearance, _ := runtimeConfig["clearance"].(map[string]any)
	if clearance == nil || clearance["enabled"] != true {
		return "", ""
	}
	switch strings.ToLower(strings.TrimSpace(textValue(clearance["mode"]))) {
	case "manual":
		cookies := strings.TrimSpace(textValue(clearance["cf_cookies"]))
		cfClearance := strings.TrimSpace(textValue(clearance["cf_clearance"]))
		if cfClearance != "" && !strings.Contains(cookies, "cf_clearance=") {
			if cookies != "" {
				cookies += "; "
			}
			cookies += "cf_clearance=" + cfClearance
		}
		return cookies, strings.TrimSpace(textValue(clearance["user_agent"]))
	case "flaresolverr":
		return s.flaresolverrClearance(targetURL, clearance)
	}
	return "", ""
}

func (s *Store) flaresolverrClearance(targetURL string, clearance map[string]any) (string, string) {
	base := strings.TrimRight(strings.TrimSpace(textValue(clearance["flaresolverr_url"])), "/")
	if base == "" {
		return "", ""
	}
	refresh := toInt(clearance["refresh_interval"], 3600)
	if refresh < 60 {
		refresh = 3600
	}
	cacheKey := base + "|" + targetURL
	s.clearanceMu.Lock()
	if s.clearanceCache == nil {
		s.clearanceCache = map[string]clearanceCacheEntry{}
	}
	if entry, ok := s.clearanceCache[cacheKey]; ok && time.Now().Before(entry.ExpiresAt) {
		s.clearanceMu.Unlock()
		return entry.Cookie, entry.UserAgent
	}
	s.clearanceMu.Unlock()
	timeout := toInt(clearance["timeout_sec"], 60)
	if timeout < 1 {
		timeout = 60
	}
	body, _ := json.Marshal(map[string]any{"cmd": "request.get", "url": targetURL, "maxTimeout": timeout * 1000})
	request, err := http.NewRequest(http.MethodPost, base+"/v1", bytes.NewReader(body))
	if err != nil {
		return "", ""
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := s.HTTPClientDefault(time.Duration(timeout+10)*time.Second, false).Do(request)
	if err != nil {
		return "", ""
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil {
		return "", ""
	}
	var payload map[string]any
	if json.Unmarshal(data, &payload) != nil {
		return "", ""
	}
	solution, _ := payload["solution"].(map[string]any)
	if solution == nil {
		return "", ""
	}
	cookies := []string{}
	if raw, ok := solution["cookies"].([]any); ok {
		for _, item := range raw {
			cookie, _ := item.(map[string]any)
			name := textValue(cookie["name"])
			value := textValue(cookie["value"])
			if name != "" {
				cookies = append(cookies, name+"="+value)
			}
		}
	}
	cookieHeader := strings.Join(cookies, "; ")
	userAgent := textValue(solution["userAgent"])
	s.clearanceMu.Lock()
	if s.clearanceCache == nil {
		s.clearanceCache = map[string]clearanceCacheEntry{}
	}
	now := time.Now()
	for key, entry := range s.clearanceCache {
		if !now.Before(entry.ExpiresAt) {
			delete(s.clearanceCache, key)
		}
	}
	if len(s.clearanceCache) >= 128 {
		oldestKey := ""
		for key, entry := range s.clearanceCache {
			if oldestKey == "" || entry.ExpiresAt.Before(s.clearanceCache[oldestKey].ExpiresAt) {
				oldestKey = key
			}
		}
		if oldestKey != "" {
			delete(s.clearanceCache, oldestKey)
		}
	}
	s.clearanceCache[cacheKey] = clearanceCacheEntry{Cookie: cookieHeader, UserAgent: userAgent, ExpiresAt: time.Now().Add(time.Duration(refresh) * time.Second)}
	s.clearanceMu.Unlock()
	return cookieHeader, userAgent
}

// ResetProxyClearance 清除缓存的 clearance（例如上游返回 403 时）。
func (s *Store) ResetProxyClearance() {
	s.clearanceMu.Lock()
	s.clearanceCache = nil
	s.clearanceMu.Unlock()
}

// ShouldResetProxySession 判断上游状态码是否需要重置代理/clearance 会话。
func (s *Store) ShouldResetProxySession(statusCode int) bool {
	effective, _, _, _ := s.settingsSnapshot()
	runtimeConfig, _ := effective["proxy_runtime"].(map[string]any)
	codes := stringSlice(runtimeConfig["reset_session_status_codes"])
	if len(codes) == 0 {
		return statusCode == 403
	}
	target := fmt.Sprint(statusCode)
	for _, code := range codes {
		if strings.TrimSpace(code) == target {
			return true
		}
	}
	return false
}
