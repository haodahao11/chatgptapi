package chatgpt

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	fileServiceIDRe   = regexp.MustCompile(`file-service://([A-Za-z0-9_-]+)`)
	realImageFileIDRe = regexp.MustCompile(`\bfile_00000000[a-f0-9]{24}\b`)
	sedimentIDRe      = regexp.MustCompile(`sediment://([A-Za-z0-9_-]+)`)
)

// ImageResult 表示一张生成后的图片。
type ImageResult struct {
	Data []byte
	Mime string
	URL  string
}

type ImagePollTimeoutError struct {
	ConversationID string
}

func (e *ImagePollTimeoutError) Error() string {
	return "图片结果尚未就绪，可稍后继续轮询"
}

// ImageGenerationError 表示上游在生成阶段明确返回了文本回复或图片工具错误。
type ImageGenerationError struct {
	Code    string
	Message string
}

func (e *ImageGenerationError) Error() string {
	if strings.TrimSpace(e.Message) == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

func envOrDefault(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func imageModelSlug(model string) string {
	normalized := strings.ToLower(strings.TrimSpace(model))
	base := ""
	switch {
	case normalized == "gpt-image-2", strings.HasPrefix(normalized, "gpt-image-2.5"), strings.HasPrefix(normalized, "gpt-image-2.6"):
		base = normalized
	case normalized == "codex-gpt-image-2":
		base = normalized
	case strings.HasPrefix(normalized, "plus-") || strings.HasPrefix(normalized, "team-") || strings.HasPrefix(normalized, "pro-"):
		if strings.HasSuffix(normalized, "codex-gpt-image-2") {
			base = "codex-gpt-image-2"
		}
	}
	switch {
	case base == "":
		return envOrDefault("CHATGPT2API_IMAGE_MODEL_SLUG_DEFAULT", "auto")
	case base == "gpt-image-2":
		return envOrDefault("CHATGPT2API_IMAGE_MODEL_SLUG_GPT_IMAGE_2", "gpt-5-3")
	case base == "gpt-image-2.6":
		return envOrDefault("CHATGPT2API_IMAGE_MODEL_SLUG_GPT_IMAGE_2_6", "auto")
	case base == "codex-gpt-image-2":
		return base
	default:
		return envOrDefault("CHATGPT2API_IMAGE_MODEL_SLUG_DEFAULT", "auto")
	}
}

// BuildImagePrompt 把 OpenAI 图片接口的选项转换为 ChatGPT 网页后端能够理解的提示词。
// ChatGPT 网页协议没有 size、quality、output_format 等独立字段，必须保留这些语义，
// 否则公共 /v1/images 接口虽然返回 200，但实际生成参数会被静默丢弃。
func BuildImagePrompt(prompt, size, quality, outputFormat string) string {
	base := strings.TrimSpace(prompt)
	hints := make([]string, 0, 3)
	if value := strings.TrimSpace(size); value != "" {
		hints = append(hints, "输出图片尺寸为 "+value+"。")
	}
	if value := strings.TrimSpace(quality); value != "" {
		hints = append(hints, "输出图片质量为 "+value+"。")
	}
	if value := strings.TrimSpace(outputFormat); value != "" {
		hints = append(hints, "生成格式为 "+value+"。")
	}
	if len(hints) == 0 {
		return base
	}
	return base + "\n\n" + strings.Join(hints, "\n")
}

func (c *Client) prepareImageConversation(ctx context.Context, prompt, model string, requirements Requirements) (string, error) {
	c.imageStage("image_preparing_conversation")
	path := "/backend-api/f/conversation/prepare"
	payload := map[string]any{
		"action":                "next",
		"fork_from_shared_post": false,
		"parent_message_id":     "client-created-root",
		"is_do_not_remember":    false,
		"model":                 imageModelSlug(model),
		"client_prepare_state":  "success",
		"timezone_offset_min":   -480,
		"timezone":              "Asia/Shanghai",
		"conversation_mode":     map[string]any{"kind": "primary_assistant"},
		"system_hints":          []string{"picture_v2"},
		"partial_query": map[string]any{
			"id":      randomUUID(),
			"author":  map[string]any{"role": "user"},
			"content": map[string]any{"content_type": "text", "parts": []any{prompt}},
		},
		"supports_buffering":     true,
		"supported_encodings":    []string{"v1"},
		"client_contextual_info": map[string]any{"app_name": "chatgpt.com"},
	}
	extra := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
		"OpenAI-Sentinel-Chat-Requirements-Token": requirements.Token,
	}
	if requirements.ProofToken != "" {
		extra["OpenAI-Sentinel-Proof-Token"] = requirements.ProofToken
	}
	result, err := c.doJSON(ctx, http.MethodPost, path, payload, extra, 60*time.Second)
	if err != nil {
		return "", err
	}
	return textOf(result["conduit_token"]), nil
}

func (c *Client) startImageGeneration(ctx context.Context, prompt, model string, requirements Requirements, conduitToken string, references []UploadedFile, timings map[string]int) (*http.Response, error) {
	c.imageStage("image_starting_generation")
	parts := []any{}
	attachments := []any{}
	for _, reference := range references {
		parts = append(parts, map[string]any{
			"content_type": "image_asset_pointer", "asset_pointer": "file-service://" + reference.FileID,
			"width": reference.Width, "height": reference.Height, "size_bytes": reference.FileSize,
		})
		attachments = append(attachments, map[string]any{
			"id": reference.FileID, "mimeType": reference.MimeType, "name": reference.FileName,
			"size": reference.FileSize, "width": reference.Width, "height": reference.Height,
		})
	}
	parts = append(parts, prompt)
	content := map[string]any{"content_type": "text", "parts": []any{prompt}}
	if len(references) > 0 {
		content = map[string]any{"content_type": "multimodal_text", "parts": parts}
	}
	metadata := map[string]any{
		"developer_mode_connector_ids": []any{},
		"selected_github_repos":        []any{},
		"selected_all_github_repos":    false,
		"system_hints":                 []string{"picture_v2"},
		"serialization_metadata":       map[string]any{"custom_symbol_offsets": []any{}},
	}
	if len(attachments) > 0 {
		metadata["attachments"] = attachments
	}
	payload := map[string]any{
		"action": "next",
		"messages": []any{map[string]any{
			"id":          randomUUID(),
			"author":      map[string]any{"role": "user"},
			"create_time": float64(time.Now().UnixNano()) / 1e9,
			"content":     content,
			"metadata":    metadata,
		}},
		"parent_message_id":        "client-created-root",
		"is_do_not_remember":       false,
		"model":                    imageModelSlug(model),
		"client_prepare_state":     "sent",
		"timezone_offset_min":      -480,
		"timezone":                 "Asia/Shanghai",
		"conversation_mode":        map[string]any{"kind": "primary_assistant"},
		"enable_message_followups": true,
		"system_hints":             []string{"picture_v2"},
		"supports_buffering":       true,
		"supported_encodings":      []string{"v1"},
		"client_contextual_info": map[string]any{
			"is_dark_mode":      false,
			"time_since_loaded": 1200,
			"page_height":       1072,
			"page_width":        1724,
			"pixel_ratio":       1.2,
			"screen_height":     1440,
			"screen_width":      2560,
			"app_name":          "chatgpt.com",
		},
		"paragen_cot_summary_display_override": "allow",
		"force_parallel_switch":                "auto",
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	path := "/backend-api/f/conversation"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	extra := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "text/event-stream",
		"OpenAI-Sentinel-Chat-Requirements-Token": requirements.Token,
		"X-Oai-Turn-Trace-Id":                     randomUUID(),
	}
	if requirements.ProofToken != "" {
		extra["OpenAI-Sentinel-Proof-Token"] = requirements.ProofToken
	}
	if conduitToken != "" {
		extra["X-Conduit-Token"] = conduitToken
	}
	request.Header = c.headers(path, extra)
	timeoutSecs := 80
	if value := strings.TrimSpace(os.Getenv("CHATGPT2API_IMAGE_STREAM_TIMEOUT_SECS")); value != "" {
		fmt.Sscanf(value, "%d", &timeoutSecs)
	}
	if timeoutSecs < 10 {
		timeoutSecs = 80
	}
	client := *c.HTTPClient
	client.Timeout = time.Duration(timeoutSecs) * time.Second
	request = traceImageHTTP(request, timings)
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
		return nil, fmt.Errorf("ChatGPT 图片接口返回 HTTP %d: %s", response.StatusCode, truncate(string(body), 300))
	}
	return response, nil
}

