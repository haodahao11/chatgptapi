package chatgpt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36 Edg/143.0.0.0"

const (
	defaultClientVersion     = "prod-a194cd50d4416d3c0b47c740f206b12ce60f5887"
	defaultClientBuildNumber = "6708908"
)

// HTTPStatusError 保留上游 HTTP 状态码和 Retry-After，供轮询链路判断是否应退避重试。
type HTTPStatusError struct {
	StatusCode int
	RetryAfter time.Duration
	Body       string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("ChatGPT 后端返回 HTTP %d: %s", e.StatusCode, truncate(e.Body, 300))
}

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if parsed, err := http.ParseTime(value); err == nil {
		if wait := time.Until(parsed); wait > 0 {
			return wait
		}
	}
	return 0
}

// Requirements 保存 sentinel 对话要求 token。
type Requirements struct {
	Token          string
	ProofToken     string
	TurnstileToken string
	SOToken        string
	Raw            map[string]any
}

// Client 是 ChatGPT 网页后端（backend-api）客户端。
type Client struct {
	BaseURL                       string
	AccessToken                   string
	UserAgent                     string
	DeviceID                      string
	SessionID                     string
	SecChUA                       string
	SecChUAMobile                 string
	SecChUAPlat                   string
	ClearanceCookie               string
	ClearanceUserAgent            string
	RemoveConversationAfterResult bool
	ImageSettleEnabled            bool
	ImageSettleSecs               float64
	ImagePollTimeout              time.Duration
	ImagePollInitialWait          time.Duration
	ImagePollInterval             time.Duration
	ImageCheckBeforeHitEnabled    bool
	// 最近一次图片请求的阶段耗时，仅用于生成 Call Record；不保存凭据或图片正文。
	LastImageTimings        map[string]int
	LastImagePollTimings    map[string]int
	LastImageConversationID string
	LastImageSessionID      string
	// ImageStageCallback 接收图片请求生命周期阶段，不携带凭据或图片正文。
	ImageStageCallback func(string)
	// ImageTextCallback 接收图片生成流中的助手文本增量，供对话生图流式投影使用。
	ImageTextCallback func(string)
	HTTPClient        *http.Client
	scriptSources     []string
	dataBuild         string
	bootstrapped      bool
}

func (c *Client) imageStage(stage string) {
	if c != nil && c.ImageStageCallback != nil && strings.TrimSpace(stage) != "" {
		c.ImageStageCallback(stage)
	}
}

// NewClient 根据账号数据构造客户端。
func NewClient(baseURL, accessToken string, accountData map[string]any, httpClient *http.Client) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "https://chatgpt.com"
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Minute}
	}
	client := &Client{
		BaseURL:                    baseURL,
		AccessToken:                accessToken,
		UserAgent:                  defaultUserAgent,
		DeviceID:                   randomUUID(),
		SessionID:                  randomUUID(),
		SecChUA:                    `"Microsoft Edge";v="143", "Chromium";v="143", "Not A(Brand";v="24"`,
		SecChUAMobile:              "?0",
		SecChUAPlat:                `"Windows"`,
		HTTPClient:                 httpClient,
		ImageCheckBeforeHitEnabled: true,
	}
	if accountData != nil {
		if value := textOf(accountData["user_agent"]); value != "" {
			client.UserAgent = value
		}
		if value := textOf(accountData["user-agent"]); value != "" {
			client.UserAgent = value
		}
		if value := textOf(accountData["oai-device-id"]); value != "" {
			client.DeviceID = value
		}
		if value := textOf(accountData["oai-session-id"]); value != "" {
			client.SessionID = value
		}
		if fp, ok := accountData["fp"].(map[string]any); ok {
			if value := textOf(fp["user-agent"]); value != "" {
				client.UserAgent = value
			}
			if value := textOf(fp["oai-device-id"]); value != "" {
				client.DeviceID = value
			}
			if value := textOf(fp["oai-session-id"]); value != "" {
				client.SessionID = value
			}
			if value := textOf(fp["sec-ch-ua"]); value != "" {
				client.SecChUA = value
			}
			if value := textOf(fp["sec-ch-ua-mobile"]); value != "" {
				client.SecChUAMobile = value
			}
			if value := textOf(fp["sec-ch-ua-platform"]); value != "" {
				client.SecChUAPlat = value
			}
		}
	}
	return client
}

