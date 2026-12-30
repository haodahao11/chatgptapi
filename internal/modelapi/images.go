package modelapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"chatgptapi/internal/admin"
	"chatgptapi/internal/chatgpt"
	"chatgptapi/internal/logging"
)

type imageResponseDeliveryError struct{ err error }

func (e imageResponseDeliveryError) Error() string { return e.err.Error() }
func (e imageResponseDeliveryError) Unwrap() error { return e.err }

type imageResponseDeliveryWriter struct{ http.ResponseWriter }

func (w imageResponseDeliveryWriter) Write(data []byte) (int, error) {
	written, err := w.ResponseWriter.Write(data)
	if err != nil {
		return written, imageResponseDeliveryError{err: err}
	}
	if written != len(data) {
		return written, imageResponseDeliveryError{err: io.ErrShortWrite}
	}
	return written, nil
}

func (h *Handler) serveImageGenerations(w http.ResponseWriter, r *http.Request) {
	h.handleImageRequest(w, r, false)
}
func (h *Handler) serveImageEdits(w http.ResponseWriter, r *http.Request) {
	h.handleImageRequest(w, r, true)
}
func (h *Handler) handleImageRequest(w http.ResponseWriter, r *http.Request, edit bool) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	identity, status, ok, authMessage := h.authenticate(r, "image")
	if !ok {
		if strings.TrimSpace(authMessage) == "" {
			authMessage = "image not allowed or unauthorized"
		}
		writeError(w, status, authMessage)
		return
	}
	contentType := r.Header.Get("Content-Type")
	mediaType, params, parseErr := mime.ParseMediaType(contentType)
	limit := int64(32 << 20)
	if edit {
		// 图片与 mask 各允许 100 MiB，另留 multipart 头尾开销。
		limit = 224 << 20
		if mediaType == "application/json" {
			limit = 2 << 20
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	var body []byte
	var input map[string]any
	var err error
	model := ""
	prompt := ""
	n := 1
	outputFormat := "png"
	quality := "auto"
	responseFormat := "b64_json"
	size := ""
	stream := false
	bodyFile := ""
	if edit && mediaType == "multipart/form-data" {
		if parseErr != nil || params["boundary"] == "" {
			writeImageProtocolError(w, invalidImageInputError("multipart 请求无效"))
			return
		}
		spool, spoolErr := os.CreateTemp("", "chatgpt2api-image-edit-*.multipart")
		if spoolErr != nil {
			writeError(w, http.StatusInternalServerError, "创建图片编辑临时文件失败")
			return
		}
		bodyFile = spool.Name()
		initialBodyFile := bodyFile
		defer func() {
			_ = os.Remove(bodyFile)
			if bodyFile != initialBodyFile {
				_ = os.Remove(initialBodyFile)
			}
		}()
		written, copyErr := io.Copy(spool, io.LimitReader(r.Body, limit+1))
		closeErr := spool.Close()
		if copyErr != nil || closeErr != nil || written > limit {
			writeImageProtocolError(w, invalidImageInputError("请求体过大或读取失败"))
			return
		}
		spooledBody, openErr := os.Open(bodyFile)
		if openErr != nil {
			writeError(w, http.StatusInternalServerError, "读取图片编辑临时文件失败")
			return
		}
		reader := multipart.NewReader(spooledBody, params["boundary"])
		for {
			part, nextErr := reader.NextPart()
			if nextErr == io.EOF {
				break
			}
			if nextErr != nil {
				_ = spooledBody.Close()
				writeImageProtocolError(w, invalidImageInputError("multipart 请求无效"))
				return
			}
			if part.FileName() == "" {
				data, _ := io.ReadAll(io.LimitReader(part, 1<<20))
				value := strings.TrimSpace(string(data))
				switch part.FormName() {
				case "model":
					if value != "" {
						model = value
					}
				case "prompt":
					prompt = value
				case "n":
					parsed, parseErr := strconv.Atoi(value)
					if parseErr != nil || parsed < 1 {
						part.Close()
						_ = spooledBody.Close()
						writeImageProtocolError(w, invalidImageInputError("n must be an integer greater than or equal to 1"))
						return
					}
					n = parsed
				case "output_format":
					if value != "" {
						outputFormat = value
					}
				case "quality":
					quality = value
				case "response_format":
					if value != "" {
						responseFormat = value
					}
				case "size":
					if value != "" {
						size = value
					}
				case "stream":
					parsed, parseErr := parseFormBool(value)
					if parseErr != nil {
						part.Close()
						_ = spooledBody.Close()
						writeImageProtocolError(w, parseErr)
						return
					}
					stream = parsed
				}
			}
			part.Close()
		}
		if err := spooledBody.Close(); err != nil {
			writeError(w, http.StatusInternalServerError, "读取图片编辑临时文件失败")
			return
		}
		if err := validateMultipartImageEditFile(bodyFile, contentType); err != nil {
			writeImageProtocolError(w, err)
			return
		}
	} else {
		if edit && mediaType != "application/json" {
			writeImageProtocolError(w, invalidImageInputError("图片编辑请求必须使用 multipart/form-data 或 application/json"))
			return
		}
		input, err = decodeProtocolPayload(r.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if edit && errors.As(err, &maxBytesErr) {
				writeImageProtocolError(w, invalidImageInputError("JSON 图生图请求超过 2 MiB；不支持 Base64 图片，请改用 multipart/form-data 上传图片，或提供公开 HTTPS image_url"))
			} else {
				writeImageProtocolError(w, invalidImageInputError("请求内容不是有效 JSON"))
			}
			return
		}
		model = firstValue(input["model"], model)
		prompt = firstValue(input["prompt"], "")
		if rawCount, exists := input["n"]; exists && rawCount != nil {
			value, ok := rawCount.(float64)
			if !ok || value != float64(int(value)) || value < 1 {
				writeImageProtocolError(w, invalidImageInputError("n must be an integer greater than or equal to 1"))
				return
			}
			n = int(value)
		}
		outputFormat = firstValue(input["output_format"], "png")
		quality = firstValue(input["quality"], quality)
		responseFormat = firstValue(input["response_format"], "b64_json")
		size = firstValue(input["size"], "")
		if rawStream, exists := input["stream"]; exists && rawStream != nil {
			value, ok := rawStream.(bool)
			if !ok {
				writeImageProtocolError(w, invalidImageInputError("stream must be a boolean"))
				return
			}
			stream = value
		}
		if edit {
			if err := validateImageEditJSONPayload(input); err != nil {
				writeImageProtocolError(w, err)
				return
			}
			urls, err := imageEditHTTPSURLs(input)
			if err != nil {
				writeImageProtocolError(w, err)
				return
			}
			prompt = appendImageURLsToPrompt(prompt, urls)
			input["prompt"] = prompt
			delete(input, "image_url")
		}
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model, err = h.defaultAPIModel("image")
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取系统默认生图模型失败")
			return
		}
	}
	if !h.requireAPIModel(w, model, "image") {
		return
	}
	normalizedFormat, formatErr := h.normalizePublicImageOutputFormat(model, outputFormat, stream, edit)
	if formatErr != nil {
		writeImageProtocolError(w, invalidImageInputError(formatErr.Error()))
		return
	}
	outputFormat = normalizedFormat
	if n < 1 {
		writeImageProtocolError(w, invalidImageInputError("n must be an integer greater than or equal to 1"))
		return
	}
	if responseFormat != "b64_json" && responseFormat != "url" {
		writeImageProtocolError(w, invalidImageInputError("response_format 必须是 b64_json 或 url"))
		return
	}
	requestedN := n
	maxN := 4
	if h.store != nil {
		if configured, ok := h.store.PublicSettings()["image_max_n"].(float64); ok && configured >= 1 {
			maxN = int(configured)
		}
	}
	if n > maxN {
		n = maxN
	}
	// 请求数量保留在日志元数据中，实际调度统一使用系统上限规范化后的数量。
	effectiveN := n
	if edit && bodyFile != "" && n != requestedN {
		normalizedPath, normalizedType, rewriteErr := rewriteMultipartImageCount(bodyFile, contentType, n)
		if rewriteErr != nil {
			writeImageProtocolError(w, invalidImageInputError("multipart 请求无法规范化"))
			return
		}
		_ = os.Remove(bodyFile)
		bodyFile = normalizedPath
		contentType = normalizedType
	}
	if input != nil {
		input["model"] = model
		input["prompt"] = prompt
		input["n"] = n
		input["output_format"] = outputFormat
		input["response_format"] = responseFormat
		input["quality"] = quality
		input["stream"] = stream
		if strings.TrimSpace(size) != "" {
			input["size"] = size
		}
	}
	if strings.TrimSpace(prompt) == "" {
		writeImageProtocolError(w, invalidImageInputError("prompt is required"))
		return
	}
	if !h.checkRequestContent(w, prompt) {
		return
	}
	if !edit {
		if systemPrompt := h.globalSystemPrompt(); systemPrompt != "" {
			prompt = promptWithGlobalSystem(prompt, systemPrompt)
			input["prompt"] = prompt
		}
	}
	if input != nil {
		body, _ = json.Marshal(input)
	}
	requestMeta := map[string]any{
		"size": size, "quality": quality, "output_format": outputFormat,
		"response_format": responseFormat, "n": effectiveN, "stream": stream,
	}
	if !edit {
		requestMeta["quality"] = firstValue(input["quality"], "")
	}
	// 上游请求体已规范化，释放包含 Base64 图片内容的解码对象，避免与编码后的 body 同时长期驻留。
	input = nil
	callMeta := map[string]any{"request_meta": requestMeta, "image_requested_count": requestedN, "image_effective_count": effectiveN}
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
	path := "/images/generations"
	endpoint := "/v1/images/generations"
	if edit {
		path = "/images/edits"
		endpoint = "/v1/images/edits"
	}
	done := h.registerActive(endpoint, model, identity)
	defer done()
	done("request_normalized", "请求已解析", "已完成图片请求参数解析")
	start := time.Now()
	if stream {
		done("upstream_streaming", "连接上游", "正在转发图片流式响应")
		if effectiveN > 1 {
			h.streamImageRequestByUnit(w, r, identity, path, endpoint, body, bodyFile, contentType, model, prompt, outputFormat, responseFormat, size, requestMeta, callMeta, quotaReservation, &quotaSettled, start)
			return
		}
		var replayBody func() (io.ReadCloser, error)
		if bodyFile != "" {
			replayBody = func() (io.ReadCloser, error) { return os.Open(bodyFile) }
		}
		_, quotaSettled = h.streamForward(w, r, identity, path, body, contentType, "image", model, prompt, quotaReservation, done, &imageStreamOptions{
			outputFormat:   outputFormat,
			responseFormat: responseFormat,
			size:           size,
			requestMeta:    requestMeta,
		}, replayBody)
		return
	}
	var response upstreamResponse
	var target upstreamTarget
	var attempts []map[string]any
	var targetReservations []imageForwardTargetResult
	done("upstream_request", "请求上游", "正在等待图片上游响应")
	if n > 1 {
		response, target, targetReservations, attempts, err = h.forwardImageRequestByUnit(r.Context(), path, body, bodyFile, contentType, n)
	} else if bodyFile != "" {
		response, target, err, attempts = h.forwardImageEditFileTracked(r.Context(), path, bodyFile, contentType, 1, true)
	} else {
		response, target, err, attempts = h.forwardWithFailoverTracked(r.Context(), http.MethodPost, path, body, contentType, true, true)
	}
	applyImageAttemptMeta(callMeta, attempts)
	if err != nil {
		status, _, code, message := imageProtocolError(err)
		policyFailure := admin.IsContentPolicyViolation(code, message)
		if policyFailure {
			if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
				quotaSettled = true
				message = h.appendUserKeyPolicyNotice(identity, message)
			}
		}
		callMeta["error_code"] = code
		releaseImageForwardTargets(targetReservations)
		h.recordCallWithMeta(identity, target, endpoint, model, start, status, "failed", message, prompt, "", nil, callMeta)
		if policyFailure {
			writeImageProtocolErrorWithMessage(w, err, message)
		} else {
			writeImageProtocolError(w, err)
		}
		return
	}
	if target.Email != "" {
		done("account_selected", "已选择账号", "已选择上游账号", target.Email)
	}
	processed, images, resultImages, releaseImageResponseProcessing, processErr := h.processImageResponseBounded(r.Context(), &response, outputFormat, responseFormat, prompt, size, effectiveN, func(results []map[string]any) map[string]any {
		return imageUsagePayload(prompt, model, toInt(response.Meta["input_image_tokens"], 0), results, quality)
	})
	response.Body = nil
	response.Images = nil
	callMeta["result_images"] = resultImages
	callMeta["image_results"] = resultImages
	if processErr != nil {
		for key, value := range response.Meta {
			callMeta[key] = value
		}
		callMeta["image_succeeded_count"] = len(images)
		processStatus, _, processCode, processMessage := imageProtocolError(processErr)
		policyFailure := admin.IsContentPolicyViolation(processCode, processMessage)
		if policyFailure {
			if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, processMessage, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
				quotaSettled = true
				processMessage = h.appendUserKeyPolicyNotice(identity, processMessage)
			}
		}
		if len(targetReservations) == 0 {
			h.recordImageTargetResult(target, false, processStatus, processMessage, true)
		} else {
			releaseImageForwardTargets(targetReservations)
		}
		h.recordCallWithMeta(identity, target, endpoint, model, start, processStatus, "failed", processMessage, prompt, "", images, callMeta)
		if policyFailure {
			writeImageProtocolErrorWithMessage(w, processErr, processMessage)
		} else {
			writeImageProtocolError(w, processErr)
		}
		return
	}
	defer processed.Close()
	defer releaseImageResponseProcessing()
	if len(images) == 0 {
		message := "上游响应未返回图片结果"
		if len(targetReservations) == 0 {
			h.recordImageTargetResult(target, false, http.StatusBadGateway, message, true)
		} else {
			releaseImageForwardTargets(targetReservations)
		}
		h.recordCallWithMeta(identity, target, endpoint, model, start, http.StatusBadGateway, "failed", message, prompt, "", nil, callMeta)
		writeError(w, http.StatusBadGateway, message)
		return
	}
	for _, link := range images {
		if relative := strings.TrimPrefix(link, "/images/"); relative != link && relative != "" {
			h.autoPushGenBoxImage(relative)
		}
	}
	for key, value := range response.Meta {
		callMeta[key] = value
	}
	callMeta["image_succeeded_count"] = len(images)
	logOutcome := "success"
	if len(images) == 0 {
		logOutcome = "failed"
	} else if len(images) < effectiveN {
		logOutcome = "partial_success"
	}
	publicLogError := ""
	if logOutcome == "failed" {
		publicLogError = "未生成图片"
	}
	if err := writeCompleteImageResponse(imageResponseDeliveryWriter{ResponseWriter: w}, response.Status, "application/json; charset=utf-8", processed); err != nil {
		releaseImageForwardTargets(targetReservations)
		var deliveryErr imageResponseDeliveryError
		if errors.As(err, &deliveryErr) {
			callMeta["error_code"] = "image_response_delivery_failed"
			callMeta["failure_scope"] = "delivery"
			callMeta["image_delivery_status"] = "failed"
			callMeta["image_result_status"] = "success"
			h.recordCallWithMeta(identity, target, endpoint, model, start, http.StatusBadGateway, "generated_but_delivery_failed", err.Error(), prompt, "", images, callMeta)
		} else {
			callMeta["error_code"] = "image_response_write_failed"
			h.recordCallWithMeta(identity, target, endpoint, model, start, http.StatusBadGateway, "failed", err.Error(), prompt, "", images, callMeta)
		}
		return
	}
	if len(targetReservations) > 0 {
		for _, item := range targetReservations {
			h.recordImageTargetResult(item.target, true, response.Status, "", true, item.units)
		}
	} else {
		h.recordImageTargetResult(target, true, response.Status, "", true, int64(len(images)))
	}
	quotaSettled = true
	h.recordCallWithMeta(identity, target, endpoint, model, start, response.Status, logOutcome, publicLogError, prompt, "", images, callMeta)
	if err := h.settleDeliveredQuotaWithPolicy(quotaReservation, int64(len(images)), false, "", ""); err != nil {
		logging.Errorf("图片响应已写出，但额度结算失败：%v", err)
	}
}

