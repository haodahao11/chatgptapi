package modelapi

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"chatgptapi/internal/admin"
	"chatgptapi/internal/logging"
)

func isImageChatRequest(payload map[string]any) bool {
	model := strings.ToLower(strings.TrimSpace(fmt.Sprint(payload["model"])))
	if model != "" && model != "<nil>" && (strings.Contains(model, "gpt-image") || strings.Contains(model, "codex-gpt-image")) {
		return true
	}
	modalities, _ := payload["modalities"].([]any)
	for _, raw := range modalities {
		if strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw)), "image") {
			return true
		}
	}
	return false
}

func chatImagePromptText(value any) string {
	switch current := value.(type) {
	case string:
		return current
	case []any:
		var builder strings.Builder
		for _, raw := range current {
			switch part := raw.(type) {
			case string:
				builder.WriteString(part)
			case map[string]any:
				kind := strings.ToLower(strings.TrimSpace(fmt.Sprint(part["type"])))
				if kind == "text" || kind == "input_text" || kind == "output_text" {
					builder.WriteString(chatGPTMessageText(part["text"]))
				}
			}
		}
		return builder.String()
	default:
		return ""
	}
}

func extractImageChatPrompt(payload map[string]any) string {
	if prompt := strings.TrimSpace(chatGPTMessageText(payload["prompt"])); prompt != "" {
		return prompt
	}
	messages, _ := payload["messages"].([]any)
	parts := []string{}
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if message == nil || !strings.EqualFold(strings.TrimSpace(fmt.Sprint(message["role"])), "user") {
			continue
		}
		if prompt := strings.TrimSpace(chatImagePromptText(message["content"])); prompt != "" {
			parts = append(parts, prompt)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func extractImageChatLinks(payload map[string]any) []string {
	messages, _ := payload["messages"].([]any)
	for index := len(messages) - 1; index >= 0; index-- {
		message, _ := messages[index].(map[string]any)
		if message == nil || !strings.EqualFold(strings.TrimSpace(fmt.Sprint(message["role"])), "user") {
			continue
		}
		if links := extractChatGPTImageLinks(message["content"]); len(links) > 0 {
			return links
		}
	}
	return nil
}

func countGeneratedImageTokens(width, height int, quality string) int {
	if width <= 0 || height <= 0 {
		width, height = 1024, 1024
	}
	patches := math.Ceil(float64(width)/32) * math.Ceil(float64(height)/32)
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "low":
		return int(math.Ceil(patches * 17 / 64))
	case "high", "hd":
		return int(math.Ceil(patches * 65 / 16))
	default:
		return int(math.Ceil(patches * 33 / 32))
	}
}

func chatImageUsage(payload map[string]any, prompt, model, quality string, results []map[string]any) map[string]any {
	inputText := countTextTokens(prompt, model)
	_, inputImage := countChatPromptTokens(func() []any {
		messages, _ := payload["messages"].([]any)
		return messages
	}(), model)
	outputImage := 0
	for _, item := range results {
		outputImage += countGeneratedImageTokens(toInt(item["width"], 0), toInt(item["height"], 0), quality)
	}
	return map[string]any{
		"prompt_tokens":     inputText + inputImage,
		"completion_tokens": outputImage,
		"total_tokens":      inputText + inputImage + outputImage,
		"prompt_tokens_details": map[string]any{
			"text_tokens":   inputText,
			"image_tokens":  inputImage,
			"cached_tokens": 0,
		},
		"completion_tokens_details": map[string]any{
			"text_tokens":      0,
			"image_tokens":     outputImage,
			"reasoning_tokens": 0,
		},
	}
}

func chatImageMarkdown(processed []byte) string {
	var payload map[string]any
	if json.Unmarshal(processed, &payload) != nil {
		return "Image generation completed."
	}
	items, _ := payload["data"].([]any)
	images := make([]string, 0, len(items))
	for index, raw := range items {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		if link := strings.TrimSpace(firstValue(item["url"], "")); link != "" {
			images = append(images, fmt.Sprintf("![image_%d](%s)", index+1, link))
			continue
		}
		encoded := strings.TrimSpace(firstValue(item["b64_json"], ""))
		if encoded == "" {
			continue
		}
		mime := "image/png"
		payloadText := encoded
		if strings.HasPrefix(encoded, "data:") {
			if comma := strings.IndexByte(encoded, ','); comma > 0 {
				header := encoded[5:comma]
				if semicolon := strings.IndexByte(header, ';'); semicolon >= 0 {
					header = header[:semicolon]
				}
				if strings.TrimSpace(header) != "" {
					mime = strings.TrimSpace(header)
				}
				payloadText = encoded[comma+1:]
			}
		}
		if decoded, err := base64.StdEncoding.DecodeString(payloadText); err == nil && len(decoded) > 0 {
			switch admin.ImageExtensionFromBytes(decoded) {
			case "jpg", "jpeg":
				mime = "image/jpeg"
			case "gif":
				mime = "image/gif"
			case "webp":
				mime = "image/webp"
			case "svg":
				mime = "image/svg+xml"
			}
		}
		images = append(images, fmt.Sprintf("![image_%d](data:%s;base64,%s)", index+1, mime, payloadText))
	}
	if len(images) == 0 {
		return "Image generation completed."
	}
	return strings.Join(images, "\n\n")
}

func chatImageMarkdownFromURLs(imageURLs []string) string {
	images := make([]string, 0, len(imageURLs))
	for index, link := range imageURLs {
		if strings.TrimSpace(link) == "" {
			continue
		}
		images = append(images, fmt.Sprintf("![image_%d](%s)", index+1, link))
	}
	if len(images) == 0 {
		return "Image generation completed."
	}
	return strings.Join(images, "\n\n")
}

func parseImageChatCount(value any) (int, error) {
	if value == nil {
		return 1, nil
	}
	switch current := value.(type) {
	case float64:
		if current != math.Trunc(current) || current < 1 {
			return 0, invalidImageInputError("n must be an integer greater than or equal to 1")
		}
		return int(current), nil
	case float32:
		if float64(current) != math.Trunc(float64(current)) || current < 1 {
			return 0, invalidImageInputError("n must be an integer greater than or equal to 1")
		}
		return int(current), nil
	case int:
		if current < 1 {
			return 0, invalidImageInputError("n must be an integer greater than or equal to 1")
		}
		return current, nil
	case int64:
		if current < 1 {
			return 0, invalidImageInputError("n must be an integer greater than or equal to 1")
		}
		return int(current), nil
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(current))
		if err != nil || parsed < 1 {
			return 0, invalidImageInputError("n must be an integer greater than or equal to 1")
		}
		return parsed, nil
	default:
		return 0, invalidImageInputError("n must be an integer greater than or equal to 1")
	}
}