func textOf(value any) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func (c *Client) headers(path string, extra map[string]string) http.Header {
	header := http.Header{}
	header.Set("User-Agent", c.UserAgent)
	if c.ClearanceUserAgent != "" {
		header.Set("User-Agent", c.ClearanceUserAgent)
	}
	if c.ClearanceCookie != "" {
		header.Set("Cookie", c.ClearanceCookie)
	}
	header.Set("Origin", c.BaseURL)
	header.Set("Referer", c.BaseURL+"/")
	header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8,en-US;q=0.7")
	header.Set("Cache-Control", "no-cache")
	header.Set("Pragma", "no-cache")
	header.Set("Priority", "u=1, i")
	header.Set("Sec-Ch-Ua", c.SecChUA)
	header.Set("Sec-Ch-Ua-Arch", `"x86"`)
	header.Set("Sec-Ch-Ua-Bitness", `"64"`)
	header.Set("Sec-Ch-Ua-Full-Version", `"143.0.3650.96"`)
	header.Set("Sec-Ch-Ua-Full-Version-List", `"Microsoft Edge";v="143.0.3650.96", "Chromium";v="143.0.7499.147", "Not A(Brand";v="24.0.0.0"`)
	header.Set("Sec-Ch-Ua-Mobile", c.SecChUAMobile)
	header.Set("Sec-Ch-Ua-Model", `""`)
	header.Set("Sec-Ch-Ua-Platform", c.SecChUAPlat)
	header.Set("Sec-Ch-Ua-Platform-Version", `"19.0.0"`)
	header.Set("Sec-Fetch-Dest", "empty")
	header.Set("Sec-Fetch-Mode", "cors")
	header.Set("Sec-Fetch-Site", "same-origin")
	header.Set("OAI-Device-Id", c.DeviceID)
	header.Set("OAI-Session-Id", c.SessionID)
	header.Set("OAI-Language", "zh-CN")
	header.Set("OAI-Client-Version", defaultClientVersion)
	header.Set("OAI-Client-Build-Number", defaultClientBuildNumber)
	if c.AccessToken != "" {
		header.Set("Authorization", "Bearer "+c.AccessToken)
	}
	header.Set("X-OpenAI-Target-Path", path)
	header.Set("X-OpenAI-Target-Route", path)
	for key, value := range extra {
		header.Set(key, value)
	}
	return header
}

// doJSON 对幂等请求（GET、prepare、finalize）按 15 秒预算重试瞬时网络错误与 429/5xx。
func (c *Client) doJSON(ctx context.Context, method, path string, body any, extra map[string]string, timeout time.Duration) (map[string]any, error) {
	canRetry := method == http.MethodGet ||
		strings.HasSuffix(path, "/chat-requirements/prepare") ||
		strings.HasSuffix(path, "/chat-requirements/finalize") ||
		strings.HasSuffix(path, "/conversation/prepare")
	deadline := time.Now().Add(15 * time.Second)
	var lastErr error
	for attempt := 0; ; attempt++ {
		payload, retryable, err := c.doJSONOnce(ctx, method, path, body, extra, timeout)
		if err == nil {
			return payload, nil
		}
		lastErr = err
		if !canRetry || !retryable || time.Now().After(deadline) || ctx.Err() != nil {
			return nil, lastErr
		}
		delay := time.Duration(attempt+1) * 200 * time.Millisecond
		if delay > 2*time.Second {
			delay = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return nil, lastErr
		case <-time.After(delay):
		}
	}
}

func (c *Client) doJSONOnce(ctx context.Context, method, path string, body any, extra map[string]string, timeout time.Duration) (map[string]any, bool, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, false, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return nil, false, err
	}
	request.Header = c.headers(path, extra)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := *c.HTTPClient
	if timeout > 0 {
		client.Timeout = timeout
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, true, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return nil, true, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		retryable := response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500
		return nil, retryable, &HTTPStatusError{
			StatusCode: response.StatusCode,
			RetryAfter: parseRetryAfter(response.Header.Get("Retry-After")),
			Body:       string(data),
		}
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return map[string]any{}, false, nil
	}
	var payload map[string]any
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, false, err
	}
	return payload, false, nil
}