func traceImageHTTP(request *http.Request, timings map[string]int) *http.Request {
	if request == nil || timings == nil {
		return request
	}
	started := time.Now()
	var mu sync.Mutex
	var dnsStarted, connectStarted, tlsStarted, requestWritten time.Time
	add := func(key string, duration time.Duration) {
		if duration < 0 {
			return
		}
		mu.Lock()
		timings[key] += int(duration.Milliseconds())
		mu.Unlock()
	}
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { mu.Lock(); dnsStarted = time.Now(); mu.Unlock() },
		DNSDone: func(info httptrace.DNSDoneInfo) {
			mu.Lock()
			begin := dnsStarted
			mu.Unlock()
			if info.Err == nil && !begin.IsZero() {
				add("http_dns_ms", time.Since(begin))
			}
		},
		ConnectStart: func(_, _ string) { mu.Lock(); connectStarted = time.Now(); mu.Unlock() },
		ConnectDone: func(_, _ string, err error) {
			mu.Lock()
			begin := connectStarted
			mu.Unlock()
			if err == nil && !begin.IsZero() {
				add("http_tcp_ms", time.Since(begin))
			}
		},
		TLSHandshakeStart: func() { mu.Lock(); tlsStarted = time.Now(); mu.Unlock() },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			mu.Lock()
			begin := tlsStarted
			mu.Unlock()
			if err == nil && !begin.IsZero() {
				add("http_tls_ms", time.Since(begin))
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				mu.Lock()
				requestWritten = time.Now()
				mu.Unlock()
			}
		},
		GotFirstResponseByte: func() {
			firstByte := time.Now()
			mu.Lock()
			written := requestWritten
			mu.Unlock()
			add("http_ttfb_ms", firstByte.Sub(started))
			if !written.IsZero() {
				add("http_wait_ms", firstByte.Sub(written))
			}
		},
	}
	return request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
}

func addUnique(list *[]string, value string) {
	if value == "" {
		return
	}
	for _, item := range *list {
		if item == value {
			return
		}
	}
	*list = append(*list, value)
}

func collectAssetIDs(value any, fileIDs, sedimentIDs *[]string) {
	collectImageAssetPointerIDs(value, fileIDs, sedimentIDs)
}