type imageForwardTargetResult struct {
	target upstreamTarget
	units  int64
}

func releaseImageForwardTargets(items []imageForwardTargetResult) {
	for _, item := range items {
		if item.target.imageQuotaReservation != nil {
			item.target.imageQuotaReservation.Release()
		}
	}
}

// forwardImageRequestByUnit 将 API 多图请求拆成单图调用，复用统一账号排序、额度预占和失败切换。
// 子请求成功后暂不结算账号额度，等最终响应成功写给客户端后统一结算。
func (h *Handler) forwardImageRequestByUnit(ctx context.Context, path string, body []byte, bodyFile, contentType string, count int) (upstreamResponse, upstreamTarget, []imageForwardTargetResult, []map[string]any, error) {
	var merged map[string]json.RawMessage
	var mergedItems []json.RawMessage
	var mergedChatGPTResults []chatgpt.ImageResult
	mergedChatGPTPrompt := ""
	var reserved []imageForwardTargetResult
	var lastTarget upstreamTarget
	var attempts []map[string]any
	var lastResponse upstreamResponse
	completed := 0
	attemptBudget := h.maxUpstreamAttempts(true, len(h.upstreamTargetsWithContext(ctx, true)))
	attemptsUsed := 0
	for completed < count {
		if attemptsUsed >= attemptBudget {
			break
		}
		remainingAttempts := attemptBudget - attemptsUsed
		partBody := body
		partFile := bodyFile
		partType := contentType
		if bodyFile == "" {
			var err error
			partBody, err = imageRequestBodyWithCount(body, 1)
			if err != nil {
				releaseImageForwardTargets(reserved)
				return upstreamResponse{}, lastTarget, nil, attempts, err
			}
		} else {
			var err error
			partFile, partType, err = rewriteMultipartImageCount(bodyFile, contentType, 1)
			if err != nil {
				releaseImageForwardTargets(reserved)
				return upstreamResponse{}, lastTarget, nil, attempts, err
			}
		}
		response, target, err, partAttempts := func() (upstreamResponse, upstreamTarget, error, []map[string]any) {
			if bodyFile != "" {
				return h.forwardImageEditFileTrackedLimit(ctx, path, partFile, partType, 1, true, remainingAttempts)
			}
			return h.forwardWithFailoverTrackedLimit(ctx, http.MethodPost, path, partBody, partType, true, true, remainingAttempts)
		}()
		if partFile != bodyFile {
			_ = os.Remove(partFile)
		}
		attempts = append(attempts, partAttempts...)
		attemptsUsed += len(partAttempts)
		if err != nil {
			if completed > 0 && (merged != nil || len(mergedChatGPTResults) > 0) {
				break
			}
			releaseImageForwardTargets(reserved)
			return response, target, nil, attempts, err
		}
		lastResponse = response
		if response.Images != nil {
			if len(response.Images) == 0 {
				h.releaseImageTargetQuota(target)
				if completed == 0 {
					return response, target, nil, attempts, fmt.Errorf("上游响应未返回图片结果")
				}
				break
			}
			for index := 1; index < len(response.Images); index++ {
				response.Images[index].Data = nil
			}
			item := response.Images[0]
			if merged == nil && len(mergedItems) == 0 {
				mergedChatGPTResults = append(mergedChatGPTResults, item)
				if mergedChatGPTPrompt == "" {
					mergedChatGPTPrompt = response.ImagePrompt
				}
				lastTarget = target
				reserved = append(reserved, imageForwardTargetResult{target: target, units: 1})
				completed++
				continue
			}
			if merged == nil {
				created, _ := json.Marshal(time.Now().Unix())
				merged = map[string]json.RawMessage{"created": created}
				for index := range mergedChatGPTResults {
					mergedItems = append(mergedItems, chatGPTImageResultJSON(mergedChatGPTResults[index], mergedChatGPTPrompt))
					mergedChatGPTResults[index].Data = nil
				}
				mergedChatGPTResults = nil
			}
			mergedItems = append(mergedItems, chatGPTImageResultJSON(item, response.ImagePrompt))
			item.Data = nil
			response.Images[0].Data = nil
			lastResponse.Images = nil
			lastTarget = target
			reserved = append(reserved, imageForwardTargetResult{target: target, units: 1})
			completed++
			continue
		}
		if len(mergedChatGPTResults) > 0 {
			created, _ := json.Marshal(time.Now().Unix())
			merged = map[string]json.RawMessage{"created": created}
			for index := range mergedChatGPTResults {
				mergedItems = append(mergedItems, chatGPTImageResultJSON(mergedChatGPTResults[index], mergedChatGPTPrompt))
				mergedChatGPTResults[index].Data = nil
			}
			mergedChatGPTResults = nil
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(response.Body, &payload); err != nil {
			h.releaseImageTargetQuota(target)
			if completed > 0 && merged != nil {
				break
			}
			releaseImageForwardTargets(reserved)
			return response, target, nil, attempts, err
		}
		if merged == nil {
			merged = payload
		}
		var items []json.RawMessage
		if err := json.Unmarshal(payload["data"], &items); err != nil {
			h.releaseImageTargetQuota(target)
			if completed > 0 && merged != nil {
				break
			}
			releaseImageForwardTargets(reserved)
			return response, target, nil, attempts, err
		}
		if len(items) == 0 {
			h.releaseImageTargetQuota(target)
			if completed == 0 {
				return response, target, nil, attempts, fmt.Errorf("上游响应未返回图片结果")
			}
			break
		}
		if len(items) > 1 {
			items = items[:1]
		}
		lastTarget = target
		reserved = append(reserved, imageForwardTargetResult{target: target, units: int64(len(items))})
		mergedItems = append(mergedItems, items...)
		completed += len(items)
	}
	if len(mergedChatGPTResults) > 0 && merged == nil && len(mergedItems) == 0 {
		lastResponse.Images = mergedChatGPTResults
		lastResponse.ImagePrompt = mergedChatGPTPrompt
		return lastResponse, lastTarget, reserved, attempts, nil
	}
	if merged == nil || len(mergedItems) == 0 {
		releaseImageForwardTargets(reserved)
		return lastResponse, lastTarget, nil, attempts, fmt.Errorf("上游响应未返回图片结果")
	}
	delete(merged, "data")
	var encoded bytes.Buffer
	encoded.WriteByte('{')
	firstField := true
	for key, value := range merged {
		if key != "data" {
			writeRawJSONField(&encoded, &firstField, key, value)
		}
	}
	writeRawJSONFieldStart(&encoded, &firstField, "data")
	encoded.WriteByte('[')
	for index := range mergedItems {
		if index > 0 {
			encoded.WriteByte(',')
		}
		encoded.Write(mergedItems[index])
		mergedItems[index] = nil
	}
	encoded.WriteString(`]}`)
	lastResponse.Body = encoded.Bytes()
	return lastResponse, lastTarget, reserved, attempts, nil
}

func chatGPTImageResultJSON(result chatgpt.ImageResult, prompt string) json.RawMessage {
	var encoded bytes.Buffer
	encoded.WriteString(`{"b64_json":"`)
	encoder := base64.NewEncoder(base64.StdEncoding, &encoded)
	_, _ = encoder.Write(result.Data)
	_ = encoder.Close()
	encoded.WriteString(`","revised_prompt":`)
	promptJSON, _ := json.Marshal(prompt)
	encoded.Write(promptJSON)
	encoded.WriteByte('}')
	return encoded.Bytes()
}

func (h *Handler) streamImageRequestByUnit(w http.ResponseWriter, r *http.Request, identity requestIdentity, path, endpoint string, body []byte, bodyFile, contentType, model, prompt, outputFormat, responseFormat, size string, requestMeta, callMeta map[string]any, quotaReservation *admin.QuotaReservation, quotaSettled *bool, start time.Time) {
	response, target, targetReservations, attempts, err := h.forwardImageRequestByUnit(r.Context(), path, body, bodyFile, contentType, toInt(requestMeta["n"], 1))
	applyImageAttemptMeta(callMeta, attempts)
	if err != nil {
		status, _, code, message := imageProtocolError(err)
		policyFailure := admin.IsContentPolicyViolation(code, message)
		if policyFailure {
			if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
				*quotaSettled = true
				message = h.appendUserKeyPolicyNotice(identity, message)
			}
		}
		releaseImageForwardTargets(targetReservations)
		callMeta["error_code"] = code
		outcome := "failed"
		if policyFailure {
			outcome = "text_review"
		}
		h.recordCallWithMeta(identity, target, endpoint, model, start, status, outcome, message, prompt, "", nil, callMeta)
		if policyFailure {
			writeImageProtocolErrorWithMessage(w, err, message)
		} else {
			writeImageProtocolError(w, err)
		}
		return
	}
	processed, images, resultImages, releaseImageResponseProcessing, processErr := h.processImageResponseBounded(r.Context(), &response, outputFormat, responseFormat, prompt, size, toInt(requestMeta["n"], 1), nil)
	response.Body = nil
	response.Images = nil
	callMeta["result_images"] = resultImages
	callMeta["image_results"] = resultImages
	callMeta["image_succeeded_count"] = len(images)
	if processErr != nil {
		releaseImageForwardTargets(targetReservations)
		status, _, code, message := imageProtocolError(processErr)
		policyFailure := admin.IsContentPolicyViolation(code, message)
		if policyFailure {
			if settleErr := h.settleQuotaWithPolicy(quotaReservation, 0, true, message, fmt.Sprint(time.Now().UnixNano())); settleErr == nil {
				*quotaSettled = true
				message = h.appendUserKeyPolicyNotice(identity, message)
			}
		}
		callMeta["error_code"] = code
		outcome := "failed"
		if policyFailure {
			outcome = "text_review"
		}
		h.recordCallWithMeta(identity, target, endpoint, model, start, status, outcome, message, prompt, "", images, callMeta)
		if policyFailure {
			writeImageProtocolErrorWithMessage(w, processErr, message)
		} else {
			writeImageProtocolError(w, processErr)
		}
		return
	}
	defer processed.Close()
	defer releaseImageResponseProcessing()
	if len(images) == 0 {
		releaseImageForwardTargets(targetReservations)
		message := "上游响应未返回图片结果"
		callMeta["error_code"] = "no_image_generated"
		h.recordCallWithMeta(identity, target, endpoint, model, start, http.StatusBadGateway, "failed", message, prompt, "", nil, callMeta)
		writeError(w, http.StatusBadGateway, message)
		return
	}
	quality := firstValue(requestMeta["quality"], "auto")
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	itemIndex := 0
	streamErr := forEachImageResponseItem(processed, func(rawItem json.RawMessage) error {
		result := map[string]any{}
		if itemIndex < len(resultImages) {
			result = resultImages[itemIndex]
		}
		itemIndex++
		usage := imageUsagePayload(prompt, model, 0, []map[string]any{result}, quality)
		encoded, encodeErr := completedImageStreamPayloadRaw(rawItem, result, usage, images)
		if encodeErr != nil {
			return encodeErr
		}
		if _, err := fmt.Fprintf(imageResponseDeliveryWriter{ResponseWriter: w}, "event: image_generation.completed\ndata: %s\n\n", encoded); err != nil {
			return err
		}
		return nil
	})
	if streamErr != nil {
		releaseImageForwardTargets(targetReservations)
		var deliveryErr imageResponseDeliveryError
		if errors.As(streamErr, &deliveryErr) {
			callMeta["error_code"] = "image_response_delivery_failed"
			callMeta["failure_scope"] = "delivery"
			callMeta["image_delivery_status"] = "failed"
			callMeta["image_result_status"] = "success"
			h.recordCallWithMeta(identity, target, endpoint, model, start, http.StatusBadGateway, "generated_but_delivery_failed", streamErr.Error(), prompt, "", images, callMeta)
		} else {
			h.recordCallWithMeta(identity, target, endpoint, model, start, http.StatusBadGateway, "failed", streamErr.Error(), prompt, "", images, callMeta)
		}
		return
	}
	if _, err := fmt.Fprint(imageResponseDeliveryWriter{ResponseWriter: w}, "data: [DONE]\n\n"); err != nil {
		releaseImageForwardTargets(targetReservations)
		callMeta["error_code"] = "image_response_delivery_failed"
		callMeta["failure_scope"] = "delivery"
		callMeta["image_delivery_status"] = "failed"
		callMeta["image_result_status"] = "success"
		h.recordCallWithMeta(identity, target, endpoint, model, start, http.StatusBadGateway, "generated_but_delivery_failed", err.Error(), prompt, "", images, callMeta)
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
	for _, item := range targetReservations {
		h.recordImageTargetResult(item.target, true, response.Status, "", true, item.units)
	}
	*quotaSettled = true
	if err := h.settleDeliveredQuotaWithPolicy(quotaReservation, int64(len(images)), false, "", ""); err != nil {
		logging.Errorf("图片流式响应已写出，但额度结算失败：%v", err)
	}
	for key, value := range response.Meta {
		callMeta[key] = value
	}
	h.recordCallWithMeta(identity, target, endpoint, model, start, http.StatusOK, "success", "", prompt, "", images, callMeta)
}

func imageRequestBodyWithCount(body []byte, count int) ([]byte, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	payload["n"] = count
	return json.Marshal(payload)
}

func applyImageAttemptMeta(meta map[string]any, attempts []map[string]any) {
	if meta == nil || len(attempts) == 0 {
		return
	}
	switches := 0
	for _, attempt := range attempts {
		if switched, ok := attempt["switched_account"].(bool); ok && switched {
			switches++
		}
	}
	meta["attempts"] = attempts
	meta["attempt_count"] = len(attempts)
	meta["switch_count"] = switches
}
func rewriteMultipartImageCount(sourcePath, contentType string, count int) (string, string, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return "", "", fmt.Errorf("multipart 请求无效")
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return "", "", err
	}
	defer source.Close()
	temporary, err := os.CreateTemp(filepath.Dir(sourcePath), "edit-normalized-*.multipart")
	if err != nil {
		return "", "", err
	}
	temporaryPath := temporary.Name()
	removeTemporary := true
	defer func() {
		_ = temporary.Close()
		if removeTemporary {
			_ = os.Remove(temporaryPath)
		}
	}()
	reader := multipart.NewReader(source, params["boundary"])
	writer := multipart.NewWriter(temporary)
	updated := false
	for {
		part, nextErr := reader.NextRawPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return "", "", nextErr
		}
		output, createErr := writer.CreatePart(part.Header)
		if createErr != nil {
			_ = part.Close()
			return "", "", createErr
		}
		if part.FormName() == "n" && part.FileName() == "" {
			if _, err := fmt.Fprint(output, count); err != nil {
				_ = part.Close()
				return "", "", err
			}
			updated = true
		} else if _, err := io.Copy(output, part); err != nil {
			_ = part.Close()
			return "", "", err
		}
		if err := part.Close(); err != nil {
			return "", "", err
		}
	}
	if !updated {
		return "", "", fmt.Errorf("图片数量字段不存在")
	}
	if err := writer.Close(); err != nil {
		return "", "", err
	}
	if err := temporary.Close(); err != nil {
		return "", "", err
	}
	removeTemporary = false
	return temporaryPath, writer.FormDataContentType(), nil
}

