package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultSettingsJSON = `{
  "proxy_runtime": {"enabled": false, "mode": "direct", "allow_system_proxy": false, "configured_proxy_url": "", "resource_proxy_url": "", "skip_ssl_verify": false, "reset_session_status_codes": [403], "clearance": {"enabled": false, "mode": "none", "cf_cookies": "", "cf_clearance": "", "user_agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36", "browser": "chrome", "flaresolverr_url": "", "timeout_sec": 60, "refresh_interval": 3600, "warm_up_on_start": false}},
  "base_url": "", "refresh_account_interval_minute": 5,
  "image_retention_hours": 24, "log_retention_hours": 24,
  "image_cleanup_interval_minutes": 30, "log_cleanup_interval_minutes": 30,
  "console_request_timeout_secs": 600, "image_poll_timeout_secs": 60, "image_stream_timeout_secs": 80,
  "image_poll_initial_wait_secs": 5.0, "image_poll_interval_secs": 5.0,
  "image_account_concurrency": 1, "thread_tokens": 120, "image_task_workers": 16, "image_task_queue_size": 256, "image_response_processing_concurrency": 16, "image_response_processing_queue_size": 256, "image_max_n": 4,
  "gif_models": ["gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst"], "account_processing_concurrency": 30,
  "image_account_retry_enabled": true, "image_upscale_enabled": false,
  "image_resolution_2k_enabled": false, "image_resolution_4k_enabled": false,
  "image_upscale_engine": "sharp_lanczos3", "image_max_account_attempts": 4,
  "image_policy_cooldown_enabled": true, "image_policy_violation_threshold": 3,
  "image_policy_cooldown_minutes": 10, "image_remove_conversation_after_result": false,
  "image_settle_enabled": true, "image_settle_secs": 5.0,
  "auto_remove_invalid_accounts": true, "auto_remove_rate_limited_accounts": false,
  "log_levels": [], "global_system_prompt": "", "sensitive_words": [],
  "ai_review": {"enabled": false, "base_url": "", "api_key": "", "model": "", "prompt": ""},
  "image_storage": {"enabled": false, "mode": "local", "webdav_url": "", "webdav_username": "", "webdav_password": "", "webdav_root_path": "chatgpt2api/images", "public_base_url": "", "cfbed_endpoints": [{"id": "cfbed-default", "api_url": "", "password": ""}], "r2_account_id": "", "r2_access_key_id": "", "r2_secret_access_key": "", "r2_bucket": "", "r2_prefix": "images", "r2_public_base_url": ""},
  "genbox_push": {"enabled": false, "base_url": "", "source_id": "", "push_key": "", "timeout_secs": 20, "auto_push_after_studio": false},
  "chat_completion_cache": {"enabled": true, "ttl_seconds": 60, "max_entries": 256, "dedupe_inflight": true, "stream_cache": true, "normalize_messages": true, "drop_adjacent_duplicates": true, "drop_assistant_history": false},
  "third_party_apps": {"infinite_canvas": {"enabled": false, "url": "https://canvas.best"}}
}`

var sensitiveSettingPaths = map[string]bool{
	"ai_review.api_key": true, "image_storage.webdav_password": true,
	"image_storage.cfbed_endpoints": true, "genbox_push.push_key": true,
	"proxy_runtime.clearance.cf_cookies": true, "proxy_runtime.clearance.cf_clearance": true,
}

func defaultSettings() map[string]any {
	var value map[string]any
	if err := json.Unmarshal([]byte(defaultSettingsJSON), &value); err != nil {
		panic(err)
	}
	return value
}

func deepMerge(dst, patch map[string]any) map[string]any {
	result := cloneMap(dst)
	for key, value := range patch {
		if strings.HasPrefix(key, "has_") || key == "provider" || key == "revision" {
			continue
		}
		if child, ok := value.(map[string]any); ok {
			if current, ok := result[key].(map[string]any); ok {
				result[key] = deepMerge(current, child)
			} else {
				result[key] = cloneMap(child)
			}
		} else {
			result[key] = value
		}
	}
	return result
}

