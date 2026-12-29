package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"chatgptapi/internal/chatgpt"
)

var fallbackImageModels = []string{"gpt-image-2", "gpt-image-2.5", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst"}
var fallbackChatModels = []string{"gpt-5.6", "auto"}

type userAPIModelCacheEntry struct {
	models    map[string]map[string]struct{}
	expiresAt time.Time
}

// UserAPIModelAllowed 只接受系统设置中启用的模型，并使用短时缓存减少设置读取。
func (s *Store) UserAPIModelAllowed(model, kind string) (bool, error) {
	model = strings.TrimSpace(model)
	s.userAPIModelMu.RLock()
	entry := s.userAPIModelCache
	if entry != nil && time.Now().Before(entry.expiresAt) {
		_, allowed := entry.models[kind][model]
		s.userAPIModelMu.RUnlock()
		return allowed, nil
	}
	s.userAPIModelMu.RUnlock()

	s.userAPIModelMu.Lock()
	defer s.userAPIModelMu.Unlock()
	entry = s.userAPIModelCache
	if entry != nil && time.Now().Before(entry.expiresAt) {
		_, allowed := entry.models[kind][model]
		return allowed, nil
	}
	chat, image, _, _, _, _, err := s.modelCatalogState()
	if err != nil {
		return false, err
	}
	sets := map[string]map[string]struct{}{
		"chat":  {},
		"image": {},
	}
	for _, value := range chat {
		sets["chat"][strings.TrimSpace(value)] = struct{}{}
	}
	for _, value := range image {
		sets["image"][strings.TrimSpace(value)] = struct{}{}
	}
	entry = &userAPIModelCacheEntry{
		models:    sets,
		expiresAt: time.Now().Add(30 * time.Minute),
	}
	s.userAPIModelCache = entry
	_, allowed := entry.models[kind][model]
	return allowed, nil
}

func isImageModel(model string) bool {
	return strings.HasPrefix(model, "gpt-image-") || model == "codex-gpt-image-2" || strings.HasSuffix(model, "-codex-gpt-image-2")
}

func normalizeModelList(values []string) []string {
	result := []string{}
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}
func anyModelList(value any) []string {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	result := []string{}
	for _, item := range list {
		result = append(result, textValue(item))
	}
	return normalizeModelList(result)
}

// mergeModelValues 统一处理 JSON 解码后的 []any、接口调用传入的 []string
// 和旧配置中偶尔存在的单值字符串，避免保存模型目录时因类型差异丢失历史值。
func mergeModelValues(values ...any) []string {
	merged := make([]string, 0)
	for _, value := range values {
		switch typed := value.(type) {
		case []string:
			merged = append(merged, typed...)
		case []any:
			merged = append(merged, anyModelList(typed)...)
		case string:
			merged = append(merged, typed)
		}
	}
	return normalizeModelList(merged)
}

func (s *Store) modelCatalogState() (chat, image, discoveredChat, discoveredImage []string, sourceChat, sourceImage string, err error) {
	stored, err := s.loadStoredSettings()
	if err != nil {
		return
	}
	catalog, _ := stored["model_catalog"].(map[string]any)
	chat = anyModelList(catalog["enabled_chat_models"])
	image = anyModelList(catalog["enabled_image_models"])
	discoveredChat = anyModelList(catalog["discovered_chat_models"])
	discoveredImage = anyModelList(catalog["discovered_image_models"])
	if len(chat) == 0 {
		configured := anyModelList(catalog["chat_models"])
		if len(configured) > 0 {
			chat = configured
			sourceChat = "config"
		} else {
			models, loadErr := s.Models(fallbackChatModels)
			if loadErr != nil {
				return nil, nil, nil, nil, "", "", loadErr
			}
			for _, m := range models {
				if !isImageModel(m) {
					chat = append(chat, m)
				}
			}
			if len(chat) == 0 {
				chat = append(chat, fallbackChatModels...)
			}
			sourceChat = "fallback"
		}
	} else {
		sourceChat = "config"
	}
	if len(image) == 0 {
		configured := anyModelList(catalog["image_models"])
		if len(configured) > 0 {
			image = configured
			sourceImage = "config"
		} else {
			image = append(image, fallbackImageModels...)
			sourceImage = "fallback"
		}
	} else {
		sourceImage = "config"
	}
	chat = normalizeModelList(chat)
	image = normalizeModelList(image)
	return
}

func (h *Handler) modelCatalogView() map[string]any {
	chat, image, _, _, sourceChat, sourceImage, _ := h.store.modelCatalogState()
	effective, _, _, _ := h.store.settingsSnapshot()
	all := normalizeModelList(append(append([]string{}, chat...), image...))
	formats := map[string]any{}
	gifModels := []string{}
	highResolutionModels := []string{}
	gifModelSet := map[string]bool{}
	for _, model := range stringSlice(effective["gif_models"]) {
		gifModelSet[strings.ToLower(model)] = true
	}
	for _, model := range image {
		options := []any{map[string]any{"value": "png", "label": "PNG", "supports_edit": true, "supports_stream": true}, map[string]any{"value": "jpeg", "label": "JPEG", "supports_edit": true, "supports_stream": true}, map[string]any{"value": "webp", "label": "WebP", "supports_edit": true, "supports_stream": true}}
		if gifModelSet[strings.ToLower(model)] {
			options = append(options, map[string]any{"value": "gif", "label": "GIF 动图", "supports_edit": true, "supports_stream": false}, map[string]any{"value": "svg", "label": "SVG 矢量图", "supports_edit": false, "supports_stream": false})
			gifModels = append(gifModels, model)
		}
		formats[model] = options
		if model == "codex-gpt-image-2" || strings.HasSuffix(model, "-codex-gpt-image-2") {
			highResolutionModels = append(highResolutionModels, model)
		}
	}
	tiers := []string{}
	if effective["image_resolution_2k_enabled"] == true {
		tiers = append(tiers, "2K")
	}
	if effective["image_resolution_4k_enabled"] == true {
		tiers = append(tiers, "4K")
	}
	defaultChat := defaultAPIChatModel(chat)
	defaultImage := defaultAPIImageModel(image)
	encoded, _ := json.Marshal(map[string]any{"chat": chat, "image": image})
	sum := sha256.Sum256(encoded)
	return map[string]any{"object": "model_catalog", "schema_version": 1, "generated_at": time.Now().UTC().Format(time.RFC3339Nano), "revision": hex.EncodeToString(sum[:8]), "chat_models": chat, "image_models": image, "all_models": all, "defaults": map[string]any{"chat_model": defaultChat, "image_model": defaultImage}, "capabilities": map[string]any{"image_upscale": effective["image_upscale_enabled"], "image_resolution_tiers": tiers, "high_resolution_image_models": highResolutionModels, "image_max_n": toInt(effective["image_max_n"], 4), "gif_image_models": gifModels, "image_output_formats": formats}, "source": map[string]any{"chat": sourceChat, "image": sourceImage}, "openai_models_endpoint": "/v1/models"}
}

func containsModel(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func defaultAPIChatModel(chat []string) string {
	if containsModel(chat, "auto") {
		return "auto"
	}
	if len(chat) > 0 {
		return chat[0]
	}
	return ""
}

func defaultAPIImageModel(image []string) string {
	for _, preferred := range []string{"gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "gpt-image-2"} {
		if containsModel(image, preferred) {
			return preferred
		}
	}
	if len(image) > 0 {
		return image[0]
	}
	return ""
}

func (h *Handler) modelManagementView() map[string]any {
	chat, image, discoveredChat, discoveredImage, _, _, _ := h.store.modelCatalogState()
	scopes := []map[string]any{}
	seen := map[string]bool{}
	// 逐条读取账号，避免管理页面打开时同时保留全部账号凭据和 JSON 映射。
	_ = h.store.ForEachUpstreamAccount(context.Background(), func(account UpstreamAccount) error {
		source := accountText(account.Data, "source_type")
		if source != "codex" {
			source = "web"
		}
		plan := accountText(account.Data, "type")
		if plan == "" {
			plan = "unknown"
		}
		key := source + "\x00" + plan
		if seen[key] {
			return nil
		}
		seen[key] = true
		sourceLabel := "Web"
		if source == "codex" {
			sourceLabel = "Codex"
		}
		planLabel := strings.ToUpper(plan[:1]) + strings.ToLower(plan[1:])
		if plan == "unknown" {
			planLabel = "未知"
		}
		scopes = append(scopes, map[string]any{"source": source, "source_label": sourceLabel, "plan": plan, "plan_label": planLabel})
		return nil
	})
	knownChat := normalizeModelList(append(append([]string{}, chat...), discoveredChat...))
	knownImage := normalizeModelList(append(append([]string{}, image...), discoveredImage...))
	return map[string]any{"scopes": scopes, "enabled_chat_models": chat, "enabled_image_models": image, "known_chat_models": knownChat, "known_image_models": knownImage}
}

func (h *Handler) serveModelCatalog(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/model-catalog" {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		if h.identity(r) == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
			return
		}
		writeJSON(w, http.StatusOK, h.modelCatalogView())
		return
	}
	if !h.authorized(r) {
		if h.identity(r) != "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "需要管理员权限才能执行这个操作"})
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	switch {
	case r.URL.Path == "/api/model-catalog/management" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, h.modelManagementView())
		return
	case r.URL.Path == "/api/model-catalog/management/test" && r.Method == http.MethodPost:
		var input struct {
			Source string `json:"source"`
			Plan   string `json:"plan"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		chat, image, err := h.discoverUpstreamModels(r.Context(), input.Source, input.Plan)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"chat_models": chat, "image_models": image})
		return
	case r.URL.Path == "/api/model-catalog/management" && r.Method == http.MethodPut:
		var input struct {
			ChatModels            []string `json:"chat_models"`
			ImageModels           []string `json:"image_models"`
			DiscoveredChatModels  []string `json:"discovered_chat_models"`
			DiscoveredImageModels []string `json:"discovered_image_models"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		chat := normalizeModelList(input.ChatModels)
		image := normalizeModelList(input.ImageModels)
		if len(chat) == 0 || len(image) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "对话模型和生图模型都必须至少启用一个"})
			return
		}
		stored, err := h.store.loadStoredSettings()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		// 与 Python 的 upstream_model_management_service.save 保持一致：
		// 已发现模型是累计目录，不能因一次保存只提交当前页面内容而丢失历史模型。
		previousCatalog, _ := stored["model_catalog"].(map[string]any)
		// JSON 解码后的数组不能直接转成 []string，使用通用列表归一化保留旧配置。
		stored["model_catalog"] = map[string]any{
			"enabled_chat_models":     chat,
			"enabled_image_models":    image,
			"discovered_chat_models":  mergeModelValues(previousCatalog["discovered_chat_models"], previousCatalog["enabled_chat_models"], input.DiscoveredChatModels, chat),
			"discovered_image_models": mergeModelValues(previousCatalog["discovered_image_models"], previousCatalog["enabled_image_models"], input.DiscoveredImageModels, image),
		}
		if err := h.store.saveStoredSettings(stored); err != nil {
			writeStoreError(w, err)
			return
		}
		all := normalizeModelList(append(append([]string{}, chat...), image...))
		if err := h.store.SaveModels(all); err != nil {
			writeStoreError(w, err)
			return
		}
		if h.updateModel != nil {
			if err := h.updateModel(all); err != nil {
				writeStoreError(w, err)
				return
			}
		}
		writeJSON(w, http.StatusOK, h.modelManagementView())
		return
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
	}
}

