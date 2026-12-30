package modelapi

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"chatgptapi/internal/admin"
	"chatgptapi/internal/logging"
)

const maxProtocolRequestBytes = 32 << 20

func copySafeUpstreamResponseHeaders(destination, source http.Header) {
	for _, name := range []string{"Content-Type", "Cache-Control", "Content-Language", "Retry-After", "Vary", "X-Accel-Buffering"} {
		for _, value := range source.Values(name) {
			destination.Add(name, value)
		}
	}
}

func decodeProtocolPayload(body io.Reader) (map[string]any, error) {
	decoder := json.NewDecoder(body)
	var payload map[string]any
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("请求体包含多个 JSON 值")
		}
		return nil, err
	}
	if payload == nil {
		return nil, fmt.Errorf("请求 JSON 必须是对象")
	}
	return payload, nil
}

func (h *Handler) serveChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	identity, status, ok, authMessage := h.authenticate(r, "chat")
	if !ok {
		if strings.TrimSpace(authMessage) == "" {
			authMessage = map[bool]string{true: "用户密钥不支持对话", false: "unauthorized"}[status == http.StatusForbidden]
		}
		writeError(w, status, authMessage)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxProtocolRequestBytes)
	payload, err := decodeProtocolPayload(r.Body)
	if err != nil {
		message := "请求内容不是有效 JSON"
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			message = "请求体过大或读取失败"
		}
		writeError(w, http.StatusBadRequest, message)
		return
	}
	messages, ok := payload["messages"].([]any)
	if !ok || len(messages) == 0 {
		if prompt, ok := payload["prompt"].(string); ok && strings.TrimSpace(prompt) != "" {
			messages = []any{map[string]any{"role": "user", "content": prompt}}
			payload["messages"] = messages
		} else {
			writeTextProtocolError(w, errors.New("messages or prompt is required"))
			return
		}
	}
	modelKind := "chat"
	if isImageChatRequest(payload) {
		modelKind = "image"
	}
	model := strings.TrimSpace(fmt.Sprint(payload["model"]))
	if model == "" || model == "<nil>" {
		model, err = h.defaultAPIModel(modelKind)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取系统默认对话模型失败")
			return
		}
		payload["model"] = model
	}
	if !h.requireAPIModel(w, model, modelKind) {
		return
	}
	done := h.registerActive("/v1/chat/completions", model, identity)
	defer done()
	done("request_normalized", "请求已解析", "已完成请求参数解析")
	cfg := h.cacheConfig()
	messages = h.prepareMessages(messages, cfg)
	payload["messages"] = messages
	body, _ := json.Marshal(payload)
	requestText := messagesText(messages)
	if !h.checkRequestContent(w, requestText) {
		return
	}
	if systemPrompt := h.globalSystemPrompt(); systemPrompt != "" {
		messages = prependSystemMessage(messages, systemPrompt)
		payload["messages"] = messages
		body, _ = json.Marshal(payload)
	}
	if modelKind == "image" {
		h.handleImageChat(w, r, identity, payload, model, extractImageChatPrompt(payload), requestText, done)
		return
	}
	stream, _ := payload["stream"].(bool)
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
	cacheKey := ""
	finishInflight := func() {}
	if !stream && cfg.Enabled && cfg.TTLSeconds > 0 {
		cacheKey = protocolCacheKey("/v1/chat/completions", payload, messages, false, identity)
		if entry, ok := h.getCached(cacheKey, cfg); ok {
			start := time.Now()
			h.recordCall(identity, upstreamTarget{}, "/v1/chat/completions", model, start, entry.Status, "success", "", requestText, string(entry.Body), nil)
			if err := writeCompleteResponse(w, entry.Status, entry.ContentType, entry.Body); err != nil {
				return
			}
			quotaSettled = true
			if err := h.settleDeliveredQuota(quotaReservation, 1); err != nil {
				logging.Errorf("对话缓存响应已写出，但额度结算失败：%v", err)
			}
			return
		}
		owner, wait, finish := h.beginInflightCacheCall(cacheKey, cfg)
		if !owner {
			if h.waitInflightCacheCall(r.Context(), wait) {
				if entry, ok := h.getCached(cacheKey, cfg); ok {
					h.recordCall(identity, upstreamTarget{}, "/v1/chat/completions", model, time.Now(), entry.Status, "success", "", requestText, string(entry.Body), nil)
					if err := writeCompleteResponse(w, entry.Status, entry.ContentType, entry.Body); err != nil {
						return
					}
					quotaSettled = true
					if err := h.settleDeliveredQuota(quotaReservation, 1); err != nil {
						logging.Errorf("对话缓存响应已写出，但额度结算失败：%v", err)
					}
					return
				}
			}
		} else {
			finishInflight = finish
			defer finishInflight()
		}
	}
	start := time.Now()
	if stream {
		done("upstream_streaming", "连接上游", "正在转发流式响应")
		_, quotaSettled = h.streamForward(w, r, identity, "/chat/completions", body, "application/json", "chat", model, requestText, quotaReservation, done, nil)
		return
	}
	done("upstream_request", "请求上游", "正在等待上游响应")
	response, target, err := h.forwardWithFailover(r.Context(), http.MethodPost, "/chat/completions", body, "application/json", false)
	if err != nil {
		if r.Context().Err() != nil {
			h.recordCall(identity, target, "/v1/chat/completions", model, start, 499, "failed", "客户端取消", requestText, "", nil)
			return
		}
		status, _, code, message := textProtocolError(err)
		policyFailure := admin.IsContentPolicyViolation(code, message)
		if policyFailure {
			if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
				quotaSettled = true
				message = h.appendUserKeyPolicyNotice(identity, message)
			}
		}
		h.recordCall(identity, target, "/v1/chat/completions", model, start, status, "failed", message, requestText, "", nil)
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
	content := chatResponseText(result)
	policyFailure := admin.IsContentPolicyViolation("", content)
	logOutcome, publicError := "success", ""
	if policyFailure {
		logOutcome, publicError = "text_review", "上游返回内容安全策略拒绝"
	}
	h.recordCall(identity, target, "/v1/chat/completions", model, start, response.Status, logOutcome, publicError, requestText, content, nil)
	if policyFailure {
		notice := h.appendUserKeyPolicyNotice(identity, "")
		content = h.appendUserKeyPolicyNotice(identity, content)
		response.Body = appendPolicyNoticeToJSONResponse(response.Body, notice, "chat")
	}
	if cacheKey != "" {
		h.storeCached(cacheKey, cfg, response.Body, "application/json; charset=utf-8", response.Status)
	}
	if err := writeCompleteResponse(w, response.Status, "application/json; charset=utf-8", response.Body); err != nil {
		return
	}
	quotaSettled = true
	if err := h.settleDeliveredQuotaWithPolicy(quotaReservation, 1, policyFailure, content, fmt.Sprint(time.Now().UnixNano())); err != nil {
		logging.Errorf("对话响应已写出，但额度结算失败：%v", err)
	}
}

