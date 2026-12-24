package admin

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

//go:embed default_prompts.json
var bundledPromptFS embed.FS

type promptSourceDef struct{ ID, Name, Homepage, UpstreamURL string }

var defaultPromptSources = []promptSourceDef{
	{"banana-prompt-quicker", "Banana Prompt Quicker", "https://glidea.github.io/banana-prompt-quicker/", "https://glidea.github.io/banana-prompt-quicker/prompts.json"},
	{"davidwu-gpt-image2-prompts", "DavidWu GPT Image 2 Prompts", "https://github.com/davidwuw0811-boop/awesome-gpt-image2-prompts", "https://raw.githubusercontent.com/davidwuw0811-boop/awesome-gpt-image2-prompts/main/prompts.json"},
	{"awesome-gpt-image", "Awesome GPT Image", "https://github.com/ZeroLu/awesome-gpt-image", "https://raw.githubusercontent.com/ZeroLu/awesome-gpt-image/main/README.zh-CN.md"},
	{"awesome-gpt4o-image-prompts", "Awesome GPT-4o Image Prompts", "https://github.com/ImgEdify/Awesome-GPT4o-Image-Prompts", "https://raw.githubusercontent.com/ImgEdify/Awesome-GPT4o-Image-Prompts/main/README.zh-CN.md"},
	{"youmind-gpt-image-2", "YouMind GPT Image 2", "https://github.com/YouMind-OpenLab/awesome-gpt-image-2", "https://raw.githubusercontent.com/YouMind-OpenLab/awesome-gpt-image-2/main/README_zh.md"},
	{"youmind-nano-banana-pro", "YouMind Nano Banana Pro", "https://github.com/YouMind-OpenLab/awesome-nano-banana-pro-prompts", "https://raw.githubusercontent.com/YouMind-OpenLab/awesome-nano-banana-pro-prompts/main/README_zh.md"},
}

type promptCache struct {
	RegistryRevision string                      `json:"registry_revision"`
	GeneratedAt      string                      `json:"generated_at"`
	ItemsBySource    map[string][]map[string]any `json:"items_by_source"`
	Status           map[string]map[string]any   `json:"status"`
}

func (s *Store) promptSettings() (map[string]bool, error) {
	enabled := map[string]bool{}
	for _, src := range defaultPromptSources {
		enabled[src.ID] = true
	}
	rows, err := s.db.Query(`SELECT id,enabled FROM prompt_sources`)
	if err != nil {
		return enabled, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var flag int
		if err := rows.Scan(&id, &flag); err != nil {
			return enabled, err
		}
		enabled[id] = flag != 0
	}
	return enabled, rows.Err()
}
func (s *Store) listPromptSourceSettings() []map[string]any {
	enabled, _ := s.promptSettings()
	result := []map[string]any{}
	for i, src := range defaultPromptSources {
		result = append(result, map[string]any{"id": src.ID, "enabled": enabled[src.ID], "sort_order": i * 10})
	}
	return result
}
func (s *Store) setPromptSourceEnabled(id string, enabled bool) error {
	for _, src := range defaultPromptSources {
		if src.ID == id {
			_, err := s.db.Exec(`INSERT INTO prompt_sources(id,enabled,sort_order,updated_at) VALUES(?,?,0,?) ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled,updated_at=excluded.updated_at`, id, enabled, time.Now().UTC().Format(time.RFC3339Nano))
			return err
		}
	}
	return errors.New("提示词源不存在")
}