// ListModels 返回当前 Access Token 可见的 ChatGPT Web 模型，格式对齐 OpenAI /v1/models。
// 不依赖 OpenAI 兼容上游地址，账号管理页面可以直接使用 Web 账号发现模型。
func (c *Client) ListModels(ctx context.Context) (map[string]any, error) {
	if err := c.Bootstrap(ctx); err != nil {
		return nil, err
	}
	path := "/backend-api/models?history_and_training_disabled=false"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	request.Header = c.headers("/backend-api/models", nil)
	client := *c.HTTPClient
	client.Timeout = 30 * time.Second
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("ChatGPT 模型接口返回 HTTP %d: %s", response.StatusCode, truncate(string(body), 300))
	}
	var payload struct {
		Models []struct {
			Slug    string `json:"slug"`
			Created int64  `json:"created"`
			OwnedBy string `json:"owned_by"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	data := make([]any, 0, len(payload.Models))
	seen := map[string]struct{}{}
	for _, item := range payload.Models {
		slug := strings.TrimSpace(item.Slug)
		if slug == "" {
			continue
		}
		if _, ok := seen[slug]; ok {
			continue
		}
		seen[slug] = struct{}{}
		ownedBy := item.OwnedBy
		if ownedBy == "" {
			ownedBy = "chatgpt"
		}
		data = append(data, map[string]any{"id": slug, "object": "model", "created": item.Created, "owned_by": ownedBy, "permission": []any{}, "root": slug, "parent": nil})
	}
	sort.Slice(data, func(i, j int) bool {
		left, _ := data[i].(map[string]any)
		right, _ := data[j].(map[string]any)
		return textOf(left["id"]) < textOf(right["id"])
	})
	return map[string]any{"object": "list", "data": data}, nil
}

type bootstrapCacheEntry struct {
	sources   []string
	dataBuild string
	at        time.Time
}

type bootstrapCall struct {
	done chan struct{}
	err  error
}

var (
	bootstrapMu       sync.Mutex
	bootstrapCache    = map[string]bootstrapCacheEntry{}
	bootstrapInFlight = map[string]*bootstrapCall{}
)

// Bootstrap 预热首页并解析 PoW 脚本资源；同一 baseURL 的结果在进程内缓存 6 小时，避免每次请求重复拉取首页。
func (c *Client) Bootstrap(ctx context.Context) error {
	if c.bootstrapped {
		return nil
	}
	c.imageStage("image_bootstrapping")
	for {
		bootstrapMu.Lock()
		if entry, ok := bootstrapCache[c.BaseURL]; ok && time.Since(entry.at) < 6*time.Hour {
			c.scriptSources = append([]string(nil), entry.sources...)
			c.dataBuild = entry.dataBuild
			c.bootstrapped = true
			bootstrapMu.Unlock()
			return nil
		}
		if call, ok := bootstrapInFlight[c.BaseURL]; ok {
			bootstrapMu.Unlock()
			select {
			case <-call.done:
				if call.err != nil {
					return call.err
				}
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		call := &bootstrapCall{done: make(chan struct{})}
		bootstrapInFlight[c.BaseURL] = call
		bootstrapMu.Unlock()

		sources, dataBuild, err := c.bootstrapRequest(ctx)
		bootstrapMu.Lock()
		call.err = err
		if err == nil {
			bootstrapCache[c.BaseURL] = bootstrapCacheEntry{
				sources:   append([]string(nil), sources...),
				dataBuild: dataBuild,
				at:        time.Now(),
			}
		}
		delete(bootstrapInFlight, c.BaseURL)
		close(call.done)
		bootstrapMu.Unlock()
		if err != nil {
			return err
		}
		c.scriptSources = sources
		c.dataBuild = dataBuild
		c.bootstrapped = true
		return nil
	}
}

func (c *Client) bootstrapRequest(ctx context.Context) ([]string, string, error) {
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		retryAfter := time.Duration(0)
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/", nil)
		if err != nil {
			return nil, "", err
		}
		header := http.Header{}
		userAgent := c.UserAgent
		if c.ClearanceUserAgent != "" {
			userAgent = c.ClearanceUserAgent
		}
		header.Set("User-Agent", userAgent)
		header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
		header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
		header.Set("Sec-Ch-Ua", c.SecChUA)
		header.Set("Sec-Ch-Ua-Mobile", c.SecChUAMobile)
		header.Set("Sec-Ch-Ua-Platform", c.SecChUAPlat)
		header.Set("Sec-Fetch-Dest", "document")
		header.Set("Sec-Fetch-Mode", "navigate")
		header.Set("Sec-Fetch-Site", "none")
		header.Set("Sec-Fetch-User", "?1")
		header.Set("Upgrade-Insecure-Requests", "1")
		if c.ClearanceCookie != "" {
			header.Set("Cookie", c.ClearanceCookie)
		}
		request.Header = header
		client := *c.HTTPClient
		client.Timeout = 30 * time.Second
		response, err := client.Do(request)
		if err != nil {
			lastErr = err
		} else {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 4<<20))
			response.Body.Close()
			if readErr != nil {
				lastErr = readErr
			} else if response.StatusCode >= 200 && response.StatusCode < 300 {
				sources, dataBuild := ParsePowResources(string(body))
				return sources, dataBuild, nil
			} else {
				retryAfter = parseRetryAfter(response.Header.Get("Retry-After"))
				lastErr = fmt.Errorf("ChatGPT 首页预热失败：HTTP %d：%s", response.StatusCode, truncate(string(body), 240))
				if response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusTooManyRequests && response.StatusCode < 500 {
					return nil, "", lastErr
				}
			}
		}
		if attempt+1 < maxAttempts {
			backoff := time.Duration(250*(1<<attempt)) * time.Millisecond
			if retryAfter > backoff && retryAfter <= 5*time.Second {
				backoff = retryAfter
			}
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil, "", ctx.Err()
			}
		}
	}
	return nil, "", lastErr
}

// GetChatRequirements 执行 prepare + finalize 两步流程，获取对话所需 sentinel token。
func (c *Client) GetChatRequirements(ctx context.Context) (Requirements, error) {
	c.imageStage("image_getting_token")
	if err := c.Bootstrap(ctx); err != nil {
		return Requirements{}, err
	}
	pToken := BuildLegacyRequirementsToken(c.UserAgent, c.scriptSources, c.dataBuild)
	preparePath := "/backend-api/sentinel/chat-requirements/prepare"
	prepare, err := c.doJSON(ctx, http.MethodPost, preparePath, map[string]any{"p": pToken}, nil, 30*time.Second)
	if err != nil {
		return Requirements{}, err
	}
	if arkose, _ := prepare["arkose"].(map[string]any); arkose != nil && arkose["required"] == true {
		return Requirements{}, errors.New("chat requirements requires arkose token, which is not implemented")
	}
	proofToken := ""
	if proof, _ := prepare["proofofwork"].(map[string]any); proof != nil && proof["required"] == true {
		proofToken, err = BuildProofToken(textOf(proof["seed"]), textOf(proof["difficulty"]), c.UserAgent, c.scriptSources, c.dataBuild)
		if err != nil {
			return Requirements{}, err
		}
	}
	turnstileToken := ""
	if turnstile, _ := prepare["turnstile"].(map[string]any); turnstile != nil && turnstile["required"] == true {
		if dx := textOf(turnstile["dx"]); dx != "" {
			turnstileToken = SolveTurnstileToken(dx, pToken)
		}
	}
	finalizePath := "/backend-api/sentinel/chat-requirements/finalize"
	finalize, err := c.doJSON(ctx, http.MethodPost, finalizePath, map[string]any{
		"prepare_token":   textOf(prepare["prepare_token"]),
		"proof_token":     proofToken,
		"turnstile_token": turnstileToken,
	}, nil, 30*time.Second)
	if err != nil {
		return Requirements{}, err
	}
	token := textOf(finalize["token"])
	if token == "" {
		return Requirements{}, fmt.Errorf("missing chat requirements token: %v", finalize)
	}
	return Requirements{
		Token:          token,
		ProofToken:     proofToken,
		TurnstileToken: turnstileToken,
		SOToken:        textOf(finalize["so_token"]),
		Raw:            finalize,
	}, nil
}

// Message 表示一条标准对话消息。
type Message struct {
	Role      string
	Content   string
	Images    []UploadedFile
	Documents []UploadedDocument
}

// conversationMessages 把标准消息转换为 ChatGPT 网页对话消息。
func conversationMessages(messages []Message) []any {
	result := make([]any, 0, len(messages))
	for _, message := range messages {
		role := strings.TrimSpace(message.Role)
		if role == "" {
			role = "user"
		}
		content := map[string]any{"content_type": "text", "parts": []any{message.Content}}
		entry := map[string]any{
			"id":      randomUUID(),
			"author":  map[string]any{"role": role},
			"content": content,
		}
		metadata := map[string]any{}
		if len(message.Images) > 0 {
			parts := []any{}
			attachments := []any{}
			for _, image := range message.Images {
				parts = append(parts, map[string]any{
					"content_type": "image_asset_pointer", "asset_pointer": "file-service://" + image.FileID,
					"width": image.Width, "height": image.Height, "size_bytes": image.FileSize,
				})
				attachments = append(attachments, map[string]any{
					"id": image.FileID, "mimeType": image.MimeType, "name": image.FileName,
					"size": image.FileSize, "width": image.Width, "height": image.Height,
				})
			}
			parts = append(parts, message.Content)
			entry["content"] = map[string]any{"content_type": "multimodal_text", "parts": parts}
			metadata["attachments"] = attachments
		}
		if len(message.Documents) > 0 {
			documents := []any{}
			for _, document := range message.Documents {
				documents = append(documents, map[string]any{
					"id": document.FileID, "mime_type": document.MimeType, "name": document.FileName,
					"size": document.FileSize, "source": "local", "library_file_id": document.LibraryFileID,
				})
			}
			if existing, ok := metadata["attachments"].([]any); ok {
				metadata["attachments"] = append(existing, documents...)
			} else {
				metadata["attachments"] = documents
			}
		}
		if len(metadata) > 0 {
			entry["metadata"] = metadata
		}
		result = append(result, entry)
	}
	return result
}

// StreamConversation 向 /backend-api/conversation 发起流式请求。
func (c *Client) StreamConversation(ctx context.Context, messages []Message, model, thinkingEffort string) (*http.Response, error) {
	if c.AccessToken == "" {
		return nil, errors.New("access_token is required for ChatGPT backend")
	}
	if model == "" || model == "<nil>" {
		model = "auto"
	}
	if err := c.Bootstrap(ctx); err != nil {
		return nil, err
	}
	requirements, err := c.GetChatRequirements(ctx)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"action":   "next",
		"messages": conversationMessages(messages),
		"model":    model,
		// 对话接口沿用 Python 项目的无状态首轮默认形态：随机 parent id，
		// 不强制 fresh_conversation 的 v1 编码；图片链路仍单独使用 client-created-root。
		"parent_message_id":             randomUUID(),
		"conversation_mode":             map[string]any{"kind": "primary_assistant"},
		"conversation_origin":           nil,
		"force_paragen":                 false,
		"force_paragen_model_slug":      "",
		"force_rate_limit":              false,
		"force_use_sse":                 true,
		"history_and_training_disabled": true,
		"reset_rate_limits":             false,
		"suggestions":                   []any{},
		"supported_encodings":           []string{},
		"system_hints":                  []any{},
		"timezone":                      "Asia/Shanghai",
		"timezone_offset_min":           -480,
		"variant_purpose":               "comparison_implicit",
		"websocket_request_id":          randomUUID(),
		"client_contextual_info": map[string]any{
			"is_dark_mode":      false,
			"time_since_loaded": 120,
			"page_height":       900,
			"page_width":        1400,
			"pixel_ratio":       2,
			"screen_height":     1440,
			"screen_width":      2560,
		},
	}
	if strings.TrimSpace(thinkingEffort) != "" {
		payload["thinking_effort"] = strings.TrimSpace(thinkingEffort)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	path := "/backend-api/conversation"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	extra := map[string]string{
		"Accept":       "text/event-stream",
		"Content-Type": "application/json",
		"OpenAI-Sentinel-Chat-Requirements-Token": requirements.Token,
	}
	if requirements.ProofToken != "" {
		extra["OpenAI-Sentinel-Proof-Token"] = requirements.ProofToken
	}
	if requirements.TurnstileToken != "" {
		extra["OpenAI-Sentinel-Turnstile-Token"] = requirements.TurnstileToken
	}
	if requirements.SOToken != "" {
		extra["OpenAI-Sentinel-SO-Token"] = requirements.SOToken
	}
	request.Header = c.headers(path, extra)
	client := *c.HTTPClient
	client.Timeout = 0
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
		return nil, fmt.Errorf("ChatGPT 对话接口返回 HTTP %d: %s", response.StatusCode, truncate(string(body), 300))
	}
	return response, nil
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

// DeleteConversation 删除 ChatGPT 会话（用于图片生成后清理历史）。
func (c *Client) DeleteConversation(ctx context.Context, conversationID string) error {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil
	}
	path := "/backend-api/conversation/" + url.PathEscape(conversationID)
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	request.Header = c.headers(path, map[string]string{"Accept": "application/json"})
	client := *c.HTTPClient
	client.Timeout = 15 * time.Second
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("删除会话失败：HTTP %d", response.StatusCode)
	}
	return nil
}