func (h *Handler) serveResponses(w http.ResponseWriter, r *http.Request) {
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
	r.Body = http.MaxBytesReader(w, r.Body, maxProtocolRequestBytes)
	payload, err := decodeProtocolPayload(r.Body)
	if err != nil {
		message := "请求内容不是有效 JSON"
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			message = "请求体读取失败"
		}
		writeError(w, http.StatusBadRequest, message)
		return
	}
	body, _ := json.Marshal(payload)
	model := strings.TrimSpace(fmt.Sprint(payload["model"]))
	if model == "" || model == "<nil>" {
		model, err = h.defaultAPIModel("chat")
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取系统默认对话模型失败")
			return
		}
		payload["model"] = model
		body, _ = json.Marshal(payload)
	}
	if !h.requireAPIModel(w, model, "chat") {
		return
	}
	done := h.registerActive("/v1/responses", model, identity)
	defer done()
	done("request_normalized", "请求已解析", "已完成 Responses 参数解析")
	requestText := extractContentText(payload["input"])
	if strings.TrimSpace(requestText) == "" {
		requestText = fmt.Sprint(payload["input"])
	}
	if !h.checkRequestContent(w, requestText) {
		return
	}
	if systemPrompt := h.globalSystemPrompt(); systemPrompt != "" {
		existing := strings.TrimSpace(fmt.Sprint(payload["instructions"]))
		if existing == "" || existing == "<nil>" {
			payload["instructions"] = systemPrompt
		} else {
			payload["instructions"] = systemPrompt + "\n\n" + existing
		}
		body, _ = json.Marshal(payload)
	}
	cfg := h.cacheConfig()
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
	start := time.Now()
	if stream, _ := payload["stream"].(bool); stream {
		done("upstream_streaming", "连接上游", "正在转发流式响应")
		_, quotaSettled = h.streamForward(w, r, identity, "/responses", body, "application/json", "responses", model, requestText, quotaReservation, done, nil)
		return
	}
	done("upstream_request", "请求上游", "正在等待上游响应")
	cacheKey := ""
	finishInflight := func() {}
	if cfg.Enabled && cfg.TTLSeconds > 0 {
		cacheKey = protocolCacheKey("/v1/responses", payload, payload["input"], false, identity)
		if entry, ok := h.getCached(cacheKey, cfg); ok {
			start = time.Now()
			h.recordCall(identity, upstreamTarget{}, "/v1/responses", model, start, entry.Status, "success", "", requestText, string(entry.Body), nil)
			if err := writeCompleteResponse(w, entry.Status, entry.ContentType, entry.Body); err != nil {
				return
			}
			quotaSettled = true
			if err := h.settleDeliveredQuota(quotaReservation, 1); err != nil {
				logging.Errorf("Responses 缓存响应已写出，但额度结算失败：%v", err)
			}
			return
		}
		owner, wait, finish := h.beginInflightCacheCall(cacheKey, cfg)
		if !owner {
			if h.waitInflightCacheCall(r.Context(), wait) {
				if entry, ok := h.getCached(cacheKey, cfg); ok {
					h.recordCall(identity, upstreamTarget{}, "/v1/responses", model, time.Now(), entry.Status, "success", "", requestText, string(entry.Body), nil)
					if err := writeCompleteResponse(w, entry.Status, entry.ContentType, entry.Body); err != nil {
						return
					}
					quotaSettled = true
					if err := h.settleDeliveredQuota(quotaReservation, 1); err != nil {
						logging.Errorf("Responses 缓存响应已写出，但额度结算失败：%v", err)
					}
					return
				}
			}
		} else {
			finishInflight = finish
			defer finishInflight()
		}
	}
	response, target, err := h.forwardWithFailover(r.Context(), http.MethodPost, "/responses", body, "application/json", false)
	if err != nil {
		if r.Context().Err() != nil {
			h.recordCall(identity, target, "/v1/responses", model, start, 499, "failed", "客户端取消", requestText, "", nil)
			return
		}
		status, _, code, message := textProtocolError(err)
		policyFailure := admin.IsContentPolicyViolation(code, message)
		if policyFailure {
			if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
				quotaSettled = true
				message = h.appendUserKeyPolicyNotice(identity, message)
			}
		}
		h.recordCall(identity, target, "/v1/responses", model, start, status, "failed", message, requestText, "", nil)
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
	responseText := string(response.Body)
	policyFailure := admin.IsContentPolicyViolation("", responseText)
	logOutcome, publicError := "success", ""
	if policyFailure {
		logOutcome, publicError = "text_review", "上游返回内容安全策略拒绝"
	}
	h.recordCall(identity, target, "/v1/responses", model, start, response.Status, logOutcome, publicError, requestText, responseText, nil)
	if policyFailure {
		notice := h.appendUserKeyPolicyNotice(identity, "")
		responseText = h.appendUserKeyPolicyNotice(identity, responseText)
		response.Body = appendPolicyNoticeToJSONResponse(response.Body, notice, "responses")
	}
	if cacheKey != "" {
		h.storeCached(cacheKey, cfg, response.Body, "application/json; charset=utf-8", response.Status)
	}
	if err := writeCompleteResponse(w, response.Status, "application/json; charset=utf-8", response.Body); err != nil {
		return
	}
	quotaSettled = true
	if err := h.settleDeliveredQuotaWithPolicy(quotaReservation, 1, policyFailure, responseText, fmt.Sprint(time.Now().UnixNano())); err != nil {
		logging.Errorf("Responses 响应已写出，但额度结算失败：%v", err)
	}
}