func (h *Handler) discoverUpstreamModels(ctx context.Context, source, plan string) ([]string, []string, error) {
	baseURL := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_UPSTREAM_BASE_URL"))
	selectedAccount, found, err := h.store.FindUpstreamAccountByScope(source, plan)
	if err != nil {
		return nil, nil, err
	}
	if !found || selectedAccount.AccessToken == "" {
		return nil, nil, fmt.Errorf("所选来源 / 套餐没有可用账号")
	}
	selected := &selectedAccount
	token := selected.AccessToken
	if configured := accountText(selected.Data, "base_url"); configured != "" {
		baseURL = configured
	}
	// 账号未配置 OpenAI 兼容 base_url 时，按 Python 项目走 ChatGPT Web 模型接口。
	// 只有明确配置了账号 base_url 或全局 OpenAI 上游时，才访问 /v1/models。
	if baseURL == "" && selected != nil {
		chatBase := accountText(selected.Data, "chatgpt_base_url")
		if chatBase == "" {
			chatBase = strings.TrimSpace(os.Getenv("CHATGPT2API_GO_CHATGPT_BASE_URL"))
		}
		if chatBase == "" {
			chatBase = "https://chatgpt.com"
		}
		client := h.store.HTTPClientForAccount(selected, 30*time.Second, false)
		chatClient := chatgpt.NewClient(chatBase, token, selected.Data, client)
		cookie, userAgent := h.store.ProxyClearanceForTarget(chatBase)
		chatClient.ClearanceCookie = cookie
		chatClient.ClearanceUserAgent = userAgent
		payload, err := chatClient.ListModels(ctx)
		if err != nil {
			// 直连失败时兼容 Windows 上已存在但未写入 GO 配置的系统代理。
			// 只有读取到有效系统代理才重试，避免无意义地增加上游请求。
			if systemClient, ok := h.store.HTTPClientSystemProxy(30 * time.Second); ok {
				chatClient = chatgpt.NewClient(chatBase, token, selected.Data, systemClient)
				chatClient.ClearanceCookie = cookie
				chatClient.ClearanceUserAgent = userAgent
				payload, err = chatClient.ListModels(ctx)
			}
		}
		if err != nil {
			return nil, nil, err
		}
		chat, image := splitDiscoveredModels(payload["data"])
		return chat, image, nil
	}
	if baseURL == "" {
		return nil, nil, fmt.Errorf("未配置可用的上游地址或 ChatGPT Web 账号")
	}
	endpoint := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(endpoint, "/v1") {
		endpoint += "/v1"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/models", nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := h.store.HTTPClientDefault(20*time.Second, false)
	if selected != nil {
		client = h.store.HTTPClientForAccount(selected, 20*time.Second, false)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("上游模型接口返回 HTTP %d", response.StatusCode)
	}
	var payload struct {
		Data []any `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, nil, err
	}
	chat, image := splitDiscoveredModels(payload.Data)
	return chat, image, nil
}

func splitDiscoveredModels(raw any) ([]string, []string) {
	chat, image := []string{}, []string{}
	items, _ := raw.([]any)
	for _, item := range items {
		model, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := strings.TrimSpace(textValue(model["id"]))
		if id == "" {
			continue
		}
		if isImageModel(id) {
			image = append(image, id)
		} else {
			chat = append(chat, id)
		}
	}
	return normalizeModelList(chat), normalizeModelList(image)
}
