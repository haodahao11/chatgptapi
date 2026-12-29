package modelapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"chatgptapi/internal/admin"
	"chatgptapi/internal/logging"
)

func (h *Handler) serveMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	identity, status, ok, authMessage := h.authenticate(r, "chat")
	if !ok {
		if strings.TrimSpace(authMessage) == "" {
			authMessage = "unauthorized"
		}
		writeError(w, status, authMessage)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	input, err := decodeProtocolPayload(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "请求内容无效")
		return
	}
	model := strings.TrimSpace(fmt.Sprint(input["model"]))
	if strings.TrimSpace(model) == "" || model == "<nil>" {
		model, err = h.defaultAPIModel("chat")
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取系统默认对话模型失败")
			return
		}
	}
	if !h.requireAPIModel(w, model, "chat") {
		return
	}
	messages := []any{}
	if systemText := anthropicSystemText(input["system"]); systemText != "" {
		messages = append(messages, map[string]any{"role": "system", "content": systemText})
	}
	rawMessages, _ := input["messages"].([]any)
	if len(rawMessages) == 0 {
		writeError(w, http.StatusBadRequest, "messages 必须是非空数组")
		return
	}
	for _, raw := range rawMessages {
		message, _ := raw.(map[string]any)
		role := fmt.Sprint(message["role"])
		switch value := message["content"].(type) {
		case string:
			messages = append(messages, map[string]any{"role": role, "content": value})
		case []any:
			textParts := []string{}
			parts := []any{}
			toolCalls := []any{}
			toolResults := []any{}
			for _, rawBlock := range value {
				block, _ := rawBlock.(map[string]any)
				if block == nil {
					continue
				}
				switch fmt.Sprint(block["type"]) {
				case "text":
					text := fmt.Sprint(block["text"])
					textParts = append(textParts, text)
					parts = append(parts, map[string]any{"type": "text", "text": text})
				case "image":
					if source, ok := block["source"].(map[string]any); ok && source["type"] == "base64" {
						parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": fmt.Sprintf("data:%s;base64,%s", source["media_type"], source["data"])}})
					}
				case "tool_use":
					toolCalls = append(toolCalls, map[string]any{"id": fmt.Sprint(block["id"]), "type": "function", "function": map[string]any{"name": fmt.Sprint(block["name"]), "arguments": mustJSONText(block["input"])}})
				case "tool_result":
					resultContent := block["content"]
					if list, ok := resultContent.([]any); ok {
						texts := []string{}
						for _, item := range list {
							if textBlock, ok := item.(map[string]any); ok {
								texts = append(texts, fmt.Sprint(textBlock["text"]))
							}
						}
						resultContent = strings.Join(texts, "\n")
					}
					toolResults = append(toolResults, map[string]any{"role": "tool", "tool_call_id": fmt.Sprint(block["tool_use_id"]), "content": fmt.Sprint(resultContent)})
				}
			}
			if role == "assistant" && len(toolCalls) > 0 {
				messagePayload := map[string]any{"role": "assistant", "content": strings.Join(textParts, "\n"), "tool_calls": toolCalls}
				if len(textParts) == 0 {
					messagePayload["content"] = nil
				}
				messages = append(messages, messagePayload)
			} else if len(parts) > 0 {
				messages = append(messages, map[string]any{"role": role, "content": parts})
			} else {
				messages = append(messages, map[string]any{"role": role, "content": strings.Join(textParts, "\n")})
			}
			messages = append(messages, toolResults...)
		default:
			messages = append(messages, map[string]any{"role": role, "content": anthropicContentToOpenAI(message["content"])})
		}
	}
	done := h.registerActive("/v1/messages", model, identity)
	defer done()
	done("request_normalized", "请求已解析", "已完成 Anthropic 请求转换")
	if !h.checkRequestContent(w, messagesText(messages)) {
		return
	}
	if systemPrompt := h.globalSystemPrompt(); systemPrompt != "" {
		messages = prependSystemMessage(messages, systemPrompt)
	}
	quotaReservation, release, ok := h.beginLimitedRequest(w, identity, "chat", 1)
	if !ok {
		return
	}
	defer release()
	quotaSettled := false
	defer func() {
		if quotaReservation != nil && !quotaSettled {
			_ = h.releaseQuota(quotaReservation)
		}
	}()
	chatBody := map[string]any{"model": model, "messages": messages}
	if value, ok := input["max_tokens"]; ok {
		chatBody["max_tokens"] = value
	}
	if value, ok := input["temperature"]; ok {
		chatBody["temperature"] = value
	}
	if rawTools, ok := input["tools"].([]any); ok && len(rawTools) > 0 {
		tools := []any{}
		for _, rawTool := range rawTools {
			tool, _ := rawTool.(map[string]any)
			name := strings.TrimSpace(fmt.Sprint(tool["name"]))
			if name == "" || name == "<nil>" {
				continue
			}
			function := map[string]any{"name": name}
			if description := strings.TrimSpace(fmt.Sprint(tool["description"])); description != "" && description != "<nil>" {
				function["description"] = description
			}
			parameters := tool["input_schema"]
			if parameters == nil {
				parameters = tool["parameters"]
			}
			if parameters == nil {
				parameters = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			function["parameters"] = parameters
			tools = append(tools, map[string]any{"type": "function", "function": function})
		}
		if len(tools) > 0 {
			chatBody["tools"] = tools
		}
	}
	if choice, ok := input["tool_choice"].(map[string]any); ok {
		switch fmt.Sprint(choice["type"]) {
		case "any":
			chatBody["tool_choice"] = "required"
		case "tool":
			chatBody["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": fmt.Sprint(choice["name"])}}
		case "auto":
			chatBody["tool_choice"] = "auto"
		}
	}
	encoded, _ := json.Marshal(chatBody)
	start := time.Now()
	done("upstream_request", "请求上游", "正在等待上游响应")
	response, target, err := h.forwardWithFailover(r.Context(), http.MethodPost, "/chat/completions", encoded, "application/json", false)
	if err != nil {
		status, _, code, message := textProtocolError(err)
		policyFailure := admin.IsContentPolicyViolation(code, message)
		if policyFailure {
			if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
				quotaSettled = true
				message = h.appendUserKeyPolicyNotice(identity, message)
			}
		}
		h.recordCall(identity, target, "/v1/messages", model, start, status, "failed", message, messagesText(messages), "", nil)
		if policyFailure {
			writeTextProtocolErrorWithMessage(w, err, message)
		} else {
			writeTextProtocolError(w, err)
		}
		return
	}
	if target.Email != "" {
		done("account_selected", "已选择账号", "已选择上游账号", target.Email)
	}
	var result map[string]any
	_ = json.Unmarshal(response.Body, &result)
	text := chatResponseText(result)
	contentBlocks := []any{}
	if strings.TrimSpace(text) != "" {
		contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": text})
	}
	stopReason := "end_turn"
	if choices, ok := result["choices"].([]any); ok && len(choices) > 0 {
		if first, ok := choices[0].(map[string]any); ok {
			if message, ok := first["message"].(map[string]any); ok {
				if toolCalls, ok := message["tool_calls"].([]any); ok && len(toolCalls) > 0 {
					for _, rawCall := range toolCalls {
						call, _ := rawCall.(map[string]any)
						function, _ := call["function"].(map[string]any)
						inputObject := map[string]any{}
						if arguments := fmt.Sprint(function["arguments"]); arguments != "" && arguments != "<nil>" {
							_ = json.Unmarshal([]byte(arguments), &inputObject)
						}
						contentBlocks = append(contentBlocks, map[string]any{"type": "tool_use", "id": fmt.Sprint(call["id"]), "name": fmt.Sprint(function["name"]), "input": inputObject})
					}
					stopReason = "tool_use"
				}
			}
			if fmt.Sprint(first["finish_reason"]) == "length" {
				stopReason = "max_tokens"
			}
		}
	}
	if len(contentBlocks) == 0 {
		contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": text})
	}
	policyFailure := admin.IsContentPolicyViolation("", text)
	logOutcome, publicError := "success", ""
	if policyFailure {
		logOutcome, publicError = "text_review", "上游返回内容安全策略拒绝"
	}
	if policyFailure {
		text = h.appendUserKeyPolicyNotice(identity, text)
		for _, rawBlock := range contentBlocks {
			block, ok := rawBlock.(map[string]any)
			if !ok || fmt.Sprint(block["type"]) != "text" {
				continue
			}
			block["text"] = text
		}
	}
	messageID := "msg_" + fmt.Sprint(time.Now().UnixNano())
	if stream, _ := input["stream"].(bool); stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)
		var streamWriteErr error
		send := func(event string, payload any) {
			data, _ := json.Marshal(payload)
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
				streamWriteErr = err
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		send("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": messageID, "type": "message", "role": "assistant", "model": model, "content": []any{}, "stop_reason": nil, "usage": map[string]int{"input_tokens": 0, "output_tokens": 0}}})
		if stopReason == "tool_use" {
			blockIndex := 0
			for _, rawBlock := range contentBlocks {
				block, _ := rawBlock.(map[string]any)
				if fmt.Sprint(block["type"]) != "tool_use" {
					continue
				}
				send("content_block_start", map[string]any{"type": "content_block_start", "index": blockIndex, "content_block": map[string]any{"type": "tool_use", "id": block["id"], "name": block["name"], "input": map[string]any{}}})
				send("content_block_delta", map[string]any{"type": "content_block_delta", "index": blockIndex, "delta": map[string]any{"type": "input_json_delta", "partial_json": mustJSONText(block["input"])}})
				send("content_block_stop", map[string]any{"type": "content_block_stop", "index": blockIndex})
				blockIndex++
			}
		} else {
			send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
			send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}})
			send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		}
		send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 0}})
		send("message_stop", map[string]any{"type": "message_stop"})
		if streamWriteErr != nil {
			return
		}
		quotaSettled = true
		if err := h.settleDeliveredQuotaWithPolicy(quotaReservation, 1, policyFailure, text, fmt.Sprint(time.Now().UnixNano())); err != nil {
			logging.Errorf("Messages 流式响应已写出，但额度结算失败：%v", err)
		}
		h.recordCall(identity, target, "/v1/messages", model, start, response.Status, logOutcome, publicError, messagesText(messages), text, nil)
		return
	}
	encoded, err = json.Marshal(map[string]any{"id": messageID, "type": "message", "role": "assistant", "model": model, "content": contentBlocks, "stop_reason": stopReason, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 0, "output_tokens": 0}})
	if err != nil {
		return
	}
	if err := writeCompleteResponse(w, http.StatusOK, "application/json; charset=utf-8", encoded); err != nil {
		h.recordCall(identity, target, "/v1/messages", model, start, http.StatusBadGateway, "failed", err.Error(), messagesText(messages), "", nil)
		return
	}
	quotaSettled = true
	if err := h.settleDeliveredQuotaWithPolicy(quotaReservation, 1, policyFailure, text, fmt.Sprint(time.Now().UnixNano())); err != nil {
		logging.Errorf("Messages 响应已写出，但额度结算失败：%v", err)
	}
	h.recordCall(identity, target, "/v1/messages", model, start, response.Status, logOutcome, publicError, messagesText(messages), text, nil)
}
func anthropicContentToOpenAI(value any) any {
	if text, ok := value.(string); ok {
		return text
	}
	list, ok := value.([]any)
	if !ok {
		return fmt.Sprint(value)
	}
	parts := []any{}
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		switch item["type"] {
		case "text":
			parts = append(parts, map[string]any{"type": "text", "text": fmt.Sprint(item["text"])})
		case "image":
			if source, ok := item["source"].(map[string]any); ok && source["type"] == "base64" {
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": fmt.Sprintf("data:%s;base64,%s", source["media_type"], source["data"])}})
			}
		}
	}
	return parts
}