type imageStreamOptions struct {
	outputFormat   string
	responseFormat string
	size           string
	requestMeta    map[string]any
}

func imageStreamCallMeta(options *imageStreamOptions, requested, succeeded int) map[string]any {
	meta := map[string]any{
		"image_requested_count": max(0, requested),
		"image_succeeded_count": max(0, succeeded),
		"image_count":           max(0, succeeded),
	}
	if options != nil && options.requestMeta != nil {
		requestMeta := make(map[string]any, len(options.requestMeta))
		for key, value := range options.requestMeta {
			requestMeta[key] = value
		}
		meta["request_meta"] = requestMeta
	}
	return meta
}

// streamForward 统一处理流式上游。图片流不会直接透传，完成事件必须经过
// 图片放大、资产存储、CF 图床和调用日志链路后再返回给客户端。
func (h *Handler) streamForward(w http.ResponseWriter, r *http.Request, identity requestIdentity, path string, body []byte, contentType, kind, model, requestText string, quotaReservation *admin.QuotaReservation, updateStage func(...string), imageOptions *imageStreamOptions, replayBody ...func() (io.ReadCloser, error)) (int, bool) {
	quotaFinalized := false
	defer func() {
		if quotaReservation != nil && !quotaFinalized {
			_ = h.releaseQuota(quotaReservation)
		}
	}()
	targets := h.upstreamTargetsWithContext(r.Context(), kind == "image")
	targets = h.limitTargetAttempts(targets, kind == "image")
	if len(targets) == 0 {
		writeError(w, http.StatusServiceUnavailable, "未配置可用的 OpenAI 兼容上游")
		return 0, false
	}
	imageLimit := 0
	if kind == "image" {
		imageLimit = h.imageTargetConcurrency()
	}
	start := time.Now()
	var lastErr error
	var lastTarget upstreamTarget
	maxAttempts := h.maxUpstreamAttempts(kind == "image", len(targets))
	attemptsUsed := 0
	attemptedTargets := make([]bool, len(targets))
	for attemptsUsed < maxAttempts {
		slotBlocked := false
		for targetIndex := range targets {
			if attemptedTargets[targetIndex] || attemptsUsed >= maxAttempts {
				continue
			}
			target := targets[targetIndex]
			lastTarget = target
			release := func() {}
			if kind == "image" {
				var acquired bool
				var full bool
				quotaUnits := int64(1)
				if imageOptions != nil {
					quotaUnits = int64(imageOptions.requestedCount())
				}
				release, acquired, full = h.acquireImageTargetSlotDetailed(&target, imageLimit, quotaUnits)
				if !acquired {
					if imageTargetHasNoUsableQuota(target) {
						attemptedTargets[targetIndex] = true
						continue
					}
					if full {
						lastErr = fmt.Errorf("上游账号图片并发已满")
						slotBlocked = true
					} else {
						attemptedTargets[targetIndex] = true
						lastErr = fmt.Errorf("上游账号可用图片额度不足")
					}
					continue
				}
			}
			attemptedTargets[targetIndex] = true
			attemptsUsed++
			if target.Email != "" && updateStage != nil {
				updateStage("account_selected", "已选择账号", "已选择上游账号", target.Email)
			}
			target.ensureClient()
			if target.Mode == "chatgpt" {
				// ChatGPT 图片上游不是 OpenAI SSE：它先提交会话，再轮询并下载结果。
				// 不能把图片请求交给文本 streamChatGPT，否则客户端只会收到文本块而没有图片。
				if kind == "image" && (path == "/images/generations" || path == "/images/edits") && imageOptions != nil {
					var response upstreamResponse
					var imageErr error
					if path == "/images/edits" && len(replayBody) > 0 && replayBody[0] != nil {
						editBody, openErr := replayBody[0]()
						if openErr != nil {
							release()
							writeError(w, http.StatusInternalServerError, "读取图片编辑临时文件失败")
							return 0, false
						}
						response, imageErr = h.forwardChatGPTImageEdit(r.Context(), target, editBody, contentType, release)
						closeErr := editBody.Close()
						if imageErr == nil {
							imageErr = closeErr
						}
					} else {
						response, imageErr = h.forwardChatGPT(r.Context(), target, path, body, contentType, release)
					}
					release()
					if imageErr != nil {
						if r.Context().Err() != nil {
							h.releaseImageTargetQuota(target)
							h.recordCall(identity, target, "/v1"+path, model, start, 499, "failed", "客户端取消", requestText, "", nil)
							return 0, false
						}
						statusCode, _, errorCode, message := imageProtocolError(imageErr)
						policyFailure := admin.IsContentPolicyViolation(errorCode, message)
						if policyFailure {
							if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
								quotaFinalized = true
								message = h.appendUserKeyPolicyNotice(identity, message)
							}
						}
						h.recordImageTargetResult(target, false, statusCode, imageErr.Error(), true)
						outcome := "failed"
						if policyFailure {
							outcome = "text_review"
						}
						h.recordCallWithMeta(identity, target, "/v1"+path, model, start, statusCode, outcome, message, requestText, "", nil, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), 0))
						lastErr = imageErr
						if statusCode == http.StatusBadRequest {
							writeImageProtocolError(w, imageErr)
							return 0, quotaFinalized
						}
						continue
					}
					processed, imageURLs, resultImages, processErr := h.processUpstreamImageResponse(&response, imageOptions.outputFormat, imageOptions.responseFormat, requestText, imageOptions.size, imageOptions.requestedCount(), nil)
					// 图片结果已经完成解析，尽快释放上游响应字节，避免流式响应组装期间继续持有大对象。
					response.Body = nil
					response.Images = nil
					if processErr != nil {
						statusCode, _, errorCode, message := imageProtocolError(processErr)
						policyFailure := admin.IsContentPolicyViolation(errorCode, message)
						if policyFailure {
							if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
								quotaFinalized = true
								message = h.appendUserKeyPolicyNotice(identity, message)
							}
						}
						h.recordImageTargetResult(target, false, http.StatusBadGateway, processErr.Error(), true)
						outcome := "failed"
						if policyFailure {
							outcome = "text_review"
						}
						h.recordCallWithMeta(identity, target, "/v1"+path, model, start, statusCode, outcome, message, requestText, "", imageURLs, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), len(imageURLs)))
						if policyFailure {
							writeImageProtocolErrorWithMessage(w, processErr, message)
							return 0, quotaFinalized
						}
						return 0, false
					}
					defer processed.Close()
					if len(imageURLs) == 0 {
						message := "上游响应未返回图片结果"
						h.recordImageTargetResult(target, false, http.StatusBadGateway, message, true)
						h.recordCallWithMeta(identity, target, "/v1"+path, model, start, http.StatusBadGateway, "failed", message, requestText, "", nil, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), 0))
						writeError(w, http.StatusBadGateway, message)
						return 0, false
					}
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					w.Header().Set("Cache-Control", "no-cache")
					w.WriteHeader(http.StatusOK)
					quality := firstValue(imageOptions.requestMeta["quality"], "auto")
					itemIndex := 0
					streamErr := forEachImageResponseItem(processed, func(rawItem json.RawMessage) error {
						result := map[string]any{}
						if itemIndex < len(resultImages) {
							result = resultImages[itemIndex]
						}
						itemIndex++
						usage := imageUsagePayload(requestText, model, 0, []map[string]any{result}, quality)
						encoded, encodeErr := completedImageStreamPayloadRaw(rawItem, result, usage, imageURLs)
						if encodeErr != nil {
							return encodeErr
						}
						if _, err := fmt.Fprintf(w, "event: image_generation.completed\ndata: %s\n\n", encoded); err != nil {
							return err
						}
						return nil
					})
					if streamErr != nil {
						h.releaseImageTargetQuota(target)
						h.recordCallWithMeta(identity, target, "/v1"+path, model, start, http.StatusBadGateway, "failed", streamErr.Error(), requestText, "", imageURLs, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), len(imageURLs)))
						return 0, false
					}
					if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
						h.releaseImageTargetQuota(target)
						h.recordCallWithMeta(identity, target, "/v1"+path, model, start, http.StatusBadGateway, "failed", err.Error(), requestText, "", imageURLs, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), len(imageURLs)))
						return 0, false
					}
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					h.recordImageTargetResult(target, true, http.StatusOK, "", true, int64(len(imageURLs)))
					callMeta := imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), len(imageURLs))
					for key, value := range response.Meta {
						callMeta[key] = value
					}
					h.recordCallWithMeta(identity, target, "/v1"+path, model, start, http.StatusOK, "success", "", requestText, "", imageURLs, callMeta)
					quotaFinalized = true
					if err := h.settleDeliveredQuota(quotaReservation, int64(len(imageURLs))); err != nil {
						logging.Errorf("图片流式响应已写出，但额度结算失败：%v", err)
					}
					return len(imageURLs), quotaFinalized
				}
				// 暂存 ChatGPT SSE，只有完整成功后才发送给客户端。这样上游在 SSE
				// 中返回账号额度或认证错误时，仍可在客户端收到响应前切换账号。
				bufferedResponse := httptest.NewRecorder()
				_, streamErr := h.streamChatGPT(bufferedResponse, r, target, path, model, body)
				release()
				if streamErr != nil && r.Context().Err() != nil {
					h.releaseImageTargetQuota(target)
					h.recordCall(identity, target, "/v1"+path, model, start, 499, "failed", "客户端取消", requestText, "", nil)
					return 0, false
				}
				if streamErr != nil {
					lastErr = streamErr
					statusCode, _, errorCode, message := textProtocolError(streamErr)
					policyFailure := admin.IsContentPolicyViolation(errorCode, message)
					if policyFailure {
						if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
							quotaFinalized = true
							message = h.appendUserKeyPolicyNotice(identity, message)
						}
					}
					h.recordImageTargetResult(target, false, statusCode, streamErr.Error(), kind == "image")
					outcome := "failed"
					if policyFailure {
						outcome = "text_review"
					}
					h.recordCall(identity, target, "/v1"+path, model, start, statusCode, outcome, message, requestText, "", nil)
					if statusCode == http.StatusBadRequest && !retryConversationAccountFailure(streamErr) {
						if policyFailure {
							writeTextProtocolErrorWithMessage(w, streamErr, message)
						} else {
							writeTextProtocolError(w, streamErr)
						}
						return 0, quotaFinalized
					}
					h.releaseImageTargetQuota(target)
					continue
				}
				copySafeUpstreamResponseHeaders(w.Header(), bufferedResponse.Header())
				statusCode := bufferedResponse.Code
				if statusCode == 0 {
					statusCode = http.StatusOK
				}
				w.WriteHeader(statusCode)
				if _, writeErr := io.Copy(w, bufferedResponse.Body); writeErr != nil {
					h.recordCall(identity, target, "/v1"+path, model, start, http.StatusBadGateway, "failed", writeErr.Error(), requestText, "", nil)
					h.releaseImageTargetQuota(target)
					return 0, false
				}
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				h.recordImageTargetResult(target, true, http.StatusOK, "", kind == "image")
				h.recordCall(identity, target, "/v1"+path, model, start, http.StatusOK, "success", "", requestText, "", nil)
				quotaFinalized = true
				if err := h.settleDeliveredQuota(quotaReservation, 1); err != nil {
					logging.Errorf("对话流式响应已写出，但额度结算失败：%v", err)
				}
				return 1, quotaFinalized
			}
			requestBody := body
			requestContentType := contentType
			var requestReader io.Reader = bytes.NewReader(requestBody)
			var requestCloser io.Closer
			var replay func() (io.ReadCloser, error)
			if len(replayBody) > 0 && replayBody[0] != nil && path == "/images/edits" && target.Mode != "chatgpt" {
				fileBody, openErr := replayBody[0]()
				if openErr != nil {
					release()
					writeError(w, http.StatusInternalServerError, "读取图片编辑临时文件失败")
					return 0, false
				}
				requestReader, requestCloser = fileBody, fileBody
				replay = replayBody[0]
			}
			if path == "/images/edits" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "application/json") {
				converted, convertedType, convertErr := buildOpenAICompatibleImageEditMultipart(r.Context(), target, body)
				if convertErr != nil {
					release()
					h.releaseImageTargetQuota(target)
					status, _, code, message := imageProtocolError(convertErr)
					meta := imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), 0)
					meta["error_code"] = code
					h.recordCallWithMeta(identity, target, "/v1"+path, model, start, status, "failed", message, requestText, "", nil, meta)
					writeImageProtocolError(w, convertErr)
					return 0, false
				}
				requestBody = converted
				requestContentType = convertedType
			}
			request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target.BaseURL+path, requestReader)
			if err != nil {
				if requestCloser != nil {
					_ = requestCloser.Close()
				}
				release()
				lastErr = err
				continue
			}
			if requestCloser != nil {
				if file, ok := requestCloser.(*os.File); ok {
					if info, statErr := file.Stat(); statErr == nil {
						request.ContentLength = info.Size()
					}
				}
			}
			if replay != nil {
				request.GetBody = replay
			}
			if err != nil {
				release()
				h.releaseImageTargetQuota(target)
				lastErr = err
				continue
			}
			request.Header.Set("Authorization", "Bearer "+target.APIKey)
			request.Header.Set("Content-Type", requestContentType)
			request.Header.Set("Accept", "text/event-stream")
			client := target.Client
			if client == nil {
				client = &http.Client{Timeout: 5 * time.Minute}
			}
			response, err := client.Do(request)
			if requestCloser != nil {
				_ = requestCloser.Close()
			}
			if err != nil {
				release()
				if r.Context().Err() != nil {
					h.releaseImageTargetQuota(target)
					h.recordCall(identity, target, "/v1"+path, model, start, 499, "failed", "客户端取消", requestText, "", nil)
					return 0, false
				}
				lastErr = err
				h.recordImageTargetResult(target, false, statusCodeFromError(err), err.Error(), kind == "image")
				continue
			}
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				detail, _ := io.ReadAll(io.LimitReader(response.Body, 2<<20))
				response.Body.Close()
				release()
				lastErr = fmt.Errorf("上游返回 HTTP %d: %s", response.StatusCode, truncate(string(detail), 300))
				h.recordImageTargetResult(target, false, response.StatusCode, string(detail), kind == "image")
				if response.StatusCode == http.StatusBadRequest && !retryConversationAccountFailure(lastErr) {
					message := strings.TrimSpace(string(detail))
					policyFailure := admin.IsContentPolicyViolation("", message)
					if policyFailure {
						if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
							quotaFinalized = true
							message = h.appendUserKeyPolicyNotice(identity, message)
						}
					}
					outcome := "failed"
					if policyFailure {
						outcome = "text_review"
					}
					h.recordCallWithMeta(identity, target, "/v1"+path, model, start, response.StatusCode, outcome, message, requestText, string(detail), nil, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), 0))
					if policyFailure {
						writeError(w, response.StatusCode, "请求未通过内容审核，请调整内容后重试。")
						return 0, quotaFinalized
					}
					break
				}
				continue
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			w.WriteHeader(response.StatusCode)
			flusher, _ := w.(http.Flusher)
			reader := bufio.NewReaderSize(response.Body, 32<<10)
			var transcript strings.Builder
			var streamErr error
			streamComplete := false
			imageURLs := make([]string, 0)
			imageCount := 0
			seenImages := make(map[string]struct{})
			for {
				chunk, readErr := reader.ReadSlice('\n')
				if len(chunk) > 0 {
					if upstreamStreamCompleted(chunk) {
						streamComplete = true
					}
					outChunk := chunk
					if kind == "image" && imageOptions != nil {
						transformed, count, urls, handled, transformErr := h.transformImageStreamChunk(chunk, imageOptions, model, requestText, seenImages)
						if transformErr != nil {
							streamErr = transformErr
							break
						}
						if handled {
							outChunk = transformed
							imageCount += count
							imageURLs = append(imageURLs, urls...)
						}
					}
					if _, writeErr := w.Write(outChunk); writeErr != nil {
						streamErr = fmt.Errorf("写入流式响应失败：%w", writeErr)
						break
					}
					if flusher != nil {
						flusher.Flush()
					}
					if transcript.Len() < 65536 {
						remaining := 65536 - transcript.Len()
						if len(outChunk) > remaining {
							outChunk = outChunk[:remaining]
						}
						transcript.Write(outChunk)
					}
				}
				if readErr == bufio.ErrBufferFull {
					continue
				}
				if readErr != nil {
					if readErr != io.EOF {
						streamErr = fmt.Errorf("读取上游流式响应失败：%w", readErr)
					}
					break
				}
			}
			_ = response.Body.Close()
			release()
			if r.Context().Err() != nil {
				h.releaseImageTargetQuota(target)
				h.recordCallWithMeta(identity, target, "/v1"+path, model, start, 499, "failed", "客户端取消", requestText, transcript.String(), imageURLs, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), imageCount))
				return 0, false
			}
			if streamErr != nil {
				h.recordImageTargetResult(target, false, http.StatusBadGateway, streamErr.Error(), kind == "image")
				h.recordCallWithMeta(identity, target, "/v1"+path, model, start, http.StatusBadGateway, "failed", streamErr.Error(), requestText, transcript.String(), imageURLs, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), imageCount))
				return 0, false
			}
			if !streamComplete {
				streamErr = fmt.Errorf("上游流式响应未正常完成")
				h.recordImageTargetResult(target, false, http.StatusBadGateway, streamErr.Error(), kind == "image")
				h.recordCallWithMeta(identity, target, "/v1"+path, model, start, http.StatusBadGateway, "failed", streamErr.Error(), requestText, transcript.String(), imageURLs, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), imageCount))
				return 0, false
			}
			transcriptText := transcript.String()
			policyFailure := admin.IsContentPolicyViolation("", transcriptText)
			if kind == "image" && imageCount > 0 {
				policyFailure = false
			}
			if kind == "image" && imageCount == 0 {
				message := "上游流式响应未返回图片"
				if policyFailure {
					if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, transcriptText, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
						quotaFinalized = true
						message = h.appendUserKeyPolicyNotice(identity, transcriptText)
					}
					h.releaseImageTargetQuota(target)
					h.recordCallWithMeta(identity, target, "/v1"+path, model, start, response.StatusCode, "text_review", message, requestText, transcriptText, nil, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), 0))
					return 0, quotaFinalized
				}
				h.recordImageTargetResult(target, false, http.StatusBadGateway, message, true)
				h.recordCallWithMeta(identity, target, "/v1"+path, model, start, http.StatusBadGateway, "failed", message, requestText, transcriptText, nil, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), 0))
				return 0, false
			}
			h.recordImageTargetResult(target, true, response.StatusCode, "", kind == "image", int64(imageCount))
			if policyFailure {
				quotaFinalized = true
				if err := h.settleDeliveredQuotaWithPolicy(quotaReservation, 1, true, transcriptText, fmt.Sprint(time.Now().UnixNano())); err != nil {
					logging.Errorf("流式策略拒绝已返回，但用户密钥违规结算失败：%v", err)
				} else {
					message := h.appendUserKeyPolicyNotice(identity, transcriptText)
					transcriptText = message
				}
				message := transcriptText
				h.recordCallWithMeta(identity, target, "/v1"+path, model, start, response.StatusCode, "text_review", message, requestText, transcriptText, imageURLs, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), imageCount))
				return imageCount, quotaFinalized
			}
			h.recordCallWithMeta(identity, target, "/v1"+path, model, start, response.StatusCode, "success", "", requestText, transcriptText, imageURLs, imageStreamCallMeta(imageOptions, imageOptions.requestedCount(), imageCount))
			settleUnits := int64(1)
			if kind == "image" && imageCount > 0 {
				settleUnits = int64(imageCount)
			}
			quotaFinalized = true
			if err := h.settleDeliveredQuota(quotaReservation, settleUnits); err != nil {
				logging.Errorf("完整流式响应已写出，但额度结算失败：%v", err)
			}
			return imageCount, quotaFinalized
		}
		if attemptsUsed >= maxAttempts || !slotBlocked {
			break
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-r.Context().Done():
			if !timer.Stop() {
				<-timer.C
			}
			return 0, false
		case <-timer.C:
		}
	}
	if kind == "image" && lastErr != nil {
		status, _, _, message := imageProtocolError(lastErr)
		h.recordCall(identity, lastTarget, "/v1"+path, model, start, status, "failed", message, requestText, "", nil)
		writeImageProtocolError(w, lastErr)
		return 0, false
	}
	status, _, _, message := textProtocolError(lastErr)
	h.recordCall(identity, lastTarget, "/v1"+path, model, start, status, "failed", message, requestText, "", nil)
	writeTextProtocolError(w, lastErr)
	return 0, false
}