// collectImageReferenceIDs 对齐 Python 的全字符串提取规则；仅应在已确认的 tool/assistant 消息上使用。
func collectImageReferenceIDs(value any, fileIDs, sedimentIDs *[]string) {
	switch current := value.(type) {
	case string:
		for _, match := range fileServiceIDRe.FindAllStringSubmatch(current, -1) {
			if len(match) > 1 {
				addUnique(fileIDs, match[1])
			}
		}
		for _, match := range realImageFileIDRe.FindAllString(current, -1) {
			addUnique(fileIDs, match)
		}
		for _, match := range sedimentIDRe.FindAllStringSubmatch(current, -1) {
			if len(match) > 1 {
				addUnique(sedimentIDs, match[1])
			}
		}
	case map[string]any:
		for _, item := range current {
			collectImageReferenceIDs(item, fileIDs, sedimentIDs)
		}
	case []any:
		for _, item := range current {
			collectImageReferenceIDs(item, fileIDs, sedimentIDs)
		}
	}
}

func collectImageAssetPointerIDs(value any, fileIDs, sedimentIDs *[]string) {
	switch current := value.(type) {
	case map[string]any:
		if pointer, ok := current["asset_pointer"].(string); ok {
			for _, match := range fileServiceIDRe.FindAllStringSubmatch(pointer, -1) {
				if len(match) > 1 {
					addUnique(fileIDs, match[1])
				}
			}
			for _, match := range realImageFileIDRe.FindAllString(pointer, -1) {
				addUnique(fileIDs, match)
			}
			for _, match := range sedimentIDRe.FindAllStringSubmatch(pointer, -1) {
				if len(match) > 1 {
					addUnique(sedimentIDs, match[1])
				}
			}
		}
		for _, item := range current {
			collectImageAssetPointerIDs(item, fileIDs, sedimentIDs)
		}
	case []any:
		for _, item := range current {
			collectImageAssetPointerIDs(item, fileIDs, sedimentIDs)
		}
	}
}

func hasImageAssetPointer(value any) bool {
	switch current := value.(type) {
	case map[string]any:
		if textOf(current["content_type"]) == "image_asset_pointer" {
			return true
		}
		pointer := textOf(current["asset_pointer"])
		if strings.HasPrefix(pointer, "file-service://") || strings.HasPrefix(pointer, "sediment://") {
			return true
		}
		for _, item := range current {
			if hasImageAssetPointer(item) {
				return true
			}
		}
	case []any:
		for _, item := range current {
			if hasImageAssetPointer(item) {
				return true
			}
		}
	}
	return false
}

type imageToolRecord struct {
	createTime  float64
	fileIDs     []string
	sedimentIDs []string
}

func numericFloat(value any) float64 {
	switch current := value.(type) {
	case float64:
		return current
	case float32:
		return float64(current)
	case int:
		return float64(current)
	case int64:
		return float64(current)
	case json.Number:
		parsed, _ := current.Float64()
		return parsed
	default:
		return 0
	}
}

// extractConversationImageIDs 对齐 Python 的 tool/assistant 消息边界，避免把用户上传参考图当成生成结果。
func extractConversationImageIDs(payload map[string]any) ([]string, []string) {
	mapping, _ := payload["mapping"].(map[string]any)
	records := make([]imageToolRecord, 0)
	for _, rawNode := range mapping {
		node, _ := rawNode.(map[string]any)
		message, _ := node["message"].(map[string]any)
		if message == nil {
			continue
		}
		author, _ := message["author"].(map[string]any)
		role := strings.ToLower(strings.TrimSpace(textOf(author["role"])))
		if role != "tool" && role != "assistant" {
			continue
		}
		metadata, _ := message["metadata"].(map[string]any)
		content := message["content"]
		isImageGeneration := strings.EqualFold(textOf(metadata["async_task_type"]), "image_gen")
		hasPointer := hasImageAssetPointer(content) || hasImageAssetPointer(metadata)
		fileIDs, sedimentIDs := []string{}, []string{}
		scope := map[string]any{"content": content, "metadata": metadata}
		if role == "assistant" {
			if !hasPointer {
				continue
			}
			collectImageAssetPointerIDs(scope, &fileIDs, &sedimentIDs)
		} else {
			collectImageReferenceIDs(scope, &fileIDs, &sedimentIDs)
		}
		if !isImageGeneration && !hasPointer && len(fileIDs) == 0 && len(sedimentIDs) == 0 {
			continue
		}
		records = append(records, imageToolRecord{createTime: numericFloat(message["create_time"]), fileIDs: fileIDs, sedimentIDs: sedimentIDs})
	}
	sort.SliceStable(records, func(i, j int) bool { return records[i].createTime < records[j].createTime })
	fileIDs, sedimentIDs := []string{}, []string{}
	for _, record := range records {
		for _, id := range record.fileIDs {
			addUnique(&fileIDs, id)
		}
		for _, id := range record.sedimentIDs {
			addUnique(&sedimentIDs, id)
		}
	}
	return fileIDs, sedimentIDs
}

func imageQuotaText(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	if lower == "" {
		return false
	}
	hasImage := strings.Contains(lower, "图片") || strings.Contains(lower, "图像") || strings.Contains(lower, "image")
	hasQuota := strings.Contains(lower, "额度不足") || strings.Contains(lower, "额度耗尽") || strings.Contains(lower, "没有额度") ||
		strings.Contains(lower, "已无额度") || strings.Contains(lower, "insufficient quota") || strings.Contains(lower, "quota exhausted") ||
		strings.Contains(lower, "quota is exhausted")
	return hasImage && hasQuota
}

