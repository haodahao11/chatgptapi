package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type proxyConfiguration struct {
	DefaultReference  map[string]any   `json:"default_reference"`
	FallbackReference map[string]any   `json:"fallback_reference,omitempty"`
	Groups            []map[string]any `json:"groups"`
}

func directReference() map[string]any {
	return map[string]any{"mode": "direct", "group_id": "", "url": ""}
}

func newID(prefix string) string {
	data := make([]byte, 8)
	if _, err := rand.Read(data); err != nil {
		return prefix + hex.EncodeToString([]byte(time.Now().UTC().Format("150405.000")))
	}
	return prefix + hex.EncodeToString(data)
}

func normalizeProxyURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("代理地址不能为空")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", errors.New("代理地址不能包含空白字符")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" {
		return "", errors.New("代理主机或端口格式无效")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "socks5" && scheme != "socks5h" {
		return "", errors.New("仅支持 HTTP、HTTPS 和 SOCKS5 代理")
	}
	if parsed.Path != "" && parsed.Path != "/" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("代理地址不能包含路径、查询或片段")
	}
	if parsed.Port() == "0" {
		return "", errors.New("代理端口格式无效")
	}
	parsed.Scheme = scheme
	parsed.Path = ""
	return parsed.String(), nil
}

func validateProxyReference(ref map[string]any) error {
	mode, _ := ref["mode"].(string)
	group, _ := ref["group_id"].(string)
	raw, _ := ref["url"].(string)
	switch mode {
	case "direct":
		if strings.TrimSpace(group) != "" || strings.TrimSpace(raw) != "" {
			return errors.New("直连引用不能包含代理组或代理地址")
		}
	case "group":
		if strings.TrimSpace(group) == "" {
			return errors.New("代理组引用必须指定 group_id")
		}
	case "custom":
		_, err := normalizeProxyURL(raw)
		return err
	default:
		return errors.New("代理引用模式无效")
	}
	return nil
}