func upstreamStreamCompleted(chunk []byte) bool {
	text := string(chunk)
	if strings.Contains(text, "data: [DONE]") || strings.Contains(text, "event: response.completed") || strings.Contains(text, "event: message_stop") || strings.Contains(text, "event: image_generation.completed") {
		return true
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var event map[string]any
		if json.Unmarshal([]byte(payload), &event) != nil {
			continue
		}
		typeName := strings.TrimSpace(fmt.Sprint(event["type"]))
		if typeName == "response.completed" || typeName == "message_stop" || typeName == "image_generation.completed" {
			return true
		}
		choices, _ := event["choices"].([]any)
		for _, rawChoice := range choices {
			choice, _ := rawChoice.(map[string]any)
			if reason := choice["finish_reason"]; reason != nil && fmt.Sprint(reason) != "<nil>" {
				return true
			}
		}
	}
	return false
}

func (options *imageStreamOptions) requestedCount() int {
	if options == nil {
		return 0
	}
	return max(0, toInt(options.requestMeta["n"], 0))
}

// transformImageStreamChunk 将兼容上游的图片 SSE 完成事件转换为统一事件。
// 非图片进度事件原样返回；同一图片的重复事件只处理一次。
func imageOutputMetadata(results []map[string]any) []any {
	metadata := make([]any, 0, len(results))
	for _, result := range results {
		item := map[string]any{}
		if width := toInt(result["width"], 0); width > 0 {
			item["width"] = width
		}
		if height := toInt(result["height"], 0); height > 0 {
			item["height"] = height
		}
		metadata = append(metadata, item)
	}
	return metadata
}