func messageHasImageOutput(message map[string]any) bool {
	author, _ := message["author"].(map[string]any)
	if strings.ToLower(strings.TrimSpace(textOf(author["role"]))) != "tool" {
		return false
	}
	metadata, _ := message["metadata"].(map[string]any)
	if !strings.EqualFold(textOf(metadata["async_task_type"]), "image_gen") {
		return false
	}
	return hasImageAssetPointer(message["content"])
}

func currentConversationMessages(payload map[string]any) []map[string]any {
	mapping, _ := payload["mapping"].(map[string]any)
	messages := []map[string]any{}
	currentNode := strings.TrimSpace(textOf(payload["current_node"]))
	if currentNode != "" {
		lineage := []map[string]any{}
		visited := map[string]bool{}
		nodeID := currentNode
		for nodeID != "" && !visited[nodeID] {
			visited[nodeID] = true
			node, _ := mapping[nodeID].(map[string]any)
			if node == nil {
				break
			}
			if message, ok := node["message"].(map[string]any); ok && message != nil {
				lineage = append(lineage, message)
			}
			nodeID = strings.TrimSpace(textOf(node["parent"]))
		}
		for index := len(lineage) - 1; index >= 0; index-- {
			messages = append(messages, lineage[index])
		}
	} else {
		type orderedMessage struct {
			id      string
			created float64
			message map[string]any
		}
		ordered := make([]orderedMessage, 0, len(mapping))
		for id, rawNode := range mapping {
			node, _ := rawNode.(map[string]any)
			message, _ := node["message"].(map[string]any)
			if message != nil {
				ordered = append(ordered, orderedMessage{id: id, created: numericFloat(message["create_time"]), message: message})
			}
		}
		sort.SliceStable(ordered, func(i, j int) bool {
			if ordered[i].created == ordered[j].created {
				return ordered[i].id < ordered[j].id
			}
			return ordered[i].created < ordered[j].created
		})
		for _, item := range ordered {
			messages = append(messages, item.message)
		}
	}
	lastUser := -1
	for index, message := range messages {
		author, _ := message["author"].(map[string]any)
		if strings.EqualFold(textOf(author["role"]), "user") {
			lastUser = index
		}
	}
	if lastUser >= 0 && lastUser+1 < len(messages) {
		return messages[lastUser+1:]
	}
	return messages
}

func conversationFailurePriority(code string) int {
	switch code {
	case "auth_invalid":
		return 8
	case "image_quota_exhausted", "insufficient_quota":
		return 7
	case "upstream_rate_limited", "file_upload_throttled":
		return 6
	case "content_policy_violation":
		return 4
	case "image_tool_error":
		return 3
	case "upstream_text_reply":
		return 2
	case "upstream_error", "image_poll_timeout":
		return 1
	default:
		return 0
	}
}

func classifyConversationMessage(message map[string]any) *ImageGenerationError {
	author, _ := message["author"].(map[string]any)
	role := strings.ToLower(strings.TrimSpace(textOf(author["role"])))
	content, _ := message["content"].(map[string]any)
	contentType := strings.ToLower(strings.TrimSpace(textOf(content["content_type"])))
	metadata, _ := message["metadata"].(map[string]any)
	status := strings.ToLower(strings.TrimSpace(textOf(message["status"])))
	if status == "" {
		status = strings.ToLower(strings.TrimSpace(textOf(metadata["status"])))
	}
	text := strings.TrimSpace(conversationMessageText(message["content"]))
	terminal := message["end_turn"] == true || isTerminalImageStatus(status)
	blocked := message["blocked"] == true || metadata["blocked"] == true
	if blocked {
		return &ImageGenerationError{Code: "content_policy_violation", Message: text}
	}
	if (role == "tool" || (role == "assistant" && terminal)) && imageQuotaText(text) {
		return &ImageGenerationError{Code: "image_quota_exhausted", Message: text}
	}
	if role == "assistant" && contentType == "text" && terminal && text != "" {
		return &ImageGenerationError{Code: "upstream_text_reply", Message: text}
	}
	if role == "tool" && contentType == "system_error" {
		return &ImageGenerationError{Code: "image_tool_error", Message: text}
	}
	isError := message["is_error"] == true || metadata["is_error"] == true
	if isError || status == "failed" || status == "error" {
		return &ImageGenerationError{Code: "upstream_error", Message: text}
	}
	return nil
}

func classifyConversationFailure(payload map[string]any) *ImageGenerationError {
	messages := currentConversationMessages(payload)
	for _, message := range messages {
		if messageHasImageOutput(message) {
			return nil
		}
	}
	var selected *ImageGenerationError
	assistantText := ""
	for _, message := range messages {
		candidate := classifyConversationMessage(message)
		if candidate == nil {
			continue
		}
		author, _ := message["author"].(map[string]any)
		if strings.EqualFold(textOf(author["role"]), "assistant") && candidate.Code == "upstream_text_reply" {
			assistantText = candidate.Message
		}
		if selected == nil || conversationFailurePriority(candidate.Code) >= conversationFailurePriority(selected.Code) {
			selected = candidate
		}
	}
	if selected != nil && selected.Code == "image_quota_exhausted" && strings.TrimSpace(assistantText) != "" {
		selected.Message = assistantText
	}
	return selected
}