func (s *Store) loadProxyConfiguration() (proxyConfiguration, error) {
	cfg := proxyConfiguration{DefaultReference: directReference(), Groups: []map[string]any{}}
	var raw string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE name='proxy_configuration'`).Scan(&raw)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no rows") {
			return cfg, nil
		}
		return cfg, err
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return cfg, fmt.Errorf("解析代理配置失败：%w", err)
	}
	if cfg.Groups == nil {
		cfg.Groups = []map[string]any{}
	}
	if cfg.DefaultReference == nil {
		cfg.DefaultReference = directReference()
	}
	return cfg, nil
}

func (s *Store) saveProxyConfiguration(cfg proxyConfiguration) error {
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO settings(name,value,updated_at) VALUES('proxy_configuration',?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, string(encoded), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) proxyConfigurationForBackup() map[string]any {
	cfg, err := s.loadProxyConfiguration()
	if err != nil {
		return map[string]any{"proxy": "", "fallback_proxy": "", "proxy_groups": []any{}}
	}
	return map[string]any{"proxy": referenceText(cfg.DefaultReference), "fallback_proxy": referenceText(cfg.FallbackReference), "proxy_groups": cfg.Groups}
}

func referenceText(ref map[string]any) string {
	if len(ref) == 0 {
		return ""
	}
	mode, _ := ref["mode"].(string)
	switch mode {
	case "direct":
		return "direct"
	case "group":
		group, _ := ref["group_id"].(string)
		return "group:" + group
	case "custom":
		raw, _ := ref["url"].(string)
		return raw
	}
	return ""
}

func (s *Store) proxyRevision() string {
	cfg, _ := s.loadProxyConfiguration()
	encoded, _ := json.Marshal(cfg)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:8])
}

func effectiveReference(ref, fallback map[string]any, groups []map[string]any) map[string]any {
	result := map[string]any{"source": "direct", "label": "直连", "configured": true, "available": true, "has_proxy": false, "group_id": ""}
	if len(ref) == 0 {
		return result
	}
	mode, _ := ref["mode"].(string)
	switch mode {
	case "custom":
		raw, _ := ref["url"].(string)
		result["source"] = "custom"
		result["label"] = "自定义代理"
		result["has_proxy"] = raw != ""
		result["available"] = raw != ""
	case "group":
		id, _ := ref["group_id"].(string)
		result["source"] = "group"
		result["group_id"] = id
		result["label"] = "代理组"
		result["has_proxy"] = true
		result["available"] = false
		for _, g := range groups {
			if g["id"] == id {
				result["label"] = fmt.Sprint(g["name"])
				result["available"] = len(anySlice(g["nodes"])) > 0
				break
			}
		}
		available, _ := result["available"].(bool)
		if !available && len(fallback) > 0 {
			return effectiveReference(fallback, nil, groups)
		}
	case "direct":
		return result
	}
	return result
}
func anySlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	if s, ok := v.([]map[string]any); ok {
		r := make([]any, len(s))
		for i := range s {
			r[i] = s[i]
		}
		return r
	}
	return nil
}

func (h *Handler) proxyView() map[string]any {
	cfg, _ := h.store.loadProxyConfiguration()
	groups := make([]map[string]any, 0, len(cfg.Groups))
	for _, g := range cfg.Groups {
		copied := cloneMap(g)
		copied["health"] = map[string]any{"state": "unknown", "checked_at": nil, "latency_ms": nil, "error": nil}
		if _, ok := copied["nodes"]; !ok {
			copied["nodes"] = []any{}
		}
		copied["can_delete"] = true
		copied["references"] = []string{}
		copied["reference_text"] = "group:" + fmt.Sprint(copied["id"])
		groups = append(groups, copied)
	}
	return map[string]any{"schema_version": 1, "generated_at": time.Now().UTC().Format(time.RFC3339Nano), "revision": h.store.proxyRevision(), "default_reference": cfg.DefaultReference, "fallback_reference": cfg.FallbackReference, "effective_default": effectiveReference(cfg.DefaultReference, cfg.FallbackReference, cfg.Groups), "effective_fallback": effectiveReference(cfg.FallbackReference, nil, cfg.Groups), "groups": groups}
}

func (h *Handler) serveProxy(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	switch {
	case r.URL.Path == "/api/proxy/view" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, h.proxyView())
		return
	case r.URL.Path == "/api/proxy/defaults" && r.Method == http.MethodPost:
		var input struct {
			DefaultReference  map[string]any `json:"default_reference"`
			FallbackReference map[string]any `json:"fallback_reference"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		if err := validateProxyReference(input.DefaultReference); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if len(input.FallbackReference) > 0 {
			if err := validateProxyReference(input.FallbackReference); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		cfg, err := h.store.loadProxyConfiguration()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		cfg.DefaultReference = input.DefaultReference
		cfg.FallbackReference = input.FallbackReference
		if err := h.store.saveProxyConfiguration(cfg); err != nil {
			writeStoreError(w, err)
			return
		}
		view := h.proxyView()
		writeJSON(w, http.StatusOK, map[string]any{"default_reference": cfg.DefaultReference, "fallback_reference": cfg.FallbackReference, "effective_default": view["effective_default"], "effective_fallback": view["effective_fallback"], "revision": view["revision"]})
		return
	case r.URL.Path == "/api/proxy/groups" && r.Method == http.MethodPost:
		var input map[string]any
		if !decodeJSON(w, r, &input) {
			return
		}
		id, saveErr := h.saveProxyGroup(input)
		if saveErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": saveErr.Error()})
			return
		}
		view := h.proxyView()
		for _, g := range view["groups"].([]map[string]any) {
			if g["id"] == id {
				writeJSON(w, http.StatusOK, map[string]any{"group": g, "revision": view["revision"]})
				return
			}
		}
		writeStoreError(w, errors.New("保存后未找到代理组"))
		return
	case strings.HasPrefix(r.URL.Path, "/api/proxy/groups/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/api/proxy/groups/")
		cfg, err := h.store.loadProxyConfiguration()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		found := false
		next := make([]map[string]any, 0, len(cfg.Groups))
		for _, g := range cfg.Groups {
			if g["id"] == id {
				found = true
				continue
			}
			next = append(next, g)
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "代理组不存在"})
			return
		}
		cfg.Groups = next
		if cfg.DefaultReference["mode"] == "group" && cfg.DefaultReference["group_id"] == id {
			cfg.DefaultReference = directReference()
		}
		if cfg.FallbackReference != nil && cfg.FallbackReference["mode"] == "group" && cfg.FallbackReference["group_id"] == id {
			cfg.FallbackReference = nil
		}
		if err := h.store.saveProxyConfiguration(cfg); err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted_id": id, "revision": h.store.proxyRevision()})
		return
	case r.URL.Path == "/api/proxy/nodes/import" && r.Method == http.MethodPost:
		var input struct {
			Text         string   `json:"text"`
			ExistingURLs []string `json:"existing_urls"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		nodes := []map[string]any{}
		invalid := []map[string]any{}
		seen := map[string]bool{}
		for _, value := range input.ExistingURLs {
			if normalized, err := normalizeProxyURL(value); err == nil {
				seen[normalized] = true
			}
		}
		for i, line := range strings.Split(strings.ReplaceAll(input.Text, "\r\n", "\n"), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			normalized, err := normalizeProxyURL(line)
			if err != nil {
				invalid = append(invalid, map[string]any{"line": i + 1, "raw": line, "reason": err.Error()})
				continue
			}
			if seen[normalized] {
				continue
			}
			seen[normalized] = true
			nodes = append(nodes, map[string]any{"url": normalized, "image_concurrency_limit": 0})
		}
		writeJSON(w, http.StatusOK, map[string]any{"nodes": nodes, "added_count": len(nodes), "duplicate_count": max(0, len(strings.Split(strings.TrimSpace(input.Text), "\n"))-len(nodes)-len(invalid)), "invalid_count": len(invalid), "invalid_items": invalid})
		return
	case r.URL.Path == "/api/proxy/test" && r.Method == http.MethodPost:
		var input struct {
			URL string `json:"url"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		result := h.testProxy(r.Context(), input.URL)
		writeJSON(w, http.StatusOK, map[string]any{"result": result})
		return
	case r.URL.Path == "/api/proxy/groups/test" && r.Method == http.MethodPost:
		var input struct {
			ID     string `json:"id"`
			NodeID string `json:"node_id"`
			URL    string `json:"url"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		results := []map[string]any{}
		if input.URL != "" {
			results = append(results, map[string]any{"node_id": "", "result": h.testProxy(r.Context(), input.URL)})
		} else {
			cfg, _ := h.store.loadProxyConfiguration()
			for _, g := range cfg.Groups {
				if g["id"] == input.ID {
					for _, rawNode := range anySlice(g["nodes"]) {
						node, _ := rawNode.(map[string]any)
						if input.NodeID != "" && node["id"] != input.NodeID {
							continue
						}
						if node["enabled"] == false {
							continue
						}
						results = append(results, map[string]any{"node_id": node["id"], "result": h.testProxy(r.Context(), fmt.Sprint(node["url"]))})
					}
				}
			}
		}
		ok := 0
		failed := 0
		maxLatency := 0
		for _, item := range results {
			res, _ := item["result"].(map[string]any)
			if res["ok"] == true {
				ok++
			} else {
				failed++
			}
			latency, _ := res["latency_ms"].(int)
			if latency > maxLatency {
				maxLatency = latency
			}
		}
		status, tone := "success", "success"
		if failed > 0 && ok > 0 {
			status, tone = "partial", "warning"
		} else if failed > 0 {
			status, tone = "failed", "danger"
		}
		writeJSON(w, http.StatusOK, map[string]any{"summary": map[string]any{"status": status, "tone": tone, "total": len(results), "succeeded": ok, "failed": failed, "max_latency_ms": maxLatency, "label": "测试完成", "message": fmt.Sprintf("成功 %d，失败 %d", ok, failed)}, "results": results, "result": nil})
		return
	case r.URL.Path == "/api/proxy/runtime" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, h.proxyRuntimeStatus())
		return
	case r.URL.Path == "/api/proxy/clearance/test" && r.Method == http.MethodPost:
		var input struct {
			TargetURL string `json:"target_url"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		targetURL := strings.TrimSpace(input.TargetURL)
		if targetURL == "" {
			targetURL = "https://chatgpt.com"
		}
		parsed, parseErr := url.ParseRequestURI(targetURL)
		if parseErr != nil || parsed.Hostname() == "" || parsed.Scheme != "http" && parsed.Scheme != "https" {
			writeJSON(w, http.StatusOK, map[string]any{"result": map[string]any{"ok": false, "status": "error", "latency_ms": 0, "has_cookies": false, "user_agent": "", "error": "目标地址必须是有效的 HTTP(S) URL", "runtime": h.proxyRuntimeStatus()["status"]}})
			return
		}
		runtimeStatus := h.proxyRuntimeStatus()["status"]
		runtimeMap, _ := runtimeStatus.(map[string]any)
		if runtimeMap == nil || runtimeMap["clearance_enabled"] != true {
			writeJSON(w, http.StatusOK, map[string]any{"result": map[string]any{"ok": false, "status": "disabled", "latency_ms": 0, "has_cookies": false, "user_agent": "", "error": "clearance is disabled", "runtime": runtimeStatus}})
			return
		}
		start := time.Now()
		cookies, userAgent := h.store.ProxyClearanceForTarget(targetURL)
		hasCookies := strings.TrimSpace(cookies) != ""
		status, errText := "ok", any(nil)
		if !hasCookies {
			status = "failed"
			errText = "clearance refresh returned no bundle"
		}
		result := map[string]any{"ok": hasCookies, "status": status, "latency_ms": time.Since(start).Milliseconds(), "has_cookies": hasCookies, "user_agent": userAgent, "error": errText, "runtime": h.proxyRuntimeStatus()["status"]}
		writeJSON(w, http.StatusOK, map[string]any{"result": result})
		return
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
	}
}