func completedImageStreamPayload(item, result map[string]any, usage map[string]any, imageURLs []string) map[string]any {
	payload := map[string]any{"type": "image_generation.completed"}
	if item != nil {
		if value := firstValue(item["b64_json"], ""); value != "" {
			payload["b64_json"] = value
		}
		if value := firstValue(item["url"], ""); value != "" {
			payload["url"] = value
		}
	}
	if usage != nil {
		payload["usage"] = usage
	}
	if result != nil {
		payload["_image_metadata"] = imageOutputMetadata([]map[string]any{result})
	}
	if len(imageURLs) > 0 {
		payload["_image_urls"] = imageURLs
	}
	return payload
}

func completedImageStreamPayloadRaw(item json.RawMessage, result map[string]any, usage map[string]any, imageURLs []string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if len(item) > 0 {
		if err := json.Unmarshal(item, &fields); err != nil {
			return nil, err
		}
	}
	var encoded bytes.Buffer
	encoded.WriteByte('{')
	firstField := true
	typeJSON, _ := json.Marshal("image_generation.completed")
	writeRawJSONField(&encoded, &firstField, "type", typeJSON)
	for _, key := range []string{"b64_json", "url"} {
		if value := fields[key]; len(value) > 0 {
			writeRawJSONField(&encoded, &firstField, key, value)
		}
	}
	if usage != nil {
		usageJSON, err := json.Marshal(usage)
		if err != nil {
			return nil, err
		}
		writeRawJSONField(&encoded, &firstField, "usage", usageJSON)
	}
	if result != nil {
		metadataJSON, err := json.Marshal(imageOutputMetadata([]map[string]any{result}))
		if err != nil {
			return nil, err
		}
		writeRawJSONField(&encoded, &firstField, "_image_metadata", metadataJSON)
	}
	if len(imageURLs) > 0 {
		urlsJSON, err := json.Marshal(imageURLs)
		if err != nil {
			return nil, err
		}
		writeRawJSONField(&encoded, &firstField, "_image_urls", urlsJSON)
	}
	encoded.WriteByte('}')
	return encoded.Bytes(), nil
}