func collectSSEImageIDs(payload map[string]any, role string, fileIDs, sedimentIDs *[]string) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "tool":
		collectImageReferenceIDs(payload, fileIDs, sedimentIDs)
	case "assistant":
		collectImageAssetPointerIDs(payload, fileIDs, sedimentIDs)
	case "":
		// 兼容只返回顶层 asset_pointer 的简化事件；用户消息会带 role=user，不会进入此分支。
		if hasImageAssetPointer(payload) {
			collectImageAssetPointerIDs(payload, fileIDs, sedimentIDs)
		}
	}
}

func payloadStatusValues(value any, values *[]string) {
	switch current := value.(type) {
	case map[string]any:
		path := strings.ToLower(strings.TrimSpace(textOf(current["p"])))
		if path == "/message/status" || strings.HasSuffix(path, "/message/status") {
			if status := strings.ToLower(strings.TrimSpace(textOf(current["v"]))); status != "" {
				*values = append(*values, status)
			}
		}
		for key, item := range current {
			lowered := strings.ToLower(strings.TrimSpace(key))
			if lowered == "status" || lowered == "state" {
				if status := strings.ToLower(strings.TrimSpace(textOf(item))); status != "" {
					*values = append(*values, status)
				}
			}
			if _, ok := item.(map[string]any); ok {
				payloadStatusValues(item, values)
			} else if _, ok := item.([]any); ok {
				payloadStatusValues(item, values)
			}
		}
	case []any:
		for _, item := range current {
			payloadStatusValues(item, values)
		}
	}
}

func payloadHasCompletionMarker(value any) bool {
	switch current := value.(type) {
	case map[string]any:
		for key, item := range current {
			lowered := strings.ToLower(strings.TrimSpace(key))
			if (lowered == "is_complete" || lowered == "complete") && item == true {
				return true
			}
			if lowered == "finish_details" {
				if details, ok := item.(map[string]any); ok && len(details) > 0 {
					return true
				}
			}
			if payloadHasCompletionMarker(item) {
				return true
			}
		}
	case []any:
		for _, item := range current {
			if payloadHasCompletionMarker(item) {
				return true
			}
		}
	}
	return false
}

func isTerminalImageStatus(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "complete", "completed", "done", "finished", "finished_successfully", "finished_partial_completion", "success", "succeeded":
		return true
	default:
		return false
	}
}

func imageStreamTerminal(payload map[string]any) bool {
	if !payloadHasCompletionMarker(payload) {
		return false
	}
	statuses := []string{}
	payloadStatusValues(payload, &statuses)
	for _, status := range statuses {
		if isTerminalImageStatus(status) {
			return true
		}
	}
	return false
}

func (c *Client) fileDownloadURL(ctx context.Context, fileID string) (string, error) {
	path := "/backend-api/files/" + url.PathEscape(fileID) + "/download"
	payload, err := c.doJSON(ctx, http.MethodGet, path, nil, map[string]string{"Accept": "application/json"}, 60*time.Second)
	if err != nil {
		return "", err
	}
	link := textOf(payload["download_url"])
	if link == "" {
		link = textOf(payload["url"])
	}
	return link, nil
}

func (c *Client) attachmentDownloadURL(ctx context.Context, conversationID, attachmentID string) (string, error) {
	path := "/backend-api/conversation/" + url.PathEscape(conversationID) + "/attachment/" + url.PathEscape(attachmentID) + "/download"
	payload, err := c.doJSON(ctx, http.MethodGet, path, nil, map[string]string{"Accept": "application/json"}, 60*time.Second)
	if err != nil {
		return "", err
	}
	link := textOf(payload["download_url"])
	if link == "" {
		link = textOf(payload["url"])
	}
	return link, nil
}