func firstValue(value any, fallback string) string {
	if value == nil {
		return fallback
	}
	text := strings.TrimSpace(fmt.Sprint(value))
	if text == "" || text == "<nil>" {
		return fallback
	}
	return text
}

func (h *Handler) processImageResponse(raw []byte, outputFormat, responseFormat, prompt, size string) ([]byte, []string, error) {
	encoded, urls, _, err := h.processImageResponseWithResults(raw, outputFormat, responseFormat, prompt, size)
	if err != nil {
		if encoded != nil {
			_ = encoded.Close()
		}
		return nil, urls, err
	}
	if encoded == nil {
		return nil, urls, err
	}
	defer encoded.Close()
	data, err := encoded.Bytes()
	return data, urls, err
}

func (h *Handler) processUpstreamImageResponse(response *upstreamResponse, outputFormat, responseFormat, prompt, size string, requestedCount int, usageBuilder func([]map[string]any) map[string]any) (*imageResponsePayload, []string, []map[string]any, error) {
	if response == nil || response.Images == nil {
		if response == nil {
			return nil, nil, nil, errors.New("图片上游响应为空")
		}
		return h.processImageResponseWithUsage(response.Body, outputFormat, responseFormat, prompt, size, usageBuilder, requestedCount)
	}
	return h.processChatGPTImageResults(response.Images, firstValue(response.ImagePrompt, prompt), responseFormat, size, requestedCount, usageBuilder)
}