func (h *Handler) saveProxyGroup(input map[string]any) (string, error) {
	cfg, err := h.store.loadProxyConfiguration()
	if err != nil {
		return "", err
	}
	id, _ := input["id"].(string)
	if strings.TrimSpace(id) == "" {
		id = newID("pg_")
	}
	index := -1
	for i, g := range cfg.Groups {
		if g["id"] == id {
			index = i
			break
		}
	}
	current := map[string]any{"id": id, "name": "", "strategy": "request_random", "rotation_interval_minutes": 0, "enabled": true, "notes": "", "nodes": []any{}}
	if index >= 0 {
		current = cloneMap(cfg.Groups[index])
	}
	for _, key := range []string{"name", "strategy", "rotation_interval_minutes", "enabled", "notes", "nodes"} {
		if value, ok := input[key]; ok {
			current[key] = value
		}
	}
	if strings.TrimSpace(fmt.Sprint(current["name"])) == "" {
		current["name"] = "代理组"
	}
	strategy := fmt.Sprint(current["strategy"])
	if strategy != "request_random" && strategy != "time_window" && strategy != "round_robin" {
		return "", errors.New("代理组策略无效")
	}
	nodes := []map[string]any{}
	for _, raw := range anySlice(current["nodes"]) {
		node, _ := raw.(map[string]any)
		normalized, err := normalizeProxyURL(fmt.Sprint(node["url"]))
		if err != nil {
			return "", err
		}
		nodeID, _ := node["id"].(string)
		if nodeID == "" {
			nodeID = newID("pn_")
		}
		nodes = append(nodes, map[string]any{"id": nodeID, "name": fmt.Sprint(node["name"]), "url": normalized, "enabled": node["enabled"] != false, "image_concurrency_limit": toInt(node["image_concurrency_limit"], 0), "notes": fmt.Sprint(node["notes"]), "health": map[string]any{"state": "unknown", "checked_at": nil, "latency_ms": nil, "error": nil}})
	}
	current["nodes"] = nodes
	if index >= 0 {
		cfg.Groups[index] = current
	} else {
		cfg.Groups = append(cfg.Groups, current)
	}
	return id, h.store.saveProxyConfiguration(cfg)
}