func (c *Client) downloadImage(ctx context.Context, link string) (ImageResult, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return ImageResult{}, err
	}
	request.Header = c.headers("/", map[string]string{"Accept": "*/*"})
	client := *c.HTTPClient
	client.Timeout = 60 * time.Second
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		return nil
	}
	response, err := client.Do(request)
	if err != nil {
		return ImageResult{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return ImageResult{}, fmt.Errorf("下载图片失败：HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (64<<20)+1))
	if err != nil {
		return ImageResult{}, err
	}
	if len(data) > 64<<20 {
		return ImageResult{}, fmt.Errorf("图片响应超过 64MB 限制")
	}
	return ImageResult{Data: data, Mime: response.Header.Get("Content-Type"), URL: link}, nil
}

func (c *Client) conversationImageIDs(ctx context.Context, conversationID string) ([]string, []string, error) {
	return c.conversationImageIDsWithTimeout(ctx, conversationID, 60*time.Second)
}

func (c *Client) conversationImageSnapshotWithTimeout(ctx context.Context, conversationID string, timeout time.Duration) ([]string, []string, *ImageGenerationError, error) {
	path := "/backend-api/conversation/" + url.PathEscape(conversationID)
	payload, _, err := c.doJSONOnce(ctx, http.MethodGet, path, nil, map[string]string{"Accept": "application/json"}, timeout)
	if err != nil {
		return nil, nil, nil, err
	}
	fileIDs, sedimentIDs := extractConversationImageIDs(payload)
	if len(fileIDs) == 0 && len(sedimentIDs) == 0 {
		if failure := classifyConversationFailure(payload); failure != nil {
			return nil, nil, failure, nil
		}
	}
	return fileIDs, sedimentIDs, nil, nil
}

func (c *Client) conversationImageIDsWithTimeout(ctx context.Context, conversationID string, timeout time.Duration) ([]string, []string, error) {
	fileIDs, sedimentIDs, failure, err := c.conversationImageSnapshotWithTimeout(ctx, conversationID, timeout)
	if err != nil {
		return nil, nil, err
	}
	if failure != nil {
		return nil, nil, failure
	}
	return fileIDs, sedimentIDs, nil
}

// GenerateImage 通过 ChatGPT 网页后端生成图片。
func (c *Client) GenerateImageWithConversation(ctx context.Context, prompt, model string, references []UploadedFile, readyCallbacks ...func()) ([]ImageResult, string, error) {
	var readyOnce sync.Once
	notifyReady := func() {
		if len(readyCallbacks) > 0 && readyCallbacks[0] != nil {
			readyOnce.Do(readyCallbacks[0])
		}
	}
	timings := map[string]int{}
	setTiming := func(key string, started time.Time) { timings[key] = int(time.Since(started).Milliseconds()) }
	defer func() { c.LastImageTimings = timings }()
	if c.AccessToken == "" {
		return nil, "", errors.New("access_token is required for image endpoints")
	}
	phase := time.Now()
	c.LastImageSessionID = c.SessionID
	if err := c.Bootstrap(ctx); err != nil {
		return nil, "", err
	}
	setTiming("bootstrap_ms", phase)
	phase = time.Now()
	requirements, err := c.GetChatRequirements(ctx)
	if err != nil {
		return nil, "", err
	}
	setTiming("requirements_ms", phase)
	phase = time.Now()
	conduitToken, err := c.prepareImageConversation(ctx, prompt, model, requirements)
	if err != nil {
		return nil, "", err
	}
	setTiming("prepare_conversation_ms", phase)
	phase = time.Now()
	response, err := c.startImageGeneration(ctx, prompt, model, requirements, conduitToken, references, timings)
	if err != nil {
		return nil, "", err
	}
	c.imageStage("image_generating")
	timings["generation_start_ms"] = int(time.Since(phase).Milliseconds())
	defer response.Body.Close()
	fileIDs, sedimentIDs := []string{}, []string{}
	conversationID := ""
	downloadLinks := []string{}
	lastError := ""
	terminalText := ""
	toolError := ""
	streamStarted := time.Now()
	lastEventAt := streamStarted
	firstEventMS, maxGapMS, eventCount := 0, 0, 0
	currentText, currentRole, currentContentType := "", "", ""
	progressText := ""
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		if data == "" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(data), &payload) != nil {
			continue
		}
		event := parseConversationEvent(payload, &currentText, &currentRole, &currentContentType)
		eventAt := time.Now()
		gap := int(eventAt.Sub(lastEventAt).Milliseconds())
		if eventCount == 0 {
			firstEventMS = int(eventAt.Sub(streamStarted).Milliseconds())
		}
		if gap > maxGapMS {
			maxGapMS = gap
		}
		lastEventAt = eventAt
		eventCount++
		if event.ConversationID != "" {
			conversationID = event.ConversationID
		}
		if event.Error != "" {
			lastError = event.Error
		}
		if strings.EqualFold(strings.TrimSpace(event.Role), "assistant") && strings.TrimSpace(event.Text) != "" {
			current := event.Text
			if len(current) < len(progressText) || !strings.HasPrefix(current, progressText) {
				progressText = ""
			}
			if delta := current[len(progressText):]; delta != "" && c.ImageTextCallback != nil {
				c.ImageTextCallback(delta)
			}
			progressText = current
		}
		role := strings.ToLower(strings.TrimSpace(event.Role))
		contentType := strings.ToLower(strings.TrimSpace(event.ContentType))
		if role == "assistant" && contentType == "text" && strings.TrimSpace(event.Text) != "" && (event.EndTurn || isTerminalImageStatus(event.Status)) {
			terminalText = strings.TrimSpace(event.Text)
		}
		if role == "tool" && contentType == "system_error" && strings.TrimSpace(event.Text) != "" {
			toolError = strings.TrimSpace(event.Text)
		}
		collectSSEImageIDs(payload, event.Role, &fileIDs, &sedimentIDs)
		if link := textOf(payload["download_url"]); strings.HasPrefix(link, "http") {
			downloadLinks = append(downloadLinks, link)
		}
		if link := textOf(payload["url"]); strings.HasPrefix(link, "http") && strings.Contains(strings.ToLower(link), "image") {
			downloadLinks = append(downloadLinks, link)
		}
		if imageStreamTerminal(payload) {
			break
		}
	}
	streamEnded := time.Now()
	setTiming("conversation_stream_ms", streamStarted)
	timings["sse_stream_ms"] = int(streamEnded.Sub(streamStarted).Milliseconds())
	timings["sse_max_gap_ms"] = maxGapMS
	if eventCount > 0 {
		timings["sse_first_event_ms"] = firstEventMS
		timings["sse_last_gap_ms"] = int(streamEnded.Sub(lastEventAt).Milliseconds())
	} else {
		timings["sse_last_gap_ms"] = int(streamEnded.Sub(streamStarted).Milliseconds())
	}
	c.LastImageConversationID = conversationID
	if len(fileIDs) > 0 || len(sedimentIDs) > 0 || len(downloadLinks) > 0 {
		notifyReady()
	}
	if len(fileIDs) == 0 && len(sedimentIDs) == 0 && len(downloadLinks) == 0 {
		if imageQuotaText(toolError) || imageQuotaText(terminalText) {
			message := terminalText
			if message == "" {
				message = toolError
			}
			return nil, conversationID, &ImageGenerationError{Code: "image_quota_exhausted", Message: message}
		}
		if toolError != "" {
			return nil, conversationID, &ImageGenerationError{Code: "image_tool_error", Message: toolError}
		}
		if terminalText != "" {
			return nil, conversationID, &ImageGenerationError{Code: "upstream_text_reply", Message: terminalText}
		}
	}
	results := []ImageResult{}
	resolveStarted := time.Now()
	downloadStarted := time.Now()
	if len(downloadLinks) > 0 || len(fileIDs) > 0 || len(sedimentIDs) > 0 {
		c.imageStage("receiving_image")
	}
	for _, link := range downloadLinks {
		c.imageStage("image_downloading")
		if result, err := c.downloadImage(ctx, link); err == nil && len(result.Data) > 0 {
			results = append(results, result)
		}
	}
	setTiming("download_ms", downloadStarted)
	setTiming("resolve_ms", resolveStarted)
	for _, fileID := range fileIDs {
		c.imageStage("image_downloading")
		link, err := c.fileDownloadURL(ctx, fileID)
		if err != nil || link == "" {
			continue
		}
		if result, err := c.downloadImage(ctx, link); err == nil && len(result.Data) > 0 {
			results = append(results, result)
		}
	}
	for _, sedimentID := range sedimentIDs {
		c.imageStage("image_downloading")
		if conversationID == "" {
			continue
		}
		link, err := c.attachmentDownloadURL(ctx, conversationID, sedimentID)
		if err != nil || link == "" {
			continue
		}
		if result, err := c.downloadImage(ctx, link); err == nil && len(result.Data) > 0 {
			results = append(results, result)
		}
	}
	// ChatGPT 的 SSE 只表示任务已提交，图片通常在流结束后才写入 conversation。
	// 不能在这里直接判定“没有图片”；Python 项目会先等待再轮询 conversation/task，
	// 否则大多数正常生图都会在 1~3 秒内被误报为失败。
	var pollErr error
	if len(results) == 0 && conversationID != "" {
		c.imageStage("image_poll_waiting")
		timeout := 60 * time.Second
		if c.ImagePollTimeout > 0 {
			timeout = c.ImagePollTimeout
		}
		if value := strings.TrimSpace(os.Getenv("CHATGPT2API_IMAGE_POLL_TIMEOUT_SECS")); value != "" {
			var seconds int
			if _, err := fmt.Sscanf(value, "%d", &seconds); err == nil && seconds >= 1 {
				timeout = time.Duration(seconds) * time.Second
			}
		}
		initialWait := 5 * time.Second
		if c.ImagePollInitialWait > 0 {
			initialWait = c.ImagePollInitialWait
		}
		interval := 5 * time.Second
		if c.ImagePollInterval > 0 {
			interval = c.ImagePollInterval
		}
		polled, err := c.PollImageConversationWithInitial(ctx, conversationID, timeout, initialWait, interval, fileIDs, sedimentIDs, notifyReady)
		if err == nil {
			results = append(results, polled...)
		} else {
			pollErr = err
		}
		for key, value := range c.LastImagePollTimings {
			timings[key] = value
		}
	}
	if len(results) == 0 {
		var generationErr *ImageGenerationError
		if errors.As(pollErr, &generationErr) {
			return nil, conversationID, generationErr
		}
		var statusErr *HTTPStatusError
		if errors.As(pollErr, &statusErr) {
			return nil, conversationID, statusErr
		}
		if lastError != "" {
			return nil, conversationID, errors.New(lastError)
		}
		if conversationID != "" {
			return nil, conversationID, &ImagePollTimeoutError{ConversationID: conversationID}
		}
		return nil, "", errors.New("ChatGPT 后端未返回可下载的图片")
	}
	if c.RemoveConversationAfterResult && conversationID != "" {
		_ = c.DeleteConversation(ctx, conversationID)
	}
	return results, conversationID, nil
}