func (h *Handler) handleImageChat(w http.ResponseWriter, r *http.Request, identity requestIdentity, payload map[string]any, model, prompt, requestText string, done func(...string)) {
	start := time.Now()
	if strings.TrimSpace(prompt) == "" {
		writeImageProtocolError(w, invalidImageInputError("prompt is required"))
		return
	}
	n, countErr := parseImageChatCount(payload["n"])
	if countErr != nil {
		writeImageProtocolError(w, countErr)
		return
	}
	if rawModel := strings.TrimSpace(chatGPTMessageText(payload["model"])); rawModel == "" {
		model = "gpt-image-2"
	}
	maxN := 4
	if h.store != nil {
		if configured := toInt(h.store.PublicSettings()["image_max_n"], 4); configured > 0 {
			maxN = configured
		}
	}
	if n > maxN {
		n = maxN
	}
	size := strings.TrimSpace(chatGPTMessageText(payload["size"]))
	quality := strings.TrimSpace(chatGPTMessageText(payload["quality"]))
	if quality == "" {
		quality = "auto"
	}
	outputFormat := strings.TrimSpace(chatGPTMessageText(payload["output_format"]))
	links := extractImageChatLinks(payload)
	stream, _ := payload["stream"].(bool)
	outputFormat, formatErr := h.normalizePublicImageOutputFormat(model, outputFormat, stream, len(links) > 0)
	if formatErr != nil {
		writeImageProtocolError(w, invalidImageInputError(formatErr.Error()))
		return
	}
	imagePayload := map[string]any{
		"prompt": prompt, "model": model, "n": n, "size": size, "quality": quality, "output_format": outputFormat,
	}
	if value, ok := payload["frame_count"]; ok {
		imagePayload["frame_count"] = value
	}
	if value, ok := payload["frame_duration_ms"]; ok {
		imagePayload["frame_duration_ms"] = value
	}
	path := "/images/generations"
	if len(links) > 0 {
		imagePayload["image"] = links
		path = "/images/edits"
	}
	body, _ := json.Marshal(imagePayload)
	quotaReservation, release, ok := h.beginLimitedRequest(w, identity, "image", int64(n))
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
	done("upstream_request", "请求上游", "正在等待对话生图响应")
	id := newCompletionID("chatcmpl-")
	created := time.Now().Unix()
	startedText := false
	sentProgress := ""
	var streamWriteErr error
	flusher, _ := w.(http.Flusher)
	writeChunk := func(delta map[string]any, finishReason any) error {
		chunk, _ := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finishReason}},
		})
		if _, err := fmt.Fprintf(w, "data: %s\n\n", chunk); err != nil {
			streamWriteErr = err
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	writeStreamError := func(message string) {
		message = strings.TrimSpace(message)
		if sentProgress != "" && strings.HasPrefix(message, sentProgress) {
			message = strings.TrimSpace(strings.TrimPrefix(message, sentProgress))
		}
		if message != "" {
			delta := map[string]any{"content": message}
			if !startedText {
				delta["role"] = "assistant"
				startedText = true
			}
			writeChunk(delta, nil)
		}
		writeChunk(map[string]any{}, "stop")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}
	ctx := r.Context()
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		ctx = withImageProgressCallback(ctx, func(text string) {
			if strings.TrimSpace(text) == "" {
				return
			}
			delta := map[string]any{"content": text}
			if !startedText {
				delta["role"] = "assistant"
				startedText = true
			}
			writeChunk(delta, nil)
			sentProgress += text
		})
	}
	response, target, err, attempts := h.forwardWithFailoverTracked(ctx, http.MethodPost, path, body, "application/json", true, true)
	defer h.releaseImageTargetQuota(target)
	if err != nil {
		status, _, code, message := imageProtocolError(err)
		policyFailure := admin.IsContentPolicyViolation(code, message)
		if policyFailure {
			if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, id); settleErr == nil {
				quotaSettled = true
				message = h.appendUserKeyPolicyNotice(identity, message)
			}
		}
		h.recordCallWithMeta(identity, target, "/v1/chat/completions", model, start, status, "failed", message, requestText, "", nil, map[string]any{"attempts": attempts, "error_code": code})
		if stream {
			writeStreamError(message)
			return
		}
		writeImageProtocolError(w, err)
		return
	}
	processed, imageURLs, resultImages, processErr := h.processUpstreamImageResponse(&response, outputFormat, "url", prompt, size, n, nil)
	// 图片结果已经完成解析，尽快释放上游响应字节，避免后续响应组装继续持有大对象。
	response.Body = nil
	response.Images = nil
	if processed != nil {
		_ = processed.Close()
	}
	if processErr != nil {
		status, _, code, message := imageProtocolError(processErr)
		policyFailure := admin.IsContentPolicyViolation(code, message)
		if policyFailure {
			if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, id); settleErr == nil {
				quotaSettled = true
				message = h.appendUserKeyPolicyNotice(identity, message)
			}
		}
		h.recordImageTargetResult(target, false, status, message, true)
		h.recordCallWithMeta(identity, target, "/v1/chat/completions", model, start, status, "failed", message, requestText, "", nil, map[string]any{"attempts": attempts, "error_code": code})
		if stream {
			writeStreamError(message)
			return
		}
		writeImageProtocolError(w, processErr)
		return
	}
	if len(imageURLs) == 0 {
		message := "上游响应未返回图片结果"
		h.recordImageTargetResult(target, false, http.StatusBadGateway, message, true)
		h.recordCallWithMeta(identity, target, "/v1/chat/completions", model, start, http.StatusBadGateway, "failed", message, requestText, "", nil, map[string]any{"attempts": attempts, "error_code": "no_image_generated"})
		if stream {
			writeStreamError(message)
			return
		}
		writeError(w, http.StatusBadGateway, message)
		return
	}
	markdown := chatImageMarkdownFromURLs(imageURLs)
	usage := chatImageUsage(payload, prompt, model, quality, resultImages)
	meta := map[string]any{
		"business": "image_chat", "image_results": resultImages, "result_images": resultImages,
		"image_succeeded_count": len(imageURLs), "request_meta": map[string]any{
			"size": size, "quality": quality, "output_format": outputFormat, "response_format": "b64_json", "n": n,
		},
	}
	for key, value := range response.Meta {
		meta[key] = value
	}
	if stream {
		delta := map[string]any{"content": markdown}
		if !startedText {
			delta["role"] = "assistant"
			startedText = true
		}
		if err := writeChunk(delta, nil); err != nil {
			h.releaseImageTargetQuota(target)
			return
		}
		if err := writeChunk(map[string]any{}, "stop"); err != nil {
			h.releaseImageTargetQuota(target)
			return
		}
		if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
			streamWriteErr = err
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		if streamWriteErr != nil {
			return
		}
		quotaSettled = true
		h.recordImageTargetResult(target, true, http.StatusOK, "", true, int64(len(imageURLs)))
		if err := h.settleDeliveredQuota(quotaReservation, int64(len(imageURLs))); err != nil {
			logging.Errorf("对话生图流式响应已写出，但额度结算失败：%v", err)
		}
		h.recordCallWithMeta(identity, target, "/v1/chat/completions", model, start, http.StatusOK, "success", "", requestText, markdown, imageURLs, meta)
		return
	}
	responsePayload := map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": model,
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": markdown}, "finish_reason": "stop"}},
		"usage":   usage,
	}
	encoded, _ := json.Marshal(responsePayload)
	if err := writeCompleteResponse(w, http.StatusOK, "application/json; charset=utf-8", encoded); err != nil {
		h.releaseImageTargetQuota(target)
		h.recordCallWithMeta(identity, target, "/v1/chat/completions", model, start, http.StatusBadGateway, "failed", err.Error(), requestText, "", imageURLs, meta)
		return
	}
	quotaSettled = true
	h.recordImageTargetResult(target, true, http.StatusOK, "", true, int64(len(imageURLs)))
	if err := h.settleDeliveredQuota(quotaReservation, int64(len(imageURLs))); err != nil {
		logging.Errorf("对话生图响应已写出，但额度结算失败：%v", err)
	}
	h.recordCallWithMeta(identity, target, "/v1/chat/completions", model, start, http.StatusOK, "success", "", requestText, markdown, imageURLs, meta)
}