func (h *Handler) testProxy(ctx context.Context, proxyURL string) map[string]any {
	result := map[string]any{"ok": false, "status": 0, "latency_ms": 0, "error": nil, "proxy_source": "input", "has_proxy": strings.TrimSpace(proxyURL) != ""}
	var resolution proxyResolution
	if strings.TrimSpace(proxyURL) == "" {
		// 空地址表示测试当前生效出口，复用业务请求的系统代理、默认代理和直连解析。
		resolution = h.store.resolveProxyForAccount(nil, false)
	} else {
		normalized, err := normalizeProxyURL(proxyURL)
		if err != nil {
			result["error"] = err.Error()
			return result
		}
		effective, _, _, err := h.store.settingsSnapshot()
		if err != nil {
			result["error"] = "读取代理设置失败"
			return result
		}
		runtimeConfig, _ := effective["proxy_runtime"].(map[string]any)
		resolution = proxyResolution{ProxyURL: normalized, Source: "input", SkipSSLVerify: runtimeConfig["skip_ssl_verify"] == true}
	}
	result["proxy_source"] = resolution.Source
	result["has_proxy"] = resolution.ProxyURL != ""
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://chatgpt.com/api/auth/csrf", nil)
	if err != nil {
		result["error"] = "创建代理测试请求失败"
		return result
	}
	request.Header.Set("User-Agent", "Mozilla/5.0 (chatgpt2api proxy test)")
	client := h.store.httpClientForResolution(resolution, 8*time.Second)
	start := time.Now()
	resp, err := client.Do(request)
	result["latency_ms"] = int(time.Since(start).Milliseconds())
	if err != nil {
		result["error"] = sanitizeDiagnosticText(err.Error())
		return result
	}
	defer resp.Body.Close()
	result["status"] = resp.StatusCode
	result["ok"] = resp.StatusCode >= 200 && resp.StatusCode < 400
	if result["ok"] == false {
		result["error"] = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return result
}