func (h *Handler) serveSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	identity, status, ok, authMessage := h.authenticate(r, "chat")
	if !ok {
		if strings.TrimSpace(authMessage) == "" {
			authMessage = "unauthorized"
		}
		writeError(w, status, authMessage)
		return
	}
	var input struct {
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&input); err != nil || strings.TrimSpace(input.Prompt) == "" {
		writeError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	if !h.checkUserAPIModel(w, identity, "auto", "chat") {
		return
	}
	done := h.registerActive("/v1/search", "auto", identity)
	defer done()
	done("request_normalized", "请求已解析", "已完成搜索参数解析")
	if !h.checkRequestContent(w, input.Prompt) {
		return
	}
	quotaReservation, release, ok := h.beginLimitedRequest(w, identity, "chat", 1)
	if !ok {
		return
	}
	defer release()
	quotaSettled := false
	defer func() {
		if quotaReservation != nil && !quotaSettled {
			_ = h.releaseQuota(quotaReservation)
		}
	}()
	effectivePrompt := promptWithGlobalSystem(input.Prompt, h.globalSystemPrompt())
	targets := h.upstreamTargets(false)
	var chatGPTTarget *upstreamTarget
	for index := range targets {
		if targets[index].Mode == "chatgpt" {
			chatGPTTarget = &targets[index]
			break
		}
	}
	if chatGPTTarget != nil {
		chatGPTTarget.ensureClient()
		done("upstream_request", "请求搜索上游", "正在等待 ChatGPT 搜索结果")
		result, searchErr := chatGPTTarget.ChatGPT.Search(r.Context(), effectivePrompt, "gpt-5-5", 120*time.Second)
		if searchErr != nil {
			writeError(w, http.StatusBadGateway, searchErr.Error())
			return
		}
		start := time.Now()
		responseBody := map[string]any{"conversation_id": result.ConversationID, "status": result.Status, "answer": result.Answer, "sources": result.Sources, "image_groups": result.ImageGroups, "assistant_message_id": result.AssistantMessageID, "create_time": int64(result.CreateTime), "_account_email": chatGPTTarget.Email}
		if err := writeCompleteJSONResponse(w, http.StatusOK, responseBody); err != nil {
			h.recordCall(identity, *chatGPTTarget, "/v1/search", "gpt-5-5", start, http.StatusBadGateway, "failed", err.Error(), input.Prompt, "", nil)
			return
		}
		quotaSettled = true
		if err := h.settleDeliveredQuota(quotaReservation, 1); err != nil {
			logging.Errorf("搜索响应已写出，但额度结算失败：%v", err)
		}
		h.recordCall(identity, *chatGPTTarget, "/v1/search", "gpt-5-5", start, http.StatusOK, "success", "", input.Prompt, result.Answer, nil)
		return
	}
	start := time.Now()
	done("upstream_request", "请求上游", "正在请求搜索模型")
	body, _ := json.Marshal(map[string]any{"model": "auto", "input": effectivePrompt, "tools": []any{map[string]any{"type": "web_search_preview"}}})
	response, target, err := h.forwardWithFailover(r.Context(), http.MethodPost, "/responses", body, "application/json", false)
	answer := ""
	sources := []map[string]any{}
	if err == nil {
		var parsed map[string]any
		_ = json.Unmarshal(response.Body, &parsed)
		answer = extractResponseText(parsed)
		sources = extractSources(parsed)
	} else {
		chatBody, _ := json.Marshal(map[string]any{"model": "auto", "messages": []any{map[string]any{"role": "user", "content": effectivePrompt}}})
		response, target, err = h.forwardWithFailover(r.Context(), http.MethodPost, "/chat/completions", chatBody, "application/json", false)
		if err == nil {
			var parsed map[string]any
			_ = json.Unmarshal(response.Body, &parsed)
			answer = chatResponseText(parsed)
		}
	}
	if err != nil {
		h.recordCall(identity, target, "/v1/search", "auto", start, http.StatusBadGateway, "failed", err.Error(), input.Prompt, "", nil)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	responseBody := map[string]any{"conversation_id": "search_" + fmt.Sprint(time.Now().UnixNano()), "status": "finished_successfully", "answer": answer, "sources": sources, "image_groups": []any{}, "assistant_message_id": "msg_" + fmt.Sprint(time.Now().UnixNano()), "create_time": time.Now().Unix(), "_account_email": target.Email}
	if err := writeCompleteJSONResponse(w, http.StatusOK, responseBody); err != nil {
		h.recordCall(identity, target, "/v1/search", "auto", start, http.StatusBadGateway, "failed", err.Error(), input.Prompt, "", nil)
		return
	}
	quotaSettled = true
	if err := h.settleDeliveredQuota(quotaReservation, 1); err != nil {
		logging.Errorf("搜索响应已写出，但额度结算失败：%v", err)
	}
	h.recordCall(identity, target, "/v1/search", "auto", start, response.Status, "success", "", input.Prompt, answer, nil)
}
func extractResponseText(payload map[string]any) string {
	if text := fmt.Sprint(payload["output_text"]); text != "" && text != "<nil>" {
		return text
	}
	var parts []string
	if output, ok := payload["output"].([]any); ok {
		for _, raw := range output {
			item, _ := raw.(map[string]any)
			if content, ok := item["content"].([]any); ok {
				for _, block := range content {
					if b, ok := block.(map[string]any); ok {
						if text := fmt.Sprint(b["text"]); text != "" && text != "<nil>" {
							parts = append(parts, text)
						}
					}
				}
			}
		}
	}
	return strings.Join(parts, "\n")
}

var urlPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

func extractSources(payload map[string]any) []map[string]any {
	raw, _ := json.Marshal(payload)
	seen := map[string]bool{}
	result := []map[string]any{}
	for _, link := range urlPattern.FindAllString(string(raw), -1) {
		link = strings.TrimRight(link, ".,);]")
		if seen[link] {
			continue
		}
		seen[link] = true
		result = append(result, map[string]any{"title": link, "url": link, "snippet": "", "source_type": "web"})
		if len(result) >= 20 {
			break
		}
	}
	return result
}

func anthropicSystemText(value any) string {
	switch current := value.(type) {
	case string:
		return current
	case []any:
		parts := []string{}
		for _, item := range current {
			block, _ := item.(map[string]any)
			if block == nil {
				continue
			}
			if text := strings.TrimSpace(fmt.Sprint(block["text"])); text != "" && text != "<nil>" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func mustJSONText(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}