// GenerateImage 保持原有调用契约；需要恢复轮询状态的调用方使用 GenerateImageWithConversation。
func (c *Client) GenerateImage(ctx context.Context, prompt, model string, references []UploadedFile, readyCallbacks ...func()) ([]ImageResult, error) {
	results, _, err := c.GenerateImageWithConversation(ctx, prompt, model, references, readyCallbacks...)
	return results, err
}

func (c *Client) PollImageConversation(ctx context.Context, conversationID string, timeout, initialWait, interval time.Duration) ([]ImageResult, error) {
	return c.PollImageConversationWithInitial(ctx, conversationID, timeout, initialWait, interval, nil, nil)
}

func (c *Client) PollImageConversationWithInitial(ctx context.Context, conversationID string, timeout, initialWait, interval time.Duration, initialFileIDs, initialSedimentIDs []string, readyCallbacks ...func()) ([]ImageResult, error) {
	var readyOnce sync.Once
	notifyReady := func() {
		if len(readyCallbacks) > 0 && readyCallbacks[0] != nil {
			readyOnce.Do(readyCallbacks[0])
		}
	}
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil, errors.New("conversation_id is required")
	}
	if timeout <= 0 {
		return nil, &ImagePollTimeoutError{ConversationID: conversationID}
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	pollContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline := time.Now().Add(timeout)
	timings := map[string]int{}
	addTiming := func(key string, duration time.Duration) {
		if duration > 0 {
			timings[key] += int(duration.Milliseconds())
		}
	}
	defer func() { c.LastImagePollTimings = timings }()
	wait := func(duration time.Duration) bool {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		if duration <= 0 {
			return true
		}
		if duration > remaining {
			duration = remaining
		}
		started := time.Now()
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-pollContext.Done():
			addTiming("poll_wait_ms", time.Since(started))
			return false
		case <-timer.C:
			addTiming("poll_wait_ms", time.Since(started))
			return time.Until(deadline) > 0
		}
	}

	fileIDs, sedimentIDs := []string{}, []string{}
	for _, id := range initialFileIDs {
		if strings.TrimSpace(id) != "" && id != "file_upload" {
			addUnique(&fileIDs, id)
		}
	}
	for _, id := range initialSedimentIDs {
		if strings.TrimSpace(id) != "" {
			addUnique(&sedimentIDs, id)
		}
	}
	hitKey := func() string {
		return strings.Join(fileIDs, ",") + "|" + strings.Join(sedimentIDs, ",")
	}
	lastHitKey := ""
	settle := time.Duration(c.ImageSettleSecs * float64(time.Second))
	if len(fileIDs) > 0 || len(sedimentIDs) > 0 {
		if c.ImageSettleEnabled && settle > 0 {
			lastHitKey = hitKey()
			if !wait(settle) {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, &ImagePollTimeoutError{ConversationID: conversationID}
			}
		} else if initialWait > 0 && !wait(initialWait) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &ImagePollTimeoutError{ConversationID: conversationID}
		}
	} else if initialWait > 0 && !wait(initialWait) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &ImagePollTimeoutError{ConversationID: conversationID}
	}

	resolveLink := func(resolver func() (string, error)) string {
		for attempt := 0; attempt < 2; attempt++ {
			started := time.Now()
			link, err := resolver()
			addTiming("resolve_ms", time.Since(started))
			if err == nil && strings.TrimSpace(link) != "" {
				return strings.TrimSpace(link)
			}
		}
		return ""
	}
	downloadResolved := func() []ImageResult {
		results := make([]ImageResult, 0, len(fileIDs)+len(sedimentIDs))
		seenLinks := map[string]bool{}
		for _, fileID := range fileIDs {
			if fileID == "file_upload" || seenLinks[fileID] {
				continue
			}
			link := resolveLink(func() (string, error) { return c.fileDownloadURL(pollContext, fileID) })
			if link == "" || seenLinks[link] {
				continue
			}
			seenLinks[link] = true
			started := time.Now()
			result, err := c.downloadImage(pollContext, link)
			addTiming("download_ms", time.Since(started))
			if err == nil && len(result.Data) > 0 {
				results = append(results, result)
			}
		}
		for _, sedimentID := range sedimentIDs {
			if seenLinks[sedimentID] {
				continue
			}
			link := resolveLink(func() (string, error) { return c.attachmentDownloadURL(pollContext, conversationID, sedimentID) })
			if link == "" || seenLinks[link] {
				continue
			}
			seenLinks[link] = true
			started := time.Now()
			result, err := c.downloadImage(pollContext, link)
			addTiming("download_ms", time.Since(started))
			if err == nil && len(result.Data) > 0 {
				results = append(results, result)
			}
		}
		return results
	}

	attempt := 0
	for time.Until(deadline) > 0 {
		attempt++
		c.imageStage("image_poll_querying")
		remaining := time.Until(deadline)
		if remaining < time.Millisecond {
			break
		}
		queryTimeout := min(10*time.Second, remaining)
		queryStarted := time.Now()
		ids, sediments, failure, err := c.conversationImageSnapshotWithTimeout(pollContext, conversationID, queryTimeout)
		addTiming("poll_request_ms", time.Since(queryStarted))
		if err == nil && failure != nil {
			return nil, failure
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var statusErr *HTTPStatusError
			if errors.As(err, &statusErr) && statusErr.StatusCode >= 400 && statusErr.StatusCode < 500 && statusErr.StatusCode != http.StatusTooManyRequests && statusErr.StatusCode != http.StatusNotFound {
				return nil, err
			}
			backoff := time.Duration(1<<min(attempt-1, 4)) * time.Second
			if errors.As(err, &statusErr) && statusErr.RetryAfter > 0 {
				backoff = statusErr.RetryAfter
			}
			if !wait(backoff) {
				break
			}
			continue
		}
		for _, id := range ids {
			if id != "file_upload" {
				addUnique(&fileIDs, id)
			}
		}
		for _, id := range sediments {
			addUnique(&sedimentIDs, id)
		}
		if len(fileIDs) == 0 && len(sedimentIDs) == 0 {
			if !wait(interval) {
				break
			}
			continue
		}
		notifyReady()
		currentHit := hitKey()
		if c.ImageCheckBeforeHitEnabled {
			if lastHitKey != currentHit {
				lastHitKey = currentHit
				if c.ImageSettleEnabled && settle > 0 {
					if !wait(settle) {
						break
					}
					continue
				}
			}
		}
		if results := downloadResolved(); len(results) > 0 {
			c.imageStage("image_poll_query_done")
			if c.RemoveConversationAfterResult {
				_ = c.DeleteConversation(pollContext, conversationID)
			}
			return results, nil
		}
		if !wait(interval) {
			break
		}
	}
	if len(fileIDs) > 0 || len(sedimentIDs) > 0 {
		if results := downloadResolved(); len(results) > 0 {
			c.imageStage("image_poll_query_done")
			if c.RemoveConversationAfterResult {
				_ = c.DeleteConversation(ctx, conversationID)
			}
			return results, nil
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, &ImagePollTimeoutError{ConversationID: conversationID}
}
