package modelapi

import (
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

	"chatgpt2api-go-prototype/internal/admin"
	"chatgpt2api-go-prototype/internal/logging"
)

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
	limit := int64(32 << 20)
	if edit {
		// 图片与 mask 各允许 100 MiB，另留 multipart 头尾开销。
		limit = 224 << 20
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
	contentType := r.Header.Get("Content-Type")
	bodyFile := ""
	mediaType, params, parseErr := mime.ParseMediaType(contentType)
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
			writeImageProtocolError(w, invalidImageInputError("请求内容不是有效 JSON"))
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
		"response_format": responseFormat, "n": requestedN, "stream": stream,
	}
	if !edit {
		requestMeta["quality"] = firstValue(input["quality"], "")
	}
	// 上游请求体已规范化，释放包含 Base64 图片内容的解码对象，避免与编码后的 body 同时长期驻留。
	input = nil
	callMeta := map[string]any{"request_meta": requestMeta, "image_requested_count": requestedN}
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
	processed, images, resultImages, processErr := h.processImageResponseWithResults(response.Body, outputFormat, responseFormat, prompt, size)
	response.Body = nil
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
	var processedPayload map[string]any
	if json.Unmarshal(processed, &processedPayload) == nil && processedPayload != nil {
		processedPayload["usage"] = imageUsagePayload(prompt, model, toInt(response.Meta["input_image_tokens"], 0), resultImages, quality)
		if encoded, marshalErr := json.Marshal(processedPayload); marshalErr == nil {
			processed = encoded
		}
	}
	for key, value := range response.Meta {
		callMeta[key] = value
	}
	callMeta["image_succeeded_count"] = len(images)
	logOutcome := "success"
	if len(images) == 0 {
		logOutcome = "failed"
	} else if len(images) < requestedN {
		logOutcome = "partial_success"
	}
	publicLogError := ""
	if logOutcome == "failed" {
		publicLogError = "未生成图片"
	}
	if err := writeCompleteResponse(w, response.Status, "application/json; charset=utf-8", processed); err != nil {
		releaseImageForwardTargets(targetReservations)
		h.recordCallWithMeta(identity, target, endpoint, model, start, http.StatusBadGateway, "failed", err.Error(), prompt, "", images, callMeta)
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
	var merged map[string]any
	var mergedItems []any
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
			if completed > 0 && merged != nil {
				break
			}
			releaseImageForwardTargets(reserved)
			return response, target, nil, attempts, err
		}
		lastResponse = response
		var payload map[string]any
		if err := json.Unmarshal(response.Body, &payload); err != nil {
			if completed > 0 && merged != nil {
				break
			}
			releaseImageForwardTargets(reserved)
			return response, target, nil, attempts, err
		}
		if merged == nil {
			merged = payload
		}
		items, _ := payload["data"].([]any)
		if len(items) == 0 {
			h.releaseImageTargetQuota(target)
			if completed == 0 {
				return response, target, nil, attempts, fmt.Errorf("上游响应未返回图片结果")
			}
			break
		}
		lastTarget = target
		reserved = append(reserved, imageForwardTargetResult{target: target, units: int64(len(items))})
		mergedItems = append(mergedItems, items...)
		completed += len(items)
	}
	if merged == nil || len(mergedItems) == 0 {
		releaseImageForwardTargets(reserved)
		return lastResponse, lastTarget, nil, attempts, fmt.Errorf("上游响应未返回图片结果")
	}
	merged["data"] = mergedItems
	encoded, err := json.Marshal(merged)
	if err != nil {
		releaseImageForwardTargets(reserved)
		return lastResponse, lastTarget, nil, attempts, err
	}
	lastResponse.Body = encoded
	return lastResponse, lastTarget, reserved, attempts, nil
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
	return encoded, urls, err
}

func (h *Handler) processImageResponseWithResults(raw []byte, outputFormat, responseFormat, prompt, size string) ([]byte, []string, []map[string]any, error) {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return raw, nil, nil, nil
	}
	items, ok := payload["data"].([]any)
	if !ok {
		return raw, nil, nil, nil
	}
	// 已确认响应包含图片数据结构，后续不再需要原始响应字节。
	raw = nil
	imageURLs := []string{}
	resultImages := []map[string]any{}
	for _, rawItem := range items {
		item, _ := rawItem.(map[string]any)
		if item == nil {
			continue
		}
		extension := normalizeImageExtension(outputFormat)
		var bytesData []byte
		originalEncoded := firstValue(item["b64_json"], "")
		if originalEncoded != "" {
			decoded, err := base64.StdEncoding.DecodeString(originalEncoded)
			if err == nil {
				bytesData = decoded
			}
		}
		if len(bytesData) == 0 {
			if link := firstValue(item["url"], ""); link != "" {
				if data, err := downloadImage(store, link); err == nil {
					bytesData = data
				}
			}
		}
		if len(bytesData) > 0 && store != nil {
			originalData := bytesData
			bytesData = store.MaybeUpscaleImage(originalData, size)
			upscaled := len(bytesData) > 0 && len(originalData) > 0 && &bytesData[0] != &originalData[0]
			extension = admin.ImageExtensionFromBytes(bytesData)
			metadata := map[string]any{"prompt": prompt, "model": firstValue(item["model"], ""), "revised_prompt": firstValue(item["revised_prompt"], "")}
			saved, err := store.SaveImageBytes(bytesData, extension, metadata)
			if err != nil {
				return nil, imageURLs, resultImages, fmt.Errorf("图片存储失败：%w", err)
			}
			link := store.ImageAssetURL(saved)
			imageURLs = append(imageURLs, link)
			resultImages = append(resultImages, map[string]any{
				"url": link, "path": firstValue(saved["path"], ""),
				"revised_prompt": firstValue(item["revised_prompt"], ""),
				"width":          saved["width"], "height": saved["height"],
			})
			if responseFormat == "b64_json" {
				// 对齐 Python format_image_result：b64_json 交付不暴露内部存储路径。
				if upscaled || originalEncoded == "" {
					item["b64_json"] = base64.StdEncoding.EncodeToString(bytesData)
				}
				delete(item, "url")
				delete(item, "path")
			} else {
				item["url"] = link
				delete(item, "b64_json")
				delete(item, "path")
			}
			// 当前图片已经完成持久化和响应格式转换，避免下一张图片处理期间继续保留字节缓冲。
			bytesData = nil
		}
		// 无论是没有结果、存储失败还是存储被禁用，单张图片的临时字节都不能跨图片循环继续存活。
		bytesData = nil
	}
	encoded, _ := json.Marshal(payload)
	payload = nil
	return encoded, imageURLs, resultImages, nil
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