type spooledImageResult struct {
	path string
	mime string
	url  string
}

// processImageResponseBounded 把等待中的上游图片数据暂存到磁盘，再进入共享解析队列。
func (h *Handler) processImageResponseBounded(ctx context.Context, response *upstreamResponse, outputFormat, responseFormat, prompt, size string, requestedCount int, usageBuilder func([]map[string]any) map[string]any) (*imageResponsePayload, []string, []map[string]any, func(), error) {
	if response == nil {
		return nil, nil, nil, nil, errors.New("图片上游响应为空")
	}
	cleanupPaths := []string{}
	defer func() {
		for _, path := range cleanupPaths {
			_ = os.Remove(path)
		}
	}()
	writeTemp := func(data []byte) (string, error) {
		file, err := os.CreateTemp("", "chatgptapi-image-response-*.tmp")
		if err != nil {
			return "", err
		}
		path := file.Name()
		cleanupPaths = append(cleanupPaths, path)
		if _, err := file.Write(data); err != nil {
			_ = file.Close()
			return "", err
		}
		if err := file.Close(); err != nil {
			return "", err
		}
		return path, nil
	}
	bodyPath := ""
	if len(response.Body) > 0 {
		path, err := writeTemp(response.Body)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		bodyPath = path
		response.Body = nil
	}
	spooledImages := make([]spooledImageResult, len(response.Images))
	for index := range response.Images {
		image := &response.Images[index]
		if len(image.Data) == 0 {
			continue
		}
		path, err := writeTemp(image.Data)
		if err != nil {
			response.Images = nil
			return nil, nil, nil, nil, err
		}
		spooledImages[index] = spooledImageResult{path: path, mime: image.Mime, url: image.URL}
		image.Data = nil
	}
	response.Images = nil
	release, err := h.store.AcquireImageResponseProcessingSlot(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if ctx.Err() != nil {
		release()
		return nil, nil, nil, nil, ctx.Err()
	}
	if bodyPath != "" {
		response.Body, err = os.ReadFile(bodyPath)
		if err != nil {
			release()
			return nil, nil, nil, nil, err
		}
	}
	if len(spooledImages) > 0 {
		response.Images = make([]chatgpt.ImageResult, len(spooledImages))
		for index, item := range spooledImages {
			response.Images[index].Mime = item.mime
			response.Images[index].URL = item.url
			if item.path != "" {
				response.Images[index].Data, err = os.ReadFile(item.path)
				if err != nil {
					response.Images = nil
					release()
					return nil, nil, nil, nil, err
				}
			}
		}
	}
	processed, images, results, processErr := h.processUpstreamImageResponse(response, outputFormat, responseFormat, prompt, size, requestedCount, usageBuilder)
	if processErr != nil {
		release()
		return nil, images, results, nil, processErr
	}
	return processed, images, results, release, nil
}

func (h *Handler) processChatGPTImageResults(results []chatgpt.ImageResult, prompt, responseFormat, size string, requestedCount int, usageBuilder func([]map[string]any) map[string]any) (*imageResponsePayload, []string, []map[string]any, error) {
	defer func() {
		for index := range results {
			results[index].Data = nil
		}
	}()
	resultCount := len(results)
	if requestedCount > 0 && resultCount > requestedCount {
		resultCount = requestedCount
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()

	encoded := &imageResponsePayload{}
	encoded.WriteString(`{"created":`)
	encoded.WriteString(strconv.FormatInt(time.Now().Unix(), 10))
	encoded.WriteString(`,"data":[`)
	imageURLs := make([]string, 0, resultCount)
	resultImages := make([]map[string]any, 0, resultCount)
	itemCount := 0
	for index := 0; index < resultCount; index++ {
		result := &results[index]
		imageData := result.Data
		if len(imageData) == 0 {
			continue
		}
		revisedPrompt := prompt
		link := ""
		if store != nil {
			originalData := imageData
			imageData = store.MaybeUpscaleImage(originalData, size)
			extension := admin.ImageExtensionFromBytes(imageData)
			metadata := map[string]any{"prompt": prompt, "revised_prompt": revisedPrompt}
			saved, err := store.SaveImageBytes(imageData, extension, metadata)
			if err != nil {
				_ = encoded.Close()
				return nil, imageURLs, resultImages, fmt.Errorf("图片存储失败：%w", err)
			}
			link = store.ImageAssetURL(saved)
			imageURLs = append(imageURLs, link)
			resultImages = append(resultImages, map[string]any{
				"url": link, "path": firstValue(saved["path"], ""), "revised_prompt": revisedPrompt,
				"width": saved["width"], "height": saved["height"],
			})
		}
		if itemCount > 0 {
			encoded.WriteByte(',')
		}
		encoded.WriteByte('{')
		if store != nil && responseFormat != "b64_json" {
			urlJSON, _ := json.Marshal(link)
			encoded.WriteString(`"url":`)
			encoded.Write(urlJSON)
		} else {
			encoded.WriteString(`"b64_json":"`)
			base64Encoder := base64.NewEncoder(base64.StdEncoding, encoded)
			if _, err := base64Encoder.Write(imageData); err != nil {
				_ = encoded.Close()
				return nil, imageURLs, resultImages, err
			}
			if err := base64Encoder.Close(); err != nil {
				_ = encoded.Close()
				return nil, imageURLs, resultImages, err
			}
			encoded.WriteByte('"')
		}
		promptJSON, _ := json.Marshal(revisedPrompt)
		encoded.WriteString(`,"revised_prompt":`)
		encoded.Write(promptJSON)
		encoded.WriteByte('}')
		itemCount++
		result.Data = nil
		imageData = nil
	}
	encoded.WriteByte(']')
	if usageBuilder != nil {
		usageJSON, err := json.Marshal(usageBuilder(resultImages))
		if err != nil {
			_ = encoded.Close()
			return nil, imageURLs, resultImages, err
		}
		encoded.WriteString(`,"usage":`)
		encoded.Write(usageJSON)
	}
	encoded.WriteByte('}')
	if err := encoded.Err(); err != nil {
		_ = encoded.Close()
		return nil, imageURLs, resultImages, err
	}
	return encoded, imageURLs, resultImages, nil
}

func (h *Handler) processImageResponseWithResults(raw []byte, outputFormat, responseFormat, prompt, size string, requestedCounts ...int) (*imageResponsePayload, []string, []map[string]any, error) {
	return h.processImageResponseWithUsage(raw, outputFormat, responseFormat, prompt, size, nil, requestedCounts...)
}

func forEachImageResponseItem(payload *imageResponsePayload, visit func(json.RawMessage) error) error {
	reader, err := payload.Reader()
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(reader)
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return errors.New("图片响应 JSON 对象无效")
	}
	foundData := false
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok {
			return errors.New("图片响应字段名无效")
		}
		if key != "data" {
			var ignored json.RawMessage
			if err := decoder.Decode(&ignored); err != nil {
				return err
			}
			continue
		}
		foundData = true
		arrayToken, err := decoder.Token()
		if err != nil || arrayToken != json.Delim('[') {
			return errors.New("图片响应 data 字段无效")
		}
		for decoder.More() {
			var item json.RawMessage
			if err := decoder.Decode(&item); err != nil {
				return err
			}
			if err := visit(item); err != nil {
				return err
			}
		}
		if _, err := decoder.Token(); err != nil {
			return err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	if !foundData {
		return errors.New("图片响应缺少 data 字段")
	}
	return nil
}

func (h *Handler) processImageResponseWithUsage(raw []byte, outputFormat, responseFormat, prompt, size string, usageBuilder func([]map[string]any) map[string]any, requestedCounts ...int) (*imageResponsePayload, []string, []map[string]any, error) {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil {
		result, copyErr := imageResponsePayloadFromBytes(raw)
		return result, nil, nil, copyErr
	}
	dataRaw := bytes.TrimSpace(payload["data"])
	if len(dataRaw) == 0 || dataRaw[0] != '[' {
		result, copyErr := imageResponsePayloadFromBytes(raw)
		return result, nil, nil, copyErr
	}
	var items []json.RawMessage
	if err := json.Unmarshal(dataRaw, &items); err != nil {
		result, copyErr := imageResponsePayloadFromBytes(raw)
		return result, nil, nil, copyErr
	}
	if len(requestedCounts) > 0 && requestedCounts[0] > 0 && len(items) > requestedCounts[0] {
		items = items[:requestedCounts[0]]
	}
	imageURLs := make([]string, 0, len(items))
	resultImages := make([]map[string]any, 0, len(items))
	encoded := &imageResponsePayload{}
	encoded.WriteByte('{')
	firstField := true
	for key, value := range payload {
		if key == "data" || (usageBuilder != nil && key == "usage") {
			continue
		}
		writeRawJSONField(encoded, &firstField, key, value)
	}
	writeRawJSONFieldStart(encoded, &firstField, "data")
	encoded.WriteByte('[')
	for index, itemRaw := range items {
		if index > 0 {
			encoded.WriteByte(',')
		}
		if store == nil {
			encoded.Write(itemRaw)
			continue
		}
		var item map[string]json.RawMessage
		if err := json.Unmarshal(itemRaw, &item); err != nil || item == nil {
			encoded.Write(itemRaw)
			continue
		}
		originalEncoded := item["b64_json"]
		bytesData, hasBase64 := decodeImageBase64JSON(originalEncoded)
		if len(bytesData) == 0 {
			if link := rawJSONString(item["url"]); link != "" {
				if downloaded, err := downloadImage(store, link); err == nil {
					bytesData = downloaded
				}
			}
		}
		replacementBase64 := []byte(nil)
		if len(bytesData) > 0 {
			originalData := bytesData
			bytesData = store.MaybeUpscaleImage(originalData, size)
			upscaled := len(bytesData) > 0 && len(originalData) > 0 && &bytesData[0] != &originalData[0]
			saved, err := store.SaveImageBytes(bytesData, admin.ImageExtensionFromBytes(bytesData), map[string]any{
				"prompt": prompt, "model": rawJSONString(item["model"]), "revised_prompt": rawJSONString(item["revised_prompt"]),
			})
			if err != nil {
				_ = encoded.Close()
				return nil, imageURLs, resultImages, fmt.Errorf("图片存储失败：%w", err)
			}
			link := store.ImageAssetURL(saved)
			imageURLs = append(imageURLs, link)
			resultImages = append(resultImages, map[string]any{
				"url": link, "path": firstValue(saved["path"], ""), "revised_prompt": rawJSONString(item["revised_prompt"]),
				"width": saved["width"], "height": saved["height"],
			})
			if responseFormat == "b64_json" {
				delete(item, "url")
				delete(item, "path")
				if upscaled || !hasBase64 {
					replacementBase64 = bytesData
					item["b64_json"] = json.RawMessage(`""`)
				}
			} else {
				linkJSON, _ := json.Marshal(link)
				item["url"] = linkJSON
				delete(item, "b64_json")
				delete(item, "path")
			}
		}
		writeRawJSONItem(encoded, item, replacementBase64)
		bytesData = nil
	}
	encoded.WriteByte(']')
	if usageBuilder != nil {
		usageJSON, err := json.Marshal(usageBuilder(resultImages))
		if err != nil {
			_ = encoded.Close()
			return nil, imageURLs, resultImages, err
		}
		writeRawJSONField(encoded, &firstField, "usage", usageJSON)
	}
	encoded.WriteByte('}')
	if err := encoded.Err(); err != nil {
		_ = encoded.Close()
		return nil, imageURLs, resultImages, err
	}
	return encoded, imageURLs, resultImages, nil
}

func writeRawJSONFieldStart(encoded imageJSONWriter, firstField *bool, key string) {
	if !*firstField {
		encoded.WriteByte(',')
	}
	*firstField = false
	keyJSON, _ := json.Marshal(key)
	encoded.Write(keyJSON)
	encoded.WriteByte(':')
}

func writeRawJSONField(encoded imageJSONWriter, firstField *bool, key string, value []byte) {
	writeRawJSONFieldStart(encoded, firstField, key)
	encoded.Write(value)
}

func writeRawJSONItem(encoded imageJSONWriter, item map[string]json.RawMessage, replacementBase64 []byte) {
	encoded.WriteByte('{')
	firstField := true
	wroteBase64 := false
	for key, value := range item {
		writeRawJSONFieldStart(encoded, &firstField, key)
		if key == "b64_json" && replacementBase64 != nil {
			encoded.WriteString(`"`)
			encoder := base64.NewEncoder(base64.StdEncoding, encoded)
			_, _ = encoder.Write(replacementBase64)
			_ = encoder.Close()
			encoded.WriteByte('"')
			wroteBase64 = true
		} else {
			encoded.Write(value)
			if key == "b64_json" {
				wroteBase64 = true
			}
		}
	}
	if replacementBase64 != nil && !wroteBase64 {
		writeRawJSONFieldStart(encoded, &firstField, "b64_json")
		encoded.WriteByte('"')
		encoder := base64.NewEncoder(base64.StdEncoding, encoded)
		_, _ = encoder.Write(replacementBase64)
		_ = encoder.Close()
		encoded.WriteByte('"')
	}
	encoded.WriteByte('}')
}

func rawJSONString(raw json.RawMessage) string {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func decodeImageBase64JSON(raw json.RawMessage) ([]byte, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, false
	}
	encoded := raw[1 : len(raw)-1]
	if bytes.IndexByte(encoded, '\\') >= 0 {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return nil, false
		}
		decoded, err := base64.StdEncoding.DecodeString(value)
		return decoded, err == nil && len(decoded) > 0
	}
	decoded := make([]byte, base64.StdEncoding.DecodedLen(len(encoded)))
	length, err := base64.StdEncoding.Decode(decoded, encoded)
	if err != nil {
		return nil, false
	}
	return decoded[:length], length > 0
}
func (h *Handler) normalizePublicImageOutputFormat(model, outputFormat string, stream, edit bool) (string, error) {
	format := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(outputFormat), "."))
	if format == "jpg" {
		format = "jpeg"
	}
	switch format {
	case "", "png", "jpeg", "webp":
		if format == "" {
			return "png", nil
		}
		return format, nil
	case "gif", "svg":
		if stream {
			return "", fmt.Errorf("%s 输出不支持 stream=true", strings.ToUpper(format))
		}
		if edit && format == "svg" {
			return "", errors.New("SVG 输出不支持图生图")
		}
		configured := false
		if h.store != nil {
			switch values := h.store.PublicSettings()["gif_models"].(type) {
			case []string:
				for _, value := range values {
					if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(model)) {
						configured = true
					}
				}
			case []any:
				for _, raw := range values {
					if strings.EqualFold(fmt.Sprint(raw), strings.TrimSpace(model)) {
						configured = true
					}
				}
			}
		}
		if !configured {
			return "", fmt.Errorf("模型 %s 未开启 %s 输出", model, strings.ToUpper(format))
		}
		return format, nil
	default:
		return "", fmt.Errorf("不支持的输出格式：%s", outputFormat)
	}
}
func normalizeImageExtension(value string) string {
	value = strings.ToLower(strings.TrimPrefix(value, "."))
	if value == "jpg" {
		return "jpeg"
	}
	switch value {
	case "png", "jpeg", "webp", "gif", "svg":
		return value
	}
	return "png"
}
func downloadImage(store *admin.Store, address string) ([]byte, error) {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("图片地址无效")
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	if store != nil {
		client = store.HTTPClientDefault(30*time.Second, true)
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		return nil
	}
	response, err := client.Get(parsed.String())
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("下载图片失败：HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 32<<20+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 32<<20 {
		return nil, fmt.Errorf("图片响应超过 32MB 限制")
	}
	return data, nil
}

func looksLikeImagePolicyFailure(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "policy") || strings.Contains(lower, "moderation") || strings.Contains(lower, "content") || strings.Contains(lower, "违规")
}

// autoPushGenBoxImage 按设置异步把新生成的图片推送到 GenBox。
func (h *Handler) autoPushGenBoxImage(path string) {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil || strings.TrimSpace(path) == "" {
		return
	}
	effective := store.PublicSettings()
	settings, _ := effective["genbox_push"].(map[string]any)
	if settings == nil || settings["enabled"] != true || settings["auto_push_after_studio"] != true {
		return
	}
	if textValue(settings["base_url"]) == "" || textValue(settings["source_id"]) == "" || textValue(settings["push_key"]) == "" {
		return
	}
	// 推送由 Store 级有界后台队列执行，失败不影响主流程。
	store.EnqueueGenBoxAutoPush(path)
}