func (s *Store) loadPromptCache() (promptCache, error) {
	cache := promptCache{ItemsBySource: map[string][]map[string]any{}, Status: map[string]map[string]any{}}
	var raw string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE name='prompt_library_cache'`).Scan(&raw)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no rows") {
			return s.seedBundledPrompts(cache)
		}
		return cache, err
	}
	if err := json.Unmarshal([]byte(raw), &cache); err != nil {
		return cache, err
	}
	if len(cache.ItemsBySource) == 0 {
		return s.seedBundledPrompts(cache)
	}
	return cache, nil
}
func (s *Store) seedBundledPrompts(cache promptCache) (promptCache, error) {
	raw, err := bundledPromptFS.ReadFile("default_prompts.json")
	if err != nil {
		return cache, err
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		return cache, err
	}
	itemsRaw, _ := document["prompts"].([]any)
	items := make([]map[string]any, 0, len(itemsRaw))
	for _, entry := range itemsRaw {
		rawItem, _ := entry.(map[string]any)
		title := textValue(rawItem["title"])
		prompt := textValue(rawItem["prompt"])
		if title == "" || prompt == "" {
			continue
		}
		id := textValue(rawItem["id"])
		if id == "" {
			sum := sha256.Sum256([]byte(title + "\n" + prompt))
			id = hex.EncodeToString(sum[:8])
		}
		preview := absolutePromptURL(defaultPromptSources[0].UpstreamURL, textValue(rawItem["preview"]))
		items = append(items, map[string]any{"id": "banana-prompt-quicker:" + id, "source_id": "banana-prompt-quicker", "source_name": defaultPromptSources[0].Name, "title": title, "prompt": prompt, "description": textValue(rawItem["description"]), "preview": preview, "link": defaultPromptSources[0].Homepage, "author": textValue(rawItem["author"]), "category": textValue(rawItem["category"]), "sub_category": textValue(rawItem["sub_category"]), "tags": stringSlice(rawItem["tags"]), "reference_image_urls": []string{}, "image_mode": normalizeImageMode(textValue(rawItem["image_mode"])), "image_model": textValue(rawItem["image_model"]), "image_size": textValue(rawItem["image_size"]), "image_count": optionalPositiveInt(rawItem["image_count"]), "created_at": textValue(rawItem["created_at"])})
	}
	cache.ItemsBySource["banana-prompt-quicker"] = items
	cache.Status["banana-prompt-quicker"] = map[string]any{"last_sync_at": time.Now().UTC().Format(time.RFC3339Nano), "last_error": "", "last_fetch_ms": 0}
	if err := s.savePromptCache(cache); err != nil {
		return cache, err
	}
	return cache, nil
}
func (s *Store) savePromptCache(cache promptCache) error {
	encoded, err := json.Marshal(cache)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO settings(name,value,updated_at) VALUES('prompt_library_cache',?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, string(encoded), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func absolutePromptURL(base, value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		return value
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return value
	}
	relative, err := url.Parse(value)
	if err != nil {
		return value
	}
	return parsed.ResolveReference(relative).String()
}
func textValue(value any) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}
func stringSlice(value any) []string {
	list, ok := value.([]any)
	if !ok {
		if direct, ok := value.([]string); ok {
			return direct
		}
		return []string{}
	}
	result := []string{}
	for _, item := range list {
		if text := textValue(item); text != "" {
			result = append(result, text)
		}
	}
	return result
}
func optionalPositiveInt(value any) any {
	switch n := value.(type) {
	case float64:
		if n >= 1 {
			return int(n)
		}
	case string:
		var i int
		if _, err := fmt.Sscan(n, &i); err == nil && i >= 1 {
			return i
		}
	}
	return nil
}
func normalizeImageMode(value string) string {
	switch strings.ToLower(value) {
	case "generate", "image", "text-to-image", "t2i":
		return "generate"
	case "edit", "image-to-image", "i2i":
		return "edit"
	}
	return ""
}

func (h *Handler) promptView() map[string]any {
	cache, _ := h.store.loadPromptCache()
	enabled, _ := h.store.promptSettings()
	sources := make([]map[string]any, 0, len(defaultPromptSources))
	items := []map[string]any{}
	errorsList := []map[string]any{}
	enabledCount, cachedCount := 0, 0
	for index, src := range defaultPromptSources {
		sourceItems := cache.ItemsBySource[src.ID]
		cached := len(sourceItems) > 0
		status := cache.Status[src.ID]
		lastError := textValue(status["last_error"])
		state, label, message, tone := "pending", "待同步", "提示词源等待首次同步", "muted"
		if !enabled[src.ID] {
			state, label, message, tone = "disabled", "已停用", "提示词源已停用", "muted"
		} else if lastError != "" && cached {
			state, label, message, tone = "cached", "缓存可用", "同步失败，继续使用本地缓存", "warning"
		} else if lastError != "" {
			state, label, message, tone = "failed", "同步失败", "同步失败，当前没有可用缓存", "danger"
		} else if cached {
			state, label, message, tone = "synced", "已同步", "提示词源已更新到本地", "success"
		}
		if enabled[src.ID] {
			enabledCount++
			items = append(items, sourceItems...)
			if lastError != "" {
				errorsList = append(errorsList, map[string]any{"id": src.ID, "name": src.Name, "error": lastError})
			}
		}
		if cached {
			cachedCount++
		}
		sources = append(sources, map[string]any{"id": src.ID, "name": src.Name, "url": src.UpstreamURL, "homepage": src.Homepage, "enabled": enabled[src.ID], "built_in": true, "sort_order": index * 10, "prompt_count": len(sourceItems), "cached": cached, "sync_state": state, "sync_label": label, "sync_message": message, "sync_tone": tone, "last_sync_at": textValue(status["last_sync_at"]), "last_error": lastError, "last_fetch_ms": status["last_fetch_ms"]})
	}
	revisionData, _ := json.Marshal(map[string]any{"registry_revision": cache.RegistryRevision, "sources": h.store.listPromptSourceSettings()})
	sum := sha256.Sum256(revisionData)
	revision := hex.EncodeToString(sum[:12])
	failed := len(errorsList)
	succeeded := max(0, enabledCount-failed)
	summaryStatus, summaryTone := "success", "success"
	if failed > 0 && succeeded == 0 {
		summaryStatus, summaryTone = "failed", "danger"
	} else if failed > 0 {
		summaryStatus, summaryTone = "partial", "warning"
	}
	message := fmt.Sprintf("词源同步完成：成功 %d，共 %d 条提示词", succeeded, len(items))
	if failed > 0 && succeeded == 0 {
		message = fmt.Sprintf("词源同步失败：%d 个词源失败，已保留可用的本地缓存", failed)
	} else if failed > 0 {
		message = fmt.Sprintf("词源同步完成：成功 %d，失败 %d，共 %d 条提示词", succeeded, failed, len(items))
	}
	return map[string]any{"schema_version": 1, "generated_at": time.Now().UTC().Format(time.RFC3339Nano), "revision": revision, "registry_revision": cache.RegistryRevision, "registry_generated_at": cache.GeneratedAt, "synced": cachedCount > 0, "prompt_count": len(items), "source_count": len(sources), "enabled_source_count": enabledCount, "cached_source_count": cachedCount, "source_error_count": failed, "sync_summary": map[string]any{"status": summaryStatus, "tone": summaryTone, "total": enabledCount, "succeeded": succeeded, "failed": failed, "message": message}, "source_errors": errorsList, "items": items, "sources": sources}
}

func (h *Handler) servePrompts(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/prompts" {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		if h.identity(r) == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
			return
		}
		writeJSON(w, http.StatusOK, h.promptView())
		return
	}
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if r.URL.Path == "/api/admin/prompt-sources/refresh" {
		if err := h.refreshPromptRegistry(); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, h.promptView())
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/admin/prompt-sources/")
	refresh := strings.HasSuffix(id, "/refresh")
	id = strings.TrimSuffix(id, "/refresh")
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "提示词源编号无效"})
		return
	}
	known := false
	for _, src := range defaultPromptSources {
		if src.ID == id {
			known = true
		}
	}
	if !known {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "提示词源不存在"})
		return
	}
	if refresh {
		if err := h.refreshPromptRegistry(); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
	} else {
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		if input.Enabled != nil {
			if err := h.store.setPromptSourceEnabled(id, *input.Enabled); err != nil {
				writeStoreError(w, err)
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, h.promptView())
}

func (h *Handler) refreshPromptRegistry() error {
	base := strings.TrimSpace(os.Getenv("PROMPT_LIBRARY_REGISTRY_URL"))
	if base == "" {
		base = "https://raw.githubusercontent.com/yukkcat/image-prompts/main/dist"
	}
	base = strings.TrimRight(base, "/")
	manifestBytes, err := h.fetchLimited(base+"/manifest.json", 128*1024)
	if err != nil {
		return err
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return errors.New("提示词注册表清单不是有效 JSON")
	}
	if int(toInt(manifest["schemaVersion"], 0)) != 1 {
		return errors.New("提示词注册表版本不受支持")
	}
	promptsPath := textValue(manifest["promptsPath"])
	if promptsPath == "" || strings.Contains(promptsPath, "..") {
		return errors.New("提示词注册表清单路径无效")
	}
	payload, err := h.fetchLimited(base+"/"+strings.TrimLeft(promptsPath, "/"), 8*1024*1024)
	if err != nil {
		return err
	}
	rawSources, _ := manifest["sources"].([]any)
	encodedSources, err := json.Marshal(rawSources)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(append(encodedSources, payload...))
	if hex.EncodeToString(sum[:]) != strings.ToLower(textValue(manifest["registryHash"])) {
		return errors.New("提示词注册表清单与内容校验不一致")
	}
	var rawItems []map[string]any
	if err := json.Unmarshal(payload, &rawItems); err != nil {
		return errors.New("提示词注册表内容不是有效数组")
	}
	sourceNames := map[string]string{}
	for _, src := range defaultPromptSources {
		sourceNames[src.ID] = src.Name
	}
	cache := promptCache{RegistryRevision: textValue(manifest["registryHash"]), GeneratedAt: textValue(manifest["generatedAt"]), ItemsBySource: map[string][]map[string]any{}, Status: map[string]map[string]any{}}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, raw := range rawItems {
		sourceID := textValue(raw["sourceId"])
		id := textValue(raw["id"])
		title := textValue(raw["title"])
		prompt := textValue(raw["prompt"])
		if sourceID == "" || id == "" || title == "" || prompt == "" {
			continue
		}
		tags := stringSlice(raw["tags"])
		category, sub := "", ""
		if len(tags) > 0 {
			category = tags[0]
		}
		if len(tags) > 1 {
			sub = tags[1]
		}
		item := map[string]any{"id": id, "source_id": sourceID, "source_name": sourceNames[sourceID], "title": title, "prompt": prompt, "description": textValue(raw["description"]), "preview": textValue(raw["coverUrl"]), "link": textValue(raw["sourceUrl"]), "author": textValue(raw["author"]), "category": category, "sub_category": sub, "tags": tags, "reference_image_urls": stringSlice(raw["referenceImageUrls"]), "image_mode": normalizeImageMode(textValue(raw["imageMode"])), "image_model": textValue(raw["imageModel"]), "image_size": textValue(raw["imageSize"]), "image_count": optionalPositiveInt(raw["imageCount"]), "created_at": textValue(raw["createdAt"])}
		cache.ItemsBySource[sourceID] = append(cache.ItemsBySource[sourceID], item)
	}
	keys := make([]string, 0, len(cache.ItemsBySource))
	for id := range cache.ItemsBySource {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	for _, id := range keys {
		cache.Status[id] = map[string]any{"last_sync_at": now, "last_error": "", "last_fetch_ms": 0}
	}
	return h.store.savePromptCache(cache)
}

func (h *Handler) fetchLimited(address string, limit int64) ([]byte, error) {
	client := h.store.HTTPClientDefault(30*time.Second, true)
	response, err := client.Get(address)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("请求提示词源失败：HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("提示词源响应超过大小限制")
	}
	return data, nil
}

var _ = bytes.MinRead