func cloneMap(source map[string]any) map[string]any {
	result := make(map[string]any, len(source))
	for key, value := range source {
		if child, ok := value.(map[string]any); ok {
			result[key] = cloneMap(child)
		} else if list, ok := value.([]any); ok {
			copied := make([]any, len(list))
			for i, item := range list {
				if m, ok := item.(map[string]any); ok {
					copied[i] = cloneMap(m)
				} else {
					copied[i] = item
				}
			}
			result[key] = copied
		} else if list, ok := value.([]map[string]any); ok {
			copied := make([]map[string]any, len(list))
			for i, item := range list {
				copied[i] = cloneMap(item)
			}
			result[key] = copied
		} else if list, ok := value.([]string); ok {
			result[key] = append([]string(nil), list...)
		} else if list, ok := value.([]int); ok {
			result[key] = append([]int(nil), list...)
		} else {
			result[key] = value
		}
	}
	return result
}

func (s *Store) loadStoredSettings() (map[string]any, error) {
	var raw string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE name='system_settings'`).Scan(&raw)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no rows") {
			return map[string]any{}, nil
		}
		return nil, err
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil, fmt.Errorf("解析设置失败：%w", err)
	}
	return stored, nil
}

func (s *Store) settingsSnapshot() (effective map[string]any, stored map[string]any, revision string, err error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if s.settingsCache != nil && time.Since(s.settingsAt) < 2*time.Second {
		entry := s.settingsCache
		return cloneMap(entry.effective), cloneMap(entry.stored), entry.revision, nil
	}
	stored, err = s.loadStoredSettings()
	if err != nil {
		return
	}
	effective = normalizeEffectiveSettings(deepMerge(defaultSettings(), stored))
	applyEnvironmentSettings(effective, stored)
	encoded, _ := json.Marshal(effective)
	sum := sha256.Sum256(encoded)
	revision = hex.EncodeToString(sum[:8])
	s.settingsCache = &settingsCacheEntry{effective: cloneMap(effective), stored: cloneMap(stored), revision: revision}
	s.settingsAt = time.Now()
	return
}

func applyEnvironmentSettings(effective, stored map[string]any) {
	if baseURL := strings.TrimSpace(os.Getenv("CHATGPT2API_BASE_URL")); baseURL != "" {
		effective["base_url"] = baseURL
	}
	if !pathExistsIn(stored, "thread_tokens") {
		if configured := strings.TrimSpace(os.Getenv("CHATGPT2API_THREAD_TOKENS")); configured != "" {
			if value, err := strconv.Atoi(configured); err == nil && value > 0 {
				effective["thread_tokens"] = value
			}
		}
	}
}

func normalizeEffectiveSettings(effective map[string]any) map[string]any {
	if storage, ok := effective["image_storage"].(map[string]any); ok {
		endpoints := anySlice(storage["cfbed_endpoints"])
		if len(endpoints) == 0 {
			storage["cfbed_endpoints"] = []any{map[string]any{"id": "cfbed-default", "api_url": "", "password": ""}}
		}
	}
	if proxy, ok := effective["proxy_runtime"].(map[string]any); ok {
		if clearance, ok := proxy["clearance"].(map[string]any); ok {
			if textValue(clearance["browser"]) == "" {
				clearance["browser"] = "chrome"
			}
			if textValue(clearance["user_agent"]) == "" {
				clearance["user_agent"] = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"
			}
		}
	}
	return effective
}

type numericSettingSpec struct {
	Min  any
	Max  any
	Unit string
}

var publicImageModelOptions = []string{
	"codex-gpt-image-2",
	"gpt-image-2",
	"gpt-image-2.5",
	"gpt-image-2.5-flare",
	"gpt-image-2.5-sunburst",
	"gpt-image-2.6",
	"gpt-image-2.6-flare",
	"gpt-image-2.6-sunburst",
	"plus-codex-gpt-image-2",
	"pro-codex-gpt-image-2",
	"team-codex-gpt-image-2",
}

var numericSettingSpecs = map[string]numericSettingSpec{
	"proxy_runtime.clearance.timeout_sec":       {Min: 1, Unit: "seconds"},
	"proxy_runtime.clearance.refresh_interval":  {Min: 60, Unit: "seconds"},
	"refresh_account_interval_minute":           {Min: 1, Unit: "minutes"},
	"image_retention_hours":                     {Min: 1, Unit: "hours"},
	"log_retention_hours":                       {Min: 1, Unit: "hours"},
	"image_cleanup_interval_minutes":            {Min: 1, Unit: "minutes"},
	"log_cleanup_interval_minutes":              {Min: 1, Unit: "minutes"},
	"console_request_timeout_secs":              {Min: 30, Max: 3600, Unit: "seconds"},
	"image_poll_timeout_secs":                   {Min: 1, Unit: "seconds"},
	"image_stream_timeout_secs":                 {Min: 1, Unit: "seconds"},
	"image_poll_initial_wait_secs":              {Min: 0.0, Max: 60.0, Unit: "seconds"},
	"image_poll_interval_secs":                  {Min: 0.5, Max: 60.0, Unit: "seconds"},
	"image_account_concurrency":                 {Min: 1, Max: 10},
	"image_task_workers":                        {Min: 1, Max: 256},
	"image_task_queue_size":                     {Min: 1, Max: 1024},
	"image_response_processing_concurrency": {Min: 1, Max: 256},
	"image_response_processing_queue_size":  {Min: 1, Max: 4096},
	"thread_tokens":                             {Min: 1},
	"image_max_n":                               {Min: 1, Max: 99},
	"account_processing_concurrency":            {Min: 1, Max: 100},
	"image_max_account_attempts":                {Min: 2},
	"image_policy_violation_threshold":          {Min: 1, Max: 100},
	"image_policy_cooldown_minutes":             {Min: 1, Max: 10080, Unit: "minutes"},
	"image_settle_secs":                         {Min: 0.5, Unit: "seconds"},
	"session_json_auto_import.limit":            {Min: 1, Max: 100},
	"session_json_auto_import.interval_seconds": {Min: 30, Max: 86400, Unit: "seconds"},
}

var settingOptions = map[string][]string{
	"proxy_runtime.mode":           {"direct", "system", "configured"},
	"proxy_runtime.clearance.mode": {"none", "manual", "flaresolverr"},
	"gif_models":                   publicImageModelOptions,
	"image_upscale_engine":         {"sharp_lanczos3", "pillow_lanczos"},
	"log_levels":                   {"debug", "info", "warning", "error"},
	"image_storage.mode":           {"local", "webdav", "both", "r2", "cfbed"},
}

func settingMetadata(value map[string]any, stored map[string]any) map[string]any {
	result := map[string]any{}
	envBaseURL := strings.TrimSpace(os.Getenv("CHATGPT2API_BASE_URL")) != ""
	envThreadTokens := strings.TrimSpace(os.Getenv("CHATGPT2API_THREAD_TOKENS")) != ""
	var walk func(prefix string, current map[string]any)
	walk = func(prefix string, current map[string]any) {
		for key, item := range current {
			path := key
			if prefix != "" {
				path = prefix + "." + key
			}
			if child, ok := item.(map[string]any); ok {
				walk(path, child)
				continue
			}
			source := "default"
			if pathExistsIn(stored, path) {
				source = "configured"
			}
			if path == "thread_tokens" && source == "default" && envThreadTokens {
				source = "environment"
			}
			readOnly := false
			if path == "base_url" && envBaseURL {
				source = "environment"
				readOnly = true
			}
			meta := map[string]any{"source": source, "default": item, "min": nil, "max": nil, "options": []string{}, "unit": nil, "read_only": readOnly, "restart_required": path == "console_request_timeout_secs", "sensitive": sensitiveSettingPaths[path]}
			if spec, ok := numericSettingSpecs[path]; ok {
				meta["min"] = spec.Min
				meta["max"] = spec.Max
				if spec.Unit != "" {
					meta["unit"] = spec.Unit
				}
			}
			if options, ok := settingOptions[path]; ok {
				meta["options"] = options
			}
			result[path] = meta
		}
	}
	walk("", value)
	return result
}

func pathExistsIn(source map[string]any, path string) bool {
	var current any = source
	for _, part := range strings.Split(path, ".") {
		mapping, ok := current.(map[string]any)
		if !ok {
			return false
		}
		value, exists := mapping[part]
		if !exists {
			return false
		}
		current = value
	}
	return true
}

func settingsView(effective, stored map[string]any, revision string) map[string]any {
	return map[string]any{"schema_version": 1, "generated_at": time.Now().UTC().Format(time.RFC3339Nano), "revision": revision, "settings": maskSensitiveSettings(effective), "fields": settingMetadata(effective, stored)}
}

func maskSensitiveSettings(effective map[string]any) map[string]any {
	result := cloneMap(effective)
	if review, ok := result["ai_review"].(map[string]any); ok {
		review["has_api_key"] = strings.TrimSpace(fmt.Sprint(review["api_key"])) != "" && fmt.Sprint(review["api_key"]) != "<nil>"
		review["api_key"] = ""
	}
	if storage, ok := result["image_storage"].(map[string]any); ok {
		storage["has_webdav_password"] = strings.TrimSpace(fmt.Sprint(storage["webdav_password"])) != "" && fmt.Sprint(storage["webdav_password"]) != "<nil>"
		storage["webdav_password"] = ""
		if endpoints, ok := storage["cfbed_endpoints"].([]any); ok {
			for _, raw := range endpoints {
				if endpoint, ok := raw.(map[string]any); ok {
					endpoint["has_password"] = strings.TrimSpace(fmt.Sprint(endpoint["password"])) != "" && fmt.Sprint(endpoint["password"]) != "<nil>"
					endpoint["password"] = ""
				}
			}
		} else if endpoints, ok := storage["cfbed_endpoints"].([]map[string]any); ok {
			for _, endpoint := range endpoints {
				endpoint["has_password"] = strings.TrimSpace(fmt.Sprint(endpoint["password"])) != "" && fmt.Sprint(endpoint["password"]) != "<nil>"
				endpoint["password"] = ""
			}
		}
	}
	if push, ok := result["genbox_push"].(map[string]any); ok {
		push["has_push_key"] = strings.TrimSpace(fmt.Sprint(push["push_key"])) != "" && fmt.Sprint(push["push_key"]) != "<nil>"
		push["push_key"] = ""
	}
	if proxy, ok := result["proxy_runtime"].(map[string]any); ok {
		if clearance, ok := proxy["clearance"].(map[string]any); ok {
			clearance["has_cf_cookies"] = strings.TrimSpace(fmt.Sprint(clearance["cf_cookies"])) != "" && fmt.Sprint(clearance["cf_cookies"]) != "<nil>"
			clearance["has_cf_clearance"] = strings.TrimSpace(fmt.Sprint(clearance["cf_clearance"])) != "" && fmt.Sprint(clearance["cf_clearance"]) != "<nil>"
			clearance["cf_cookies"] = ""
			clearance["cf_clearance"] = ""
		}
	}
	return result
}

func (s *Store) saveStoredSettings(settings map[string]any) error {
	encoded, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO settings(name,value,updated_at) VALUES('system_settings',?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, string(encoded), time.Now().UTC().Format(time.RFC3339Nano))
	if err == nil {
		s.settingsMu.Lock()
		s.settingsCache = nil
		s.settingsMu.Unlock()
		s.notifyImageResponseProcessingSettingsChanged()
		s.userAPIModelMu.Lock()
		s.userAPIModelCache = nil
		s.userAPIModelMu.Unlock()
	}
	return err
}

func validateSettingsPatch(patch map[string]any) error {
	allowed := map[string]bool{"revision": true, "proxy_runtime": true, "base_url": true, "refresh_account_interval_minute": true, "image_retention_hours": true, "log_retention_hours": true, "image_cleanup_interval_minutes": true, "log_cleanup_interval_minutes": true, "console_request_timeout_secs": true, "image_poll_timeout_secs": true, "image_stream_timeout_secs": true, "image_poll_initial_wait_secs": true, "image_poll_interval_secs": true, "image_account_concurrency": true, "thread_tokens": true, "image_task_workers": true, "image_task_queue_size": true, "image_response_processing_concurrency": true, "image_response_processing_queue_size": true, "image_max_n": true, "gif_models": true, "account_processing_concurrency": true, "image_account_retry_enabled": true, "image_upscale_enabled": true, "image_resolution_2k_enabled": true, "image_resolution_4k_enabled": true, "image_upscale_engine": true, "image_max_account_attempts": true, "image_policy_cooldown_enabled": true, "image_policy_violation_threshold": true, "image_policy_cooldown_minutes": true, "image_remove_conversation_after_result": true, "image_settle_enabled": true, "image_settle_secs": true, "auto_remove_invalid_accounts": true, "auto_remove_rate_limited_accounts": true, "log_levels": true, "global_system_prompt": true, "sensitive_words": true, "ai_review": true, "image_storage": true, "genbox_push": true, "third_party_apps": true, "chat_completion_cache": true}
	for key := range patch {
		if !allowed[key] {
			return fmt.Errorf("不支持的设置字段：%s", key)
		}
	}
	for key, value := range patch {
		if key == "revision" {
			continue
		}
		if err := validateSettingValue(key, value); err != nil {
			return err
		}
	}
	return nil
}

func validateSettingValue(path string, value any) error {
	if nested, ok := value.(map[string]any); ok {
		for key, child := range nested {
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			if err := validateSettingValue(childPath, child); err != nil {
				return err
			}
		}
		return nil
	}
	if spec, ok := numericSettingSpecs[path]; ok {
		number, valid := settingNumber(value)
		if !valid {
			return fmt.Errorf("设置 %s 必须是数字", path)
		}
		if minimum, valid := settingNumber(spec.Min); valid && number < minimum {
			return fmt.Errorf("设置 %s 不能小于 %v", path, spec.Min)
		}
		if maximum, valid := settingNumber(spec.Max); valid && number > maximum {
			return fmt.Errorf("设置 %s 不能大于 %v", path, spec.Max)
		}
		if !decimalSettingPaths[path] && number != math.Trunc(number) {
			return fmt.Errorf("设置 %s 必须是整数", path)
		}
		return nil
	}
	options, hasOptions := settingOptions[path]
	if !hasOptions {
		return nil
	}
	if path == "gif_models" || path == "log_levels" {
		items, ok := value.([]any)
		if !ok {
			return fmt.Errorf("设置 %s 必须是数组", path)
		}
		for _, item := range items {
			text, ok := item.(string)
			if !ok || !containsSettingOption(options, text) {
				return fmt.Errorf("设置 %s 包含不支持的选项", path)
			}
		}
		return nil
	}
	text, ok := value.(string)
	if !ok || !containsSettingOption(options, text) {
		return fmt.Errorf("设置 %s 包含不支持的选项", path)
	}
	return nil
}

var decimalSettingPaths = map[string]bool{
	"image_poll_initial_wait_secs": true,
	"image_poll_interval_secs":     true,
	"image_settle_secs":            true,
}

func settingNumber(value any) (float64, bool) {
	switch number := value.(type) {
	case float64:
		return number, true
	case float32:
		return float64(number), true
	case int:
		return float64(number), true
	case int64:
		return float64(number), true
	case json.Number:
		parsed, err := number.Float64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

func containsSettingOption(options []string, value string) bool {
	for _, option := range options {
		if value == option {
			return true
		}
	}
	return false
}

func settingsRestartRequired(changed []string) bool {
	for _, field := range changed {
		if field == "console_request_timeout_secs" || field == "configuration" {
			return true
		}
	}
	return false
}

func (h *Handler) serveSettings(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	switch {
	case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
		effective, stored, revision, err := h.store.settingsSnapshot()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, settingsView(effective, stored, revision))
	case r.URL.Path == "/api/settings" && r.Method == http.MethodPatch:
		var patch map[string]any
		if !decodeJSON(w, r, &patch) {
			return
		}
		if err := validateSettingsPatch(patch); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if _, requested := patch["base_url"]; requested && strings.TrimSpace(os.Getenv("CHATGPT2API_BASE_URL")) != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "CHATGPT2API_BASE_URL 已配置，基础地址为只读设置"})
			return
		}
		current, stored, revision, err := h.store.settingsSnapshot()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		expected, _ := patch["revision"].(string)
		if expected != revision {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "设置版本已变化，请刷新后重试"})
			return
		}
		_ = current
		preserveBlankSensitiveSettings(patch, stored)
		next := deepMerge(stored, patch)
		if err := h.store.saveStoredSettings(next); err != nil {
			writeStoreError(w, err)
			return
		}
		if _, changed := patch["account_processing_concurrency"]; changed {
			h.notifyAccountProcessingSettingsChanged()
		}
		if _, changed := patch["thread_tokens"]; changed {
			h.notifyRequestLimiterSettingsChanged()
		}
		if _, changed := patch["image_task_workers"]; changed {
			h.notifyImageTaskSettingsChanged()
		}
		if _, changed := patch["image_task_queue_size"]; changed {
			h.notifyImageTaskSettingsChanged()
		}
		effective, stored, revision, err := h.store.settingsSnapshot()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		changed := make([]string, 0, len(patch))
		for key := range patch {
			if key != "revision" {
				changed = append(changed, key)
			}
		}
		payload := settingsView(effective, stored, revision)
		payload["changed_fields"] = changed
		payload["restart_required"] = settingsRestartRequired(changed)
		writeJSON(w, http.StatusOK, payload)
	default:
		methodNotAllowed(w)
	}
}

// preserveBlankSensitiveSettings 对齐 Python 设置服务：前端回传脱敏后的空值时，
// 继续保留已保存的凭据，只有明确填写新值才替换旧值。
func preserveBlankSensitiveSettings(patch, stored map[string]any) {
	patchStorage, ok := patch["image_storage"].(map[string]any)
	if !ok {
		return
	}
	storedStorage, _ := stored["image_storage"].(map[string]any)
	if storedStorage == nil {
		return
	}
	if strings.TrimSpace(textValue(patchStorage["webdav_password"])) == "" {
		if value := textValue(storedStorage["webdav_password"]); value != "" {
			patchStorage["webdav_password"] = value
		}
	}
	patchEndpoints, ok := patchStorage["cfbed_endpoints"].([]any)
	if !ok {
		return
	}
	storedEndpoints, _ := storedStorage["cfbed_endpoints"].([]any)
	previous := make(map[string]map[string]any, len(storedEndpoints))
	for _, raw := range storedEndpoints {
		if endpoint, ok := raw.(map[string]any); ok {
			previous[textValue(endpoint["id"])] = endpoint
		}
	}
	for _, raw := range patchEndpoints {
		endpoint, ok := raw.(map[string]any)
		if !ok || strings.TrimSpace(textValue(endpoint["password"])) != "" {
			continue
		}
		if old := previous[textValue(endpoint["id"])]; old != nil {
			if value := textValue(old["password"]); value != "" {
				endpoint["password"] = value
			}
		}
	}
}

func (h *Handler) servePublicThirdParty(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if h.identity(r) == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	effective, _, _, err := h.store.settingsSnapshot()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	apps, _ := effective["third_party_apps"].(map[string]any)
	writeJSON(w, http.StatusOK, map[string]any{"api_base_url": effective["base_url"], "console_request_timeout_secs": effective["console_request_timeout_secs"], "third_party_apps": apps})
}

func (h *Handler) serveSettingsBackup(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	switch {
	case r.URL.Path == "/api/settings/backup/export" && r.Method == http.MethodGet:
		effective, _, _, err := h.store.settingsSnapshot()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		targets, _ := h.store.listStorageTargets()
		groups, _ := h.store.ListAccountGroups()
		cpaPools, _ := h.store.loadRemoteList("cpa_pools")
		sub2apiServers, _ := h.store.loadRemoteList("sub2api_servers")
		writeJSON(w, http.StatusOK, map[string]any{"format": "chatgpt2api-system-settings", "version": 1, "generated_at": time.Now().UTC().Format(time.RFC3339Nano), "app_version": appVersion, "configuration": map[string]any{"system_settings": effective, "image_storage_targets": targets, "remote_import": map[string]any{"cpa": cpaPools, "sub2api": sub2apiServers}, "prompt_sources": h.store.listPromptSourceSettings(), "proxy_configuration": h.store.proxyConfigurationForBackup(), "account_groups": groups}})
	case r.URL.Path == "/api/settings/backup/import" && r.Method == http.MethodPost:
		var backup struct {
			Format        string         `json:"format"`
			Version       int            `json:"version"`
			Configuration map[string]any `json:"configuration"`
		}
		if !decodeJSON(w, r, &backup) {
			return
		}
		if backup.Format != "chatgpt2api-system-settings" || backup.Version != 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "配置备份格式或版本无效"})
			return
		}
		settings, ok := backup.Configuration["system_settings"].(map[string]any)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "配置备份缺少系统设置"})
			return
		}
		delete(settings, "revision")
		delete(settings, "model_catalog")
		if err := h.store.saveStoredSettings(settings); err != nil {
			writeStoreError(w, err)
			return
		}
		h.notifyAccountProcessingSettingsChanged()
		h.notifyRequestLimiterSettingsChanged()
		if err := h.restoreBackupConfiguration(backup.Configuration); err != nil {
			writeStoreError(w, err)
			return
		}
		effective, stored, revision, err := h.store.settingsSnapshot()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		payload := settingsView(effective, stored, revision)
		payload["changed_fields"] = []string{"configuration"}
		payload["restart_required"] = settingsRestartRequired([]string{"console_request_timeout_secs"})
		writeJSON(w, http.StatusOK, payload)
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) serveCleanupPreview(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if r.URL.Path != "/api/settings/retention-cleanup/preview" && r.URL.Path != "/api/settings/retention-cleanup/run" && r.URL.Path != "/api/settings/account-cleanup/preview" && r.URL.Path != "/api/settings/account-cleanup/run" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
		return
	}
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	effective, _, _, err := h.store.settingsSnapshot()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if strings.Contains(r.URL.Path, "account-cleanup") {
		invalid, rate, err := h.store.accountCleanupCandidates()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		removedInvalid, removedRate := 0, 0
		removeInvalid := effective["auto_remove_invalid_accounts"] == true
		removeRate := effective["auto_remove_rate_limited_accounts"] == true
		if !removeInvalid { invalid = 0 }
		if !removeRate { rate = 0 }
		if strings.HasSuffix(r.URL.Path, "/run") {
			if value, ok := body["auto_remove_invalid_accounts"].(bool); ok {
				removeInvalid = value
			}
			if value, ok := body["auto_remove_rate_limited_accounts"].(bool); ok {
				removeRate = value
			}
			var removeIDs []struct {
				id       string
				category string
			}
			err := h.store.ForEachUpstreamAccount(r.Context(), func(account UpstreamAccount) error {
				category := textValue(h.store.accountProjection(account)["status_category"])
				if category == "abnormal" && removeInvalid || category == "limited" && removeRate && !isTimedImageRateLimit(account.Data) {
					removeIDs = append(removeIDs, struct {
						id       string
						category string
					}{id: account.ManagementID, category: category})
				}
				return nil
			})
			if err != nil {
				writeStoreError(w, err)
				return
			}
			for _, item := range removeIDs {
				if h.store.DeleteUpstreamAccount(item.id) != nil {
					continue
				}
				if item.category == "abnormal" {
					removedInvalid++
				} else if item.category == "limited" {
					removedRate++
				}
			}
		}
		dryRun := strings.HasSuffix(r.URL.Path, "preview")
		totalRemoved := invalid + rate
		if !dryRun {
			totalRemoved = removedInvalid + removedRate
		}
		writeJSON(w, http.StatusOK, map[string]any{"invalid": invalid, "rate_limited": rate, "removed_invalid": removedInvalid, "removed_rate_limited": removedRate, "total_removed": totalRemoved, "auto_remove_invalid_accounts": removeInvalid, "auto_remove_rate_limited_accounts": removeRate, "dry_run": dryRun})
		return
	}
	imageHours := toInt(body["image_retention_hours"], 0)
	if imageHours < 1 {
		imageHours = toInt(effective["image_retention_hours"], 24)
	}
	logHours := toInt(body["log_retention_hours"], 0)
	if logHours < 1 {
		logHours = toInt(effective["log_retention_hours"], 24)
	}
	removedLogs, removedLogBytes, removedImages, size, cfbed, err := h.store.retentionCleanup(r.Context(), imageHours, logHours, strings.HasSuffix(r.URL.Path, "/run"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": map[string]any{"removed": removedLogs, "retention_hours": logHours}, "images": map[string]any{"removed": removedImages, "retention_hours": imageHours, "cfbed_records_removed": cfbed}, "total_removed": removedLogs + removedImages + cfbed, "total_size_bytes": size + removedLogBytes, "dry_run": strings.HasSuffix(r.URL.Path, "preview")})
}

func toInt(value any, fallback int) int {
	switch n := value.(type) {
	case float64:
		return int(n)
	case float32:
		return int(n)
	case int:
		return n
	case int8:
		return int(n)
	case int16:
		return int(n)
	case int32:
		return int(n)
	case int64:
		return int(n)
	case json.Number:
		if parsed, err := n.Int64(); err == nil {
			return int(parsed)
		}
	}
	return fallback
}
func errorStatus(err error) int {
	if errors.Is(err, http.ErrNoLocation) {
		return 404
	}
	return 500
}

func (h *Handler) restoreBackupConfiguration(configuration map[string]any) error {
	if remoteImport, ok := configuration["remote_import"].(map[string]any); ok {
		cpaRaw, cpaOK := remoteImport["cpa"].([]any)
		if !cpaOK {
			cpaRaw, cpaOK = remoteImport["cpa_pools"].([]any)
		}
		if cpaOK {
			items := make([]map[string]any, 0, len(cpaRaw))
			for _, entry := range cpaRaw {
				if item, ok := entry.(map[string]any); ok {
					items = append(items, cloneMap(item))
				}
			}
			if err := h.store.saveRemoteList("cpa_pools", items); err != nil {
				return err
			}
		}
		sub2apiRaw, sub2apiOK := remoteImport["sub2api"].([]any)
		if !sub2apiOK {
			sub2apiRaw, sub2apiOK = remoteImport["sub2api_servers"].([]any)
		}
		if sub2apiOK {
			items := make([]map[string]any, 0, len(sub2apiRaw))
			for _, entry := range sub2apiRaw {
				if item, ok := entry.(map[string]any); ok {
					items = append(items, cloneMap(item))
				}
			}
			if err := h.store.saveRemoteList("sub2api_servers", items); err != nil {
				return err
			}
		}
	}
	if raw, ok := configuration["image_storage_targets"].([]any); ok {
		for _, entry := range raw {
			target, _ := entry.(map[string]any)
			if target == nil {
				continue
			}
			id := textValue(target["id"])
			if id == "" {
				id = newID("r2_")
			}
			name := textValue(target["name"])
			if name == "" {
				name = id
			}
			prefix := textValue(target["prefix"])
			if prefix == "" {
				prefix = "images"
			}
			enabled := true
			if value, exists := target["enabled"].(bool); exists {
				enabled = value
			}
			expiry := toInt(target["signed_url_expiry_minutes"], 60)
			if expiry < 1 {
				expiry = 60
			}
			timeout := toInt(target["upload_timeout_secs"], 60)
			if timeout < 1 {
				timeout = 60
			}
			_, err := h.store.db.Exec(`INSERT INTO image_storage_targets(id,name,enabled,account_id,bucket,access_key_id,secret_access_key,prefix,public_base_url,signed_url_expiry_minutes,upload_timeout_secs,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,enabled=excluded.enabled,account_id=excluded.account_id,bucket=excluded.bucket,access_key_id=excluded.access_key_id,secret_access_key=excluded.secret_access_key,prefix=excluded.prefix,public_base_url=excluded.public_base_url,signed_url_expiry_minutes=excluded.signed_url_expiry_minutes,upload_timeout_secs=excluded.upload_timeout_secs,updated_at=excluded.updated_at`, id, name, enabled, textValue(target["account_id"]), textValue(target["bucket"]), textValue(target["access_key_id"]), textValue(target["secret_access_key"]), prefix, textValue(target["public_base_url"]), expiry, timeout, time.Now().UTC().Format(time.RFC3339Nano))
			if err != nil {
				return fmt.Errorf("恢复图片存储目标 %s 失败：%w", id, err)
			}
		}
	}
	if raw, ok := configuration["account_groups"].([]any); ok {
		for _, entry := range raw {
			item, _ := entry.(map[string]any)
			if item == nil {
				continue
			}
			if textValue(item["id"]) == "__ungrouped__" {
				continue
			}
			priority := toInt(item["priority"], 2)
			_, err := h.store.SaveAccountGroup(AccountGroupInput{ID: textValue(item["id"]), Name: textValue(item["name"]), Priority: priority, Enabled: item["enabled"] != false, Proxy: textValue(item["proxy"]), ProxyGroupID: textValue(item["proxy_group_id"]), Notes: textValue(item["notes"])})
			if err != nil {
				return fmt.Errorf("恢复账号分组 %s 失败：%w", textValue(item["id"]), err)
			}
		}
	}
	if raw, ok := configuration["prompt_sources"].([]any); ok {
		for _, entry := range raw {
			item, _ := entry.(map[string]any)
			id := textValue(item["id"])
			if id == "" {
				continue
			}
			if _, err := h.store.db.Exec(`INSERT INTO prompt_sources(id,enabled,sort_order,updated_at) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled,sort_order=excluded.sort_order,updated_at=excluded.updated_at`, id, item["enabled"] != false, toInt(item["sort_order"], 0), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				return err
			}
		}
	}
	if proxy, ok := configuration["proxy_configuration"].(map[string]any); ok {
		cfg, err := h.store.loadProxyConfiguration()
		if err != nil {
			return err
		}
		cfg.DefaultReference = backupProxyReference(textValue(proxy["proxy"]))
		cfg.FallbackReference = backupProxyReference(textValue(proxy["fallback_proxy"]))
		if rawGroups, ok := proxy["proxy_groups"].([]any); ok {
			groups := make([]map[string]any, 0, len(rawGroups))
			for _, entry := range rawGroups {
				group, _ := entry.(map[string]any)
				if group != nil {
					groups = append(groups, cloneMap(group))
				}
			}
			cfg.Groups = groups
		}
		if err := h.store.saveProxyConfiguration(cfg); err != nil {
			return err
		}
	}
	return nil
}
func backupProxyReference(value string) map[string]any {
	value = strings.TrimSpace(value)
	if value == "" || value == "direct" {
		return directReference()
	}
	if strings.HasPrefix(value, "group:") {
		return map[string]any{"mode": "group", "group_id": strings.TrimPrefix(value, "group:"), "url": ""}
	}
	return map[string]any{"mode": "custom", "group_id": "", "url": value}
}