func (h *Handler) transformImageStreamChunk(chunk []byte, options *imageStreamOptions, model, prompt string, seen map[string]struct{}) ([]byte, int, []string, bool, error) {
	line := bytes.TrimSpace(chunk)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return chunk, 0, nil, false, nil
	}
	data := bytes.TrimSpace(line[len("data:"):])
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return chunk, 0, nil, false, nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(data, &payload); err != nil {
		return chunk, 0, nil, false, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(payload["data"], &items); err != nil || len(items) == 0 {
		return chunk, 0, nil, false, nil
	}
	output := make([]byte, 0, len(chunk))
	count := 0
	urls := make([]string, 0, len(items))
	for _, rawItem := range items {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(rawItem, &item); err != nil || item == nil {
			continue
		}
		identityRaw := item["b64_json"]
		if len(identityRaw) == 0 {
			identityRaw = item["url"]
		}
		if len(identityRaw) == 0 {
			continue
		}
		identityBytes := identityRaw
		if bytes.IndexByte(identityRaw, '\\') >= 0 {
			identityBytes = []byte(rawJSONString(identityRaw))
		} else if len(identityRaw) >= 2 && identityRaw[0] == '"' && identityRaw[len(identityRaw)-1] == '"' {
			identityBytes = identityRaw[1 : len(identityRaw)-1]
		}
		digest := sha256.Sum256(identityBytes)
		identity := string(digest[:])
		if _, exists := seen[identity]; exists {
			continue
		}
		seen[identity] = struct{}{}
		var one bytes.Buffer
		one.WriteString(`{"data":[`)
		one.Write(rawItem)
		one.WriteString(`]}`)
		processed, imageURLs, resultImages, err := h.processImageResponseWithResults(one.Bytes(), options.outputFormat, options.responseFormat, prompt, options.size)
		if err != nil {
			return nil, 0, nil, true, err
		}
		processedBytes, bytesErr := processed.Bytes()
		_ = processed.Close()
		if bytesErr != nil {
			return nil, 0, nil, true, bytesErr
		}
		var normalized map[string]json.RawMessage
		if err := json.Unmarshal(processedBytes, &normalized); err != nil {
			return nil, 0, nil, true, err
		}
		var normalizedItems []json.RawMessage
		if err := json.Unmarshal(normalized["data"], &normalizedItems); err != nil || len(normalizedItems) == 0 {
			continue
		}
		result := map[string]any{}
		if len(resultImages) > 0 {
			result = resultImages[0]
		}
		quality := "auto"
		if options != nil && options.requestMeta != nil {
			quality = firstValue(options.requestMeta["quality"], "auto")
		}
		usage := imageUsagePayload(prompt, model, 0, []map[string]any{result}, quality)
		if len(imageURLs) > 0 {
			urls = append(urls, imageURLs...)
		}
		encoded, err := completedImageStreamPayloadRaw(normalizedItems[0], result, usage, imageURLs)
		if err != nil {
			return nil, 0, nil, true, err
		}
		output = append(output, []byte("event: image_generation.completed\ndata: ")...)
		output = append(output, encoded...)
		output = append(output, []byte("\n\n")...)
		count++
	}
	if count == 0 {
		return chunk, 0, nil, false, nil
	}
	return output, count, urls, true, nil
}

func messagesText(messages []any) string {
	var builder strings.Builder
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		builder.WriteString(fmt.Sprint(message["role"]))
		builder.WriteString(": ")
		switch content := message["content"].(type) {
		case string:
			builder.WriteString(content)
		case []any:
			for _, part := range content {
				if item, ok := part.(map[string]any); ok {
					if text := fmt.Sprint(item["text"]); text != "" && text != "<nil>" {
						builder.WriteString(text)
					}
				}
			}
		default:
			builder.WriteString(fmt.Sprint(content))
		}
		builder.WriteString("\n")
	}
	return builder.String()
}
func chatResponseText(result map[string]any) string {
	choices, _ := result["choices"].([]any)
	if len(choices) == 0 {
		return ""
	}
	first, _ := choices[0].(map[string]any)
	message, _ := first["message"].(map[string]any)
	if content := message["content"]; content != nil {
		return fmt.Sprint(content)
	}
	return ""
}
