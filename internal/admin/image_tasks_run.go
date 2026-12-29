package admin

import (
	"bytes"
	"context"
	"database/sql"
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"chatgptapi/internal/logging"

	"chatgptapi/internal/chatgpt"
)

func (h *Handler) submitImageTask(w http.ResponseWriter, r *http.Request, owner string, ownerConcurrencyLimit int64, edit bool) {
	slotHeld := false
	userKeyLeaseHandedOff := false
	var releaseUserKeyTask func()
	bodyFile := ""
	keepBodyFile := false
	var quotaReservation *QuotaReservation
	quotaHandedOff := false
	defer func() {
		if slotHeld {
			h.releaseImageTaskSlot()
		}
		if bodyFile != "" && !keepBodyFile {
			_ = os.Remove(bodyFile)
		}
		if quotaReservation != nil && !quotaHandedOff {
			_ = h.store.ReleaseUserKeyQuota(quotaReservation.ID)
		}
		if !userKeyLeaseHandedOff && releaseUserKeyTask != nil {
			releaseUserKeyTask()
		}
	}()
	task := map[string]any{"id": "", "owner_id": owner, "status": "running", "mode": map[bool]string{true: "edit", false: "generate"}[edit], "model": "gpt-image-2", "size": "", "quality": "auto", "output_format": "png", "frame_count": nil, "frame_duration_ms": nil, "requested_count": 1, "succeeded_count": 0, "failed_count": 0, "pending_count": 1, "duration_ms": nil, "error_code": "", "public_error": "", "stage_code": "running", "stage_label": "生成中", "can_resume_poll": false, "created_ts": float64(time.Now().UnixNano()) / 1e9, "started_ts": nil, "results": []any{}}
	bodyForUpstream := []byte{}
	contentType := "application/json"
	prompt := ""
	n := 1
	model := "gpt-image-2"
	size := "auto"
	taskSize := ""
	quality := "auto"
	outputFormat := "png"
	responseFormat := "url"
	if edit {
		contentType = r.Header.Get("Content-Type")
		mediaType, params, _ := mime.ParseMediaType(contentType)
		if mediaType != "multipart/form-data" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "图片编辑任务必须使用 multipart/form-data"})
			return
		}
		if strings.TrimSpace(params["boundary"]) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "multipart boundary 缺失"})
			return
		}
		spoolDirectory := filepath.Join(h.store.DataDirectory(), "image-task-spool")
		if err := os.MkdirAll(spoolDirectory, 0700); err != nil {
			writeStoreError(w, err)
			return
		}
		spool, err := os.CreateTemp(spoolDirectory, "edit-*.multipart")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		bodyFile = spool.Name()
		if _, err := io.Copy(spool, http.MaxBytesReader(w, r.Body, 224<<20)); err != nil {
			_ = spool.Close()
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体读取失败或超过大小限制"})
			return
		}
		if err := spool.Close(); err != nil {
			writeStoreError(w, err)
			return
		}
		bodyReader, err := os.Open(bodyFile)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		reader := multipart.NewReader(bodyReader, params["boundary"])
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				_ = bodyReader.Close()
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "multipart 请求无效"})
				return
			}
			if part.FileName() == "" {
				data, _ := io.ReadAll(io.LimitReader(part, 1<<20))
				value := strings.TrimSpace(string(data))
				switch part.FormName() {
				case "client_task_id":
					if value != "" {
						task["id"] = value
					}
				case "prompt":
					prompt = value
				case "model":
					if value != "" {
						model = value
					}
				case "n":
					parsed, parseErr := strconv.Atoi(value)
					if parseErr != nil || parsed < 1 {
						part.Close()
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "n must be at least 1"})
						return
					}
					n = parsed
				case "size":
					if value != "" {
						size = value
						taskSize = value
					}
				case "quality":
					if value != "" {
						quality = value
					}
				case "output_format":
					if value != "" {
						outputFormat = value
					}
				case "frame_count":
					task["frame_count"] = value
				case "frame_duration_ms":
					task["frame_duration_ms"] = value
				}
			}
			part.Close()
		}
		if validateErr := validateTaskEditMultipart(bodyFile, contentType); validateErr != nil {
			_ = bodyReader.Close()
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": validateErr.Error()})
			return
		}
		normalizedFormat, formatErr := h.normalizeTaskImageOutputFormat(model, outputFormat, true)
		if formatErr != nil {
			_ = bodyReader.Close()
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": formatErr.Error()})
			return
		}
		outputFormat = normalizedFormat
		if err := bodyReader.Close(); err != nil {
			writeStoreError(w, err)
			return
		}
	} else {
		var input struct {
			ClientTaskID   string `json:"client_task_id"`
			Prompt         string `json:"prompt"`
			Model          string `json:"model"`
			N              *int   `json:"n"`
			Size           string `json:"size"`
			Quality        string `json:"quality"`
			OutputFormat   string `json:"output_format"`
			ResponseFormat string `json:"response_format"`
			FrameCount     any    `json:"frame_count"`
			FrameDuration  any    `json:"frame_duration_ms"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&input); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求内容无效"})
			return
		}
		if input.ClientTaskID != "" {
			task["id"] = input.ClientTaskID
		}
		prompt = input.Prompt
		if input.Model != "" {
			model = input.Model
		}
		if input.N != nil {
			if *input.N < 1 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "n must be at least 1"})
				return
			}
			n = *input.N
		}
		if input.Size != "" {
			size = input.Size
			taskSize = input.Size
		}
		if input.Quality != "" {
			quality = input.Quality
		}
		if input.OutputFormat != "" {
			outputFormat = input.OutputFormat
		}
		normalizedFormat, formatErr := h.normalizeTaskImageOutputFormat(model, outputFormat, edit)
		if formatErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": formatErr.Error()})
			return
		}
		outputFormat = normalizedFormat

		task["frame_count"] = input.FrameCount
		task["frame_duration_ms"] = input.FrameDuration
		upstreamPayload := map[string]any{"model": model, "prompt": prompt, "n": n, "size": size, "quality": quality, "response_format": responseFormat, "output_format": outputFormat}
		if task["frame_count"] != nil {
			upstreamPayload["frame_count"] = task["frame_count"]
		}
		if task["frame_duration_ms"] != nil {
			upstreamPayload["frame_duration_ms"] = task["frame_duration_ms"]
		}
		bodyForUpstream, _ = json.Marshal(upstreamPayload)
	}
	if strings.TrimSpace(textValue(task["id"])) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "client_task_id is required"})
		return
	}
	task["id"] = strings.TrimSpace(textValue(task["id"]))
	if strings.TrimSpace(prompt) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "prompt is required"})
		return
	}
	if filterErr := h.store.CheckRequestContent(prompt); filterErr != nil {
		writeJSON(w, filterErr.Status, map[string]string{"error": filterErr.Message})
		return
	}
	if existing, err := h.store.GetImageTaskForOwner(owner, textValue(task["id"])); err == nil {
		writeJSON(w, http.StatusOK, imageTaskView(existing))
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		writeStoreError(w, err)
		return
	}
	modelAllowed, modelErr := h.store.UserAPIModelAllowed(model, "image")
	if modelErr != nil {
		writeStoreError(w, modelErr)
		return
	}
	if !modelAllowed {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "不支持该模型！"})
		return
	}
	if owner != "admin" {
		var acquired bool
		releaseUserKeyTask, acquired = h.store.TryAcquireUserKeyConcurrency(owner, ownerConcurrencyLimit)
		if !acquired {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": ErrUserKeyConcurrencyLimit.Error()})
			return
		}
	}
	if !h.acquireImageTaskSlot(r.Context()) {
		writeJSON(w, http.StatusRequestTimeout, map[string]string{"code": "request_cancelled", "error": "等待图片任务队列空位时请求已取消"})
		return
	}
	slotHeld = true
	if !edit {
		if systemPrompt := h.store.GlobalSystemPrompt(); systemPrompt != "" {
			var payload map[string]any
			if json.Unmarshal(bodyForUpstream, &payload) == nil {
				payload["prompt"] = systemPrompt + "\n\n" + prompt
				bodyForUpstream, _ = json.Marshal(payload)
			}
		}
	}
	effectiveSettings, _, _, _ := h.store.settingsSnapshot()
	maxN := toInt(effectiveSettings["image_max_n"], 4)
	if maxN < 1 {
		maxN = 1
	}
	if n > maxN {
		n = maxN
	}
	if owner != "admin" {
		quotaReservation, reserveErr := h.store.ReserveUserKeyQuota(owner, "image", int64(n))
		if reserveErr != nil {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": reserveErr.Error()})
			return
		}
		task["quota_reservation_id"] = quotaReservation.ID
	}
	if edit {
		spooledBody := bodyFile
		normalizedFile, normalizedType, rewriteErr := rewriteMultipartImageCount(bodyFile, contentType, n, filepath.Dir(bodyFile), responseFormat)
		if rewriteErr != nil {
			writeStoreError(w, rewriteErr)
			return
		}
		bodyFile = normalizedFile
		contentType = normalizedType
		_ = os.Remove(spooledBody)
	} else {
		var payload map[string]any
		if err := json.Unmarshal(bodyForUpstream, &payload); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "图片请求规范化失败"})
			return
		}
		payload["n"] = n
		normalizedBody, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "图片请求规范化失败"})
			return
		}
		bodyForUpstream = normalizedBody
	}
	task["model"] = model
	task["size"] = taskSize
	task["quality"] = quality
	task["output_format"] = outputFormat
	task["response_format"] = responseFormat
	task["prompt"] = prompt
	task["requested_count"] = n
	task["created_at"] = beijingTimestamp(time.Now())
	existing, created, err := h.store.CreateImageTaskIfAbsent(task)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !created {
		if quotaReservation != nil {
			_ = h.store.ReleaseUserKeyQuota(quotaReservation.ID)
			quotaReservation = nil
		}
		writeJSON(w, http.StatusOK, imageTaskView(existing))
		return
	}
	responseView := imageTaskView(task)
	if !writeImageTaskJSON(w, http.StatusOK, responseView) {
		h.finishImageTask(task, "failed", "task_submit_response_failed", "图片任务提交响应未能返回给用户", []any{}, time.Now())
		return
	}
	slotHeld = false
	quotaHandedOff = true
	userKeyLeaseHandedOff = true
	keepBodyFile = bodyFile != ""
	h.enqueueImageTask(func() {
		defer h.releaseImageTaskSlot()
		// reservation 本体仅存在于运行时回调，不进入 task JSON。
		_ = quotaReservation
		// 将请求正文复制到独立切片，防止后续 HTTP 请求或任务复用时修改共享底层数组。
		taskBody := append([]byte(nil), bodyForUpstream...)
		h.runImageTask(task, taskBody, bodyFile, contentType, prompt, edit, releaseUserKeyTask)
	})
}

func rewriteMultipartImageCount(sourcePath, contentType string, count int, directory string, responseFormat string) (string, string, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" || strings.TrimSpace(params["boundary"]) == "" {
		return "", "", errors.New("multipart 请求无效")
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return "", "", err
	}
	defer source.Close()
	temporary, err := os.CreateTemp(directory, "edit-normalized-*.multipart")
	if err != nil {
		return "", "", err
	}
	removeTemporary := true
	defer func() {
		_ = temporary.Close()
		if removeTemporary {
			_ = os.Remove(temporary.Name())
		}
	}()
	reader := multipart.NewReader(source, params["boundary"])
	writer := multipart.NewWriter(temporary)
	for {
		part, nextErr := reader.NextPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return "", "", nextErr
		}
		fieldName := part.FormName()
		if fieldName == "response_format" && part.FileName() == "" {
			_ = part.Close()
			continue
		}
		output, createErr := writer.CreatePart(part.Header)
		if createErr != nil {
			_ = part.Close()
			return "", "", createErr
		}
		if fieldName == "n" && part.FileName() == "" {
			_, err = io.WriteString(output, strconv.Itoa(count))
		} else {
			_, err = io.Copy(output, part)
		}
		closeErr := part.Close()
		if err != nil {
			return "", "", err
		}
		if closeErr != nil {
			return "", "", closeErr
		}
	}
	// 与 Python 图片任务一致，上游统一请求 URL 交付，避免 Base64 体积和交付差异。
	if err := writer.WriteField("response_format", fallbackText(responseFormat, "url")); err != nil {
		return "", "", err
	}
	if err := writer.Close(); err != nil {
		return "", "", err
	}
	if err := temporary.Close(); err != nil {
		return "", "", err
	}
	removeTemporary = false
	return temporary.Name(), writer.FormDataContentType(), nil
}

type taskImageInput struct {
	data     []byte
	path     string
	size     int64
	filename string
	mimeType string
}

const taskImageMemoryLimit = 1 << 20

func newTaskImageInput(data []byte, filename, mimeType string) (taskImageInput, error) {
	if strings.TrimSpace(filename) == "" {
		filename = "image.png"
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "image/png"
	}
	item := taskImageInput{filename: filename, mimeType: mimeType, size: int64(len(data))}
	if len(data) <= taskImageMemoryLimit {
		item.data = data
		return item, nil
	}
	temporary, err := os.CreateTemp("", "chatgpt2api-task-image-*")
	if err != nil {
		return taskImageInput{}, err
	}
	path := temporary.Name()
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		_ = os.Remove(path)
		return taskImageInput{}, err
	}
	if err := temporary.Close(); err != nil {
		_ = os.Remove(path)
		return taskImageInput{}, err
	}
	item.path = path
	item.data = nil
	return item, nil
}

func (item taskImageInput) readBytes() ([]byte, error) {
	if item.path != "" {
		return os.ReadFile(item.path)
	}
	return item.data, nil
}

func (item taskImageInput) byteSize() int {
	if item.path != "" {
		return int(item.size)
	}
	if item.size > 0 && len(item.data) == 0 {
		return int(item.size)
	}
	return len(item.data)
}

func (item *taskImageInput) cleanup() {
	if item == nil {
		return
	}
	if item.path != "" {
		_ = os.Remove(item.path)
		item.path = ""
	}
	item.data = nil
}

func cleanupTaskImageInputs(items []taskImageInput) {
	for index := range items {
		items[index].cleanup()
	}
}

func readTaskImageInput(part *multipart.Part, filename, mimeType string) (taskImageInput, error) {
	var buffer bytes.Buffer
	var file *os.File
	var tempPath string
	total := 0
	cleanup := func() {
		if file != nil {
			_ = file.Close()
			file = nil
		}
		if tempPath != "" {
			_ = os.Remove(tempPath)
			tempPath = ""
		}
	}
	chunk := make([]byte, 64*1024)
	for {
		count, err := part.Read(chunk)
		if count > 0 {
			total += count
			if total > 10<<20 {
				cleanup()
				return taskImageInput{}, errors.New("参考图过大，请压缩在 10MB 以内再使用")
			}
			if file == nil && total > taskImageMemoryLimit {
				temporary, createErr := os.CreateTemp("", "chatgpt2api-task-image-*")
				if createErr != nil {
					cleanup()
					return taskImageInput{}, createErr
				}
				file = temporary
				tempPath = temporary.Name()
				if buffer.Len() > 0 {
					if _, writeErr := file.Write(buffer.Bytes()); writeErr != nil {
						cleanup()
						return taskImageInput{}, writeErr
					}
					buffer.Reset()
				}
			}
			if file != nil {
				if _, writeErr := file.Write(chunk[:count]); writeErr != nil {
					cleanup()
					return taskImageInput{}, writeErr
				}
			} else {
				_, _ = buffer.Write(chunk[:count])
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			cleanup()
			return taskImageInput{}, errors.New("图片附件读取失败")
		}
	}
	if total == 0 {
		cleanup()
		return taskImageInput{}, errors.New("参考图过大，请压缩在 10MB 以内再使用")
	}
	if file != nil {
		if err := file.Close(); err != nil {
			cleanup()
			return taskImageInput{}, err
		}
		file = nil
		return taskImageInput{path: tempPath, size: int64(total), filename: filename, mimeType: mimeType}, nil
	}
	return newTaskImageInput(buffer.Bytes(), filename, mimeType)
}

func taskImagePNGFilename(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "image.png"
	}
	extension := filepath.Ext(name)
	if strings.EqualFold(extension, ".png") {
		return name
	}
	if extension == "" {
		return name + ".png"
	}
	return strings.TrimSuffix(name, extension) + ".png"
}

func validateTaskEditMultipart(bodyFile, contentType string) error {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" || strings.TrimSpace(params["boundary"]) == "" {
		return errors.New("multipart 请求无效")
	}
	file, err := os.Open(bodyFile)
	if err != nil {
		return err
	}
	defer file.Close()
	reader := multipart.NewReader(file, params["boundary"])
	imageCount, maskCount := 0, 0
	imageTotal, maskTotal := int64(0), int64(0)
	for {
		part, nextErr := reader.NextPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return errors.New("multipart 请求无效")
		}
		field := part.FormName()
		if part.FileName() == "" {
			_ = part.Close()
			continue
		}
		switch field {
		case "image", "image[]", "images", "images[]", "image_url", "image_url[]":
			imageCount++
			if imageCount > 16 {
				_ = part.Close()
				return errors.New("图片输入最多支持 16 张")
			}
			written, copyErr := io.Copy(io.Discard, io.LimitReader(part, (10<<20)+1))
			_ = part.Close()
			if copyErr != nil {
				return errors.New("图片附件读取失败")
			}
			if written == 0 || written > 10<<20 {
				return errors.New("参考图过大，请压缩在 10MB 以内再使用")
			}
			imageTotal += written
			if imageTotal > 100<<20 {
				return errors.New("图片输入总大小不能超过 100 MiB")
			}
		case "mask", "mask[]":
			maskCount++
			if maskCount > 16 {
				_ = part.Close()
				return errors.New("mask 输入最多支持 16 张")
			}
			written, copyErr := io.Copy(io.Discard, io.LimitReader(part, (10<<20)+1))
			_ = part.Close()
			if copyErr != nil {
				return errors.New("mask 读取失败")
			}
			if written == 0 || written > 10<<20 {
				return errors.New("参考图过大，请压缩在 10MB 以内再使用")
			}
			maskTotal += written
			if maskTotal > 100<<20 {
				return errors.New("mask 输入总大小不能超过 100 MiB")
			}
		default:
			_ = part.Close()
		}
	}
	if imageCount == 0 {
		return errors.New("图片编辑任务必须包含 image 文件")
	}
	return nil
}

func uploadTaskEditImages(ctx context.Context, client *chatgpt.Client, bodyFile, contentType string) ([]chatgpt.UploadedFile, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" || strings.TrimSpace(params["boundary"]) == "" {
		return nil, errors.New("multipart 请求无效")
	}
	body, err := os.Open(bodyFile)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	reader := multipart.NewReader(body, params["boundary"])
	images := make([]taskImageInput, 0, 4)
	masks := make([]taskImageInput, 0, 2)
	succeeded := false
	defer func() {
		if !succeeded {
			cleanupTaskImageInputs(images)
			cleanupTaskImageInputs(masks)
		}
	}()
	totalImageBytes := int64(0)
	totalMaskBytes := int64(0)
	for {
		part, nextErr := reader.NextPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return nil, errors.New("multipart 请求无效")
		}
		field := part.FormName()
		if part.FileName() == "" {
			_ = part.Close()
			continue
		}
		name := part.FileName()
		mimeType := part.Header.Get("Content-Type")
		switch field {
		case "image", "image[]", "images", "images[]", "image_url", "image_url[]":
			if len(images) >= 16 {
				_ = part.Close()
				return nil, errors.New("图片输入最多支持 16 张")
			}
			item, readErr := readTaskImageInput(part, name, mimeType)
			_ = part.Close()
			if readErr != nil {
				return nil, readErr
			}
			totalImageBytes += int64(item.byteSize())
			if totalImageBytes > 100<<20 {
				item.cleanup()
				return nil, errors.New("图片输入总大小不能超过 100 MiB")
			}
			images = append(images, item)
		case "mask", "mask[]":
			if len(masks) >= 16 {
				_ = part.Close()
				return nil, errors.New("mask 输入最多支持 16 张")
			}
			item, readErr := readTaskImageInput(part, name, mimeType)
			_ = part.Close()
			if readErr != nil {
				return nil, readErr
			}
			totalMaskBytes += int64(item.byteSize())
			if totalMaskBytes > 100<<20 {
				item.cleanup()
				return nil, errors.New("mask 输入总大小不能超过 100 MiB")
			}
			masks = append(masks, item)
		default:
			_ = part.Close()
		}
	}
	if len(images) == 0 {
		return nil, errors.New("图片编辑任务必须包含 image 文件")
	}
	if len(masks) > 0 {
		for index := range images {
			maskIndex := index
			if maskIndex >= len(masks) {
				maskIndex = len(masks) - 1
			}
			imageData, readErr := images[index].readBytes()
			if readErr != nil {
				return nil, errors.New("图片附件读取失败")
			}
			maskData, readErr := masks[maskIndex].readBytes()
			if readErr != nil {
				return nil, errors.New("mask 读取失败")
			}
			composited, compositeErr := chatgpt.CompositeMaskPNG(imageData, maskData)
			if compositeErr != nil {
				return nil, compositeErr
			}
			filename := taskImagePNGFilename(images[index].filename)
			images[index].cleanup()
			replacement, createErr := newTaskImageInput(composited, filename, "image/png")
			if createErr != nil {
				return nil, createErr
			}
			images[index] = replacement
		}
		cleanupTaskImageInputs(masks)
	}
	uploaded := make([]chatgpt.UploadedFile, 0, len(images))
	for _, image := range images {
		var file chatgpt.UploadedFile
		var uploadErr error
		if image.path != "" {
			// 大图片直接从临时文件流式上传，避免每次切换账号时把整张图片读入内存。
			file, uploadErr = client.UploadImageFile(ctx, image.path, image.filename, image.mimeType)
		} else {
			data, readErr := image.readBytes()
			if readErr != nil {
				return nil, errors.New("图片附件读取失败")
			}
			file, uploadErr = client.UploadImage(ctx, data, image.filename)
			data = nil
		}
		if uploadErr != nil {
			return nil, uploadErr
		}
		uploaded = append(uploaded, file)
	}
	cleanupTaskImageInputs(images)
	succeeded = true
	return uploaded, nil
}

type imageUpstreamTarget struct {
	BaseURL     string
	APIKey      string
	Account     *UpstreamAccount
	Client      *http.Client
	ChatGPT     *chatgpt.Client
	ChatGPTMode bool
	initialize  func(*imageUpstreamTarget)
}

func (target *imageUpstreamTarget) ensureClient() {
	if target == nil || target.initialize == nil {
		return
	}
	initialize := target.initialize
	target.initialize = nil
	initialize(target)
}

func (h *Handler) imageUpstreamTargets() []imageUpstreamTarget {
	targets := []imageUpstreamTarget{}
	accounts, _ := h.store.ListUpstreamAccounts()
	effective, _, _, _ := h.store.settingsSnapshot()
	groupPriorities := make(map[string]int)
	groups, _ := h.store.ListAccountGroupsWithoutCounts()
	for _, group := range groups {
		groupPriorities[group.ID] = group.Priority
	}
	for _, account := range accounts {
		if status := accountText(account.Data, "status"); status == "禁用" || status == "异常" {
			continue
		}
		if account.Data["enabled"] == false {
			continue
		}
		if AccountCooldownUntil(account.Data) > time.Now().Unix() {
			continue
		}
		if accountBool(account.Data, "image_quota_sync_required", false) {
			continue
		}
		base := upstreamOpenAIBase(account)
		item := account
		if base == "" {
			chatBase := strings.TrimSpace(accountText(account.Data, "chatgpt_base_url"))
			if chatBase == "" {
				chatBase = strings.TrimSpace(os.Getenv("CHATGPT2API_GO_CHATGPT_BASE_URL"))
			}
			if chatBase == "" {
				chatBase = "https://chatgpt.com"
			}
			clientFactory := h.store.HTTPClientFactoryForAccount(&item, 5*time.Minute, false)
			target := imageUpstreamTarget{BaseURL: chatBase, APIKey: account.AccessToken, Account: &item, ChatGPTMode: true}
			target.initialize = func(candidate *imageUpstreamTarget) {
				candidate.Client = clientFactory()
				chatClient := chatgpt.NewClient(chatBase, account.AccessToken, account.Data, candidate.Client)
				cookie, userAgent := h.store.ProxyClearanceForTarget(chatBase)
				chatClient.ClearanceCookie, chatClient.ClearanceUserAgent = cookie, userAgent
				chatClient.RemoveConversationAfterResult = effective["image_remove_conversation_after_result"] == true
				chatClient.ImageSettleEnabled = effective["image_settle_enabled"] != false
				chatClient.ImageSettleSecs = toFloat(effective["image_settle_secs"])
				if chatClient.ImageSettleSecs <= 0 {
					chatClient.ImageSettleSecs = 5
				}
				chatClient.ImageCheckBeforeHitEnabled = effective["image_check_before_hit_enabled"] != false
				chatClient.ImagePollTimeout = imageTaskSettingDuration(effective["image_poll_timeout_secs"], 60*time.Second)
				chatClient.ImagePollInitialWait = imageTaskSettingDuration(effective["image_poll_initial_wait_secs"], 5*time.Second)
				chatClient.ImagePollInterval = imageTaskSettingDuration(effective["image_poll_interval_secs"], 5*time.Second)
				candidate.ChatGPT = chatClient
			}
			targets = append(targets, target)
			continue
		}
		clientFactory := h.store.HTTPClientFactoryForAccount(&item, 10*time.Minute, false)
		targets = append(targets, imageUpstreamTarget{BaseURL: base, APIKey: account.AccessToken, Account: &item, initialize: func(candidate *imageUpstreamTarget) { candidate.Client = clientFactory() }})
	}
	sort.SliceStable(targets, func(i, j int) bool {
		left, right := targets[i].Account, targets[j].Account
		if left == nil || right == nil {
			return left != nil
		}
		leftGroupID, rightGroupID := accountText(left.Data, "group_id"), accountText(right.Data, "group_id")
		if leftGroupID == "" {
			leftGroupID = "__ungrouped__"
		}
		if rightGroupID == "" {
			rightGroupID = "__ungrouped__"
		}
		leftPriority, leftGrouped := groupPriorities[leftGroupID]
		rightPriority, rightGrouped := groupPriorities[rightGroupID]
		if !leftGrouped {
			leftPriority = int(^uint(0) >> 1)
		}
		if !rightGrouped {
			rightPriority = int(^uint(0) >> 1)
		}
		if leftPriority != rightPriority {
			return leftPriority < rightPriority
		}
		if left.CreatedAt != right.CreatedAt {
			return left.CreatedAt < right.CreatedAt
		}
		if left.RowID != right.RowID {
			return left.RowID < right.RowID
		}
		return left.ManagementID < right.ManagementID
	})
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("CHATGPT2API_GO_UPSTREAM_BASE_URL")), "/")
	if base != "" {
		if !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		clientFactory := h.store.HTTPClientFactoryDefault(10*time.Minute, false)
		targets = append(targets, imageUpstreamTarget{BaseURL: base, APIKey: strings.TrimSpace(os.Getenv("CHATGPT2API_GO_UPSTREAM_API_KEY")), initialize: func(candidate *imageUpstreamTarget) { candidate.Client = clientFactory() }})
	}
	return targets
}

func imageRequestBodyWithCount(body []byte, count int) ([]byte, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	payload["n"] = count
	return json.Marshal(payload)
}

func (h *Handler) saveTaskImage(task map[string]any, prompt string, data []byte, extension, revisedPrompt string) (map[string]any, bool, error) {
	if len(data) == 0 {
		return nil, false, errors.New("图片数据为空")
	}
	if requestedSize := textValue(task["size"]); requestedSize != "" {
		data = h.store.MaybeUpscaleImage(data, requestedSize)
	}
	extension = ImageExtensionFromBytes(data)
	saved, err := h.store.saveImageAsset(data, extension, map[string]any{"prompt": prompt, "model": textValue(task["model"]), "revised_prompt": revisedPrompt})
	if err != nil {
		return nil, false, err
	}
	savedPath := textValue(saved["path"])
	width := saved["width"]
	height := saved["height"]
	if width == 0 {
		width = nil
	}
	if height == 0 {
		height = nil
	}
	h.autoPushGenBoxImage(savedPath)
	return map[string]any{"url": h.store.ImageAssetURL(saved), "path": savedPath, "b64_json": "", "revised_prompt": revisedPrompt, "width": width, "height": height}, true, nil
}

func (h *Handler) saveTaskImageWithResponseSlot(task map[string]any, prompt string, data *[]byte, extension, revisedPrompt string) (map[string]any, bool, error) {
	if data == nil || len(*data) == 0 {
		return nil, false, errors.New("图片数据为空")
	}
	file, err := os.CreateTemp("", "chatgptapi-studio-image-*.tmp")
	if err != nil {
		return nil, false, err
	}
	path := file.Name()
	defer os.Remove(path)
	if _, err := file.Write(*data); err != nil {
		_ = file.Close()
		*data = nil
		return nil, false, err
	}
	if err := file.Close(); err != nil {
		*data = nil
		return nil, false, err
	}
	*data = nil
	release, err := h.store.AcquireImageResponseProcessingSlot(h.taskContext())
	if err != nil {
		return nil, false, err
	}
	defer release()
	processedData, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	defer func() { processedData = nil }()
	return h.saveTaskImage(task, prompt, processedData, extension, revisedPrompt)
}

func releaseOnce(release func()) func() {
	var once sync.Once
	return func() {
		once.Do(release)
	}
}

func (h *Handler) runImageTask(task map[string]any, body []byte, bodyFile, contentType, prompt string, edit bool, releaseUserKeyTask func()) {
	if releaseUserKeyTask != nil {
		defer releaseUserKeyTask()
	}
	if bodyFile != "" {
		defer os.Remove(bodyFile)
	}
	// 任务结束时断开请求体引用，避免 worker 闭包或异常路径延长大对象生命周期。
	defer func() {
		body = nil
	}()
	start := time.Now()
	endpoint := "/v1/images/generations"
	if edit {
		endpoint = "/v1/images/edits"
	}
	role, keyName := "admin", "管理员"
	owner := textValue(task["owner_id"])
	if owner != "" && owner != "admin" {
		role, keyName = "user", h.store.userKeyLogName(owner)
	}
	activeID := h.store.RegisterActiveCall(endpoint, textValue(task["model"]), "", keyName, role)
	task["active_call_id"] = activeID
	defer h.store.UnregisterActiveCall(activeID)
	h.updateImageTaskStage(task, "getting_account")
	targets := h.imageUpstreamTargets()
	if len(targets) == 0 {
		h.finishImageTask(task, "failed", "no_available_account", "暂无可用账号", []any{}, start)
		return
	}
	effective, _, _, _ := h.store.settingsSnapshot()
	maxAttempts := int(toInt(effective["image_max_account_attempts"], 4))
	if effective["image_account_retry_enabled"] == false || maxAttempts < 1 {
		maxAttempts = 1
	}
	if maxAttempts > len(targets) {
		maxAttempts = len(targets)
	}
	path := "/images/generations"
	if edit {
		path = "/images/edits"
	}
	results := []any{}
	upstreamTimings := map[string]int{}
	// 上游请求正文必须按当前任务重建，禁止在账号切换时复用或修改调用方切片。
	originalBody := append([]byte(nil), body...)
	requested := toInt(task["requested_count"], 1)
	if requested < 1 {
		requested = 1
	}
	lastErrorCode, lastError := "", ""
	// 官方文本是对应图片槽位的终态，其他图片仍需独立执行。
	textResultCount := 0
	completedCount := func() int { return len(results) + textResultCount }
	var lastAttemptAccount *UpstreamAccount
	attempts := 0
	attemptDetails := make([]any, 0, maxAttempts)
	slotAttemptCounts := make(map[int]int, requested)
	attemptSlot := 1
	attemptedTargets := make([]bool, len(targets))
	blockedTargets := make([]bool, len(targets))
	// 多图任务按图片槽位调度。一个账号本轮可以承接多个空闲槽位，
	// 剩余图片在账号切换时继续分配给其他账号。
	waitTimeoutSecs := toInt(effective["image_stream_timeout_secs"], 80) + toInt(effective["image_poll_timeout_secs"], 60) + 30
	if waitTimeoutSecs < 30 {
		waitTimeoutSecs = 30
	}
	waitDeadline := start.Add(time.Duration(waitTimeoutSecs) * time.Second)
	markPreviousSlotAttemptSwitched := func(slot int) {
		for index := len(attemptDetails) - 1; index >= 0; index-- {
			previous, ok := attemptDetails[index].(map[string]any)
			if !ok || toInt(previous["slot"], 0) != slot {
				continue
			}
			if textValue(previous["outcome"]) != "success" {
				previous["switched_account"] = true
			}
			return
		}
	}
	for attempts < maxAttempts {
		stopSwitching := false
		waitForAccountSlot := false
		for targetIndex := 0; targetIndex < len(targets); targetIndex++ {
			if attempts >= maxAttempts {
				break
			}
			if attemptedTargets[targetIndex] || blockedTargets[targetIndex] {
				continue
			}
			target := targets[targetIndex]
			attemptStart := time.Now()
			var release func()
			var slotReleases []func()
			var quotaReservation *ImageAccountQuotaReservation
			var quotaReservations []*ImageAccountQuotaReservation
			reservedSlots := 1
			remainingSlots := max(1, requested-completedCount())
			if target.Account != nil {
				var acquiredSlots int
				var ok bool
				slotReleases, acquiredSlots, ok = h.store.TryAcquireImageAccountSlotReleases(target.Account.ManagementID, h.store.ImageAccountConcurrencyFor(target.Account), remainingSlots)
				if !ok {
					// 当前账号并发已满时继续检查后续候选账号，避免空闲账号被跳过。
					waitForAccountSlot = true
					continue
				}
				reservedSlots = max(1, acquiredSlots)
				quotaUnits := int64(reservedSlots)
				var reservedQuota int64
				var quotaOK bool
				if target.ChatGPTMode {
					// 每个 ChatGPT 图片槽位独立预占，避免多张图片共用
					// 同一个 reservation 导致后续图片无法继续结算。
					quotaOK = true
					for slot := 0; slot < reservedSlots; slot++ {
						reservation, reserved, ok := h.store.TryReserveImageAccountQuotaUpTo(*target.Account, 1)
						if !ok || reserved < 1 {
							break
						}
						quotaReservations = append(quotaReservations, reservation)
						reservedQuota++
					}
					if len(quotaReservations) > 0 {
						quotaReservation = quotaReservations[0]
					}
					quotaOK = reservedQuota > 0
				} else {
					quotaReservation, reservedQuota, quotaOK = h.store.TryReserveImageAccountQuotaUpTo(*target.Account, quotaUnits)
					quotaOK = quotaOK && reservedQuota > 0
				}
				if !quotaOK {
					for _, reservation := range quotaReservations {
						reservation.Release()
					}
					for _, releaseSlot := range slotReleases {
						releaseSlot()
					}
					if accountBool(target.Account.Data, "image_quota_unknown", true) == false && accountInt(target.Account.Data, "quota", 0) <= 0 {
						blockedTargets[targetIndex] = true
					}
					continue
				}
				if reservedQuota < int64(len(slotReleases)) {
					for _, releaseSlot := range slotReleases[reservedQuota:] {
						releaseSlot()
					}
					slotReleases = slotReleases[:reservedQuota]
					reservedSlots = int(reservedQuota)
				}
				release = releaseOnce(func() {
					for _, releaseSlot := range slotReleases {
						releaseSlot()
					}
					for _, reservation := range quotaReservations {
						reservation.Release()
					}
					if len(quotaReservations) == 0 && quotaReservation != nil {
						quotaReservation.Release()
					}
				})
			} else {
				release = func() {}
			}
			target.ensureClient()
			attemptedTargets[targetIndex] = true
			attempts++
			attemptSlot = min(requested, completedCount()+1)
			markPreviousSlotAttemptSwitched(attemptSlot)
			attemptEvents := []map[string]any{}
			attemptUpstreamTimings := map[string]int{}
			slotResultStart := len(results)
			recordAttemptStage := func(stage string) {
				progressStage := imageTaskStageCode(stage)
				activeStage := progressStage
				if !strings.HasPrefix(activeStage, "image_") && activeStage != "handler_started" {
					activeStage = "image_" + activeStage
				}
				label := imageTaskStageLabels[progressStage]
				if label == "" {
					label = imageTaskMonitorStageLabels[activeStage]
				}
				if label == "" {
					label = activeStage
				}
				if len(attemptEvents) == 0 || textValue(attemptEvents[len(attemptEvents)-1]["event"]) != activeStage {
					attemptEvents = append(attemptEvents, map[string]any{"time": beijingTimestamp(time.Now()), "event": activeStage, "label": label, "status": "running"})
				}
				h.updateImageTaskStage(task, stage)
			}
			attemptEvents = append(attemptEvents, map[string]any{"time": beijingTimestamp(attemptStart), "event": "image_getting_account", "label": "等待账号", "status": "running"})
			h.updateImageTaskStage(task, "getting_account")
			lastAttemptAccount = target.Account
			accountEmail := ""
			if target.Account != nil {
				accountEmail = textValue(target.Account.Data["email"])
				task["account_email"] = accountEmail
				task["upstream_account_id"] = target.Account.ManagementID
				h.store.UpdateActiveCall(activeID, accountEmail)
			}
			attemptFinished := false
			chatGenerationAttempt := false
			finishAttempt := func(outcome, code, message string, statusCode int) {
				attemptFinished = true
				if IsContentPolicyViolation(code, message) {
					task["policy_violation_count"] = toInt(task["policy_violation_count"], 0) + 1
				}
				finishedAt := time.Now()
				cleanMessage := SanitizeDiagnosticText(truncateText(message, 8192))
				normalizedOutcome := NormalizeCallOutcome(statusCode, outcome, code)
				if target.Account != nil {
					normalizedCode := strings.ToLower(strings.TrimSpace(code))
					if statusCode == http.StatusUnauthorized || statusCode == http.StatusTooManyRequests || normalizedCode == "auth_invalid" || normalizedCode == "image_quota_exhausted" || normalizedCode == "rate_limited" || normalizedCode == "file_upload_throttled" {
						blockedTargets[targetIndex] = true
					}
				}
				if normalizedOutcome != "success" && normalizedOutcome != "partial_success" {
					attemptEvents = append(attemptEvents, map[string]any{
						"time": beijingTimestamp(finishedAt), "event": "image_attempt_failed", "status": normalizedOutcome,
						"failure_code": code, "status_code": statusCode, "error": cleanMessage,
					})
				}
				timings := imageStageTimings(attemptEvents, attemptStart, finishedAt)
				for key, value := range attemptUpstreamTimings {
					if value > timings[key] {
						timings[key] = value
					}
				}
				duration := finishedAt.Sub(attemptStart).Milliseconds()
				timings["total_ms"] = max(timings["total_ms"], int(duration))
				states := imageStageStepStates(attemptEvents, timings, attemptStart, normalizedOutcome)
				resultStatus := "failed"
				if normalizedOutcome == "success" {
					resultStatus = "success"
				}
				slotCount := max(1, requested-completedCount())
				if target.ChatGPTMode && chatGenerationAttempt {
					slotCount = 1
					if normalizedOutcome == "success" {
						slotCount = max(1, len(results)-slotResultStart)
					}
				} else if normalizedOutcome == "success" {
					slotCount = max(1, len(results)-slotResultStart)
				}
				for offset := 0; offset < slotCount; offset++ {
					slot := attemptSlot + offset
					slotAttemptCounts[slot]++
					attemptDetail := map[string]any{
						"slot": slot, "attempt": slotAttemptCounts[slot], "account_email": accountEmail,
						"conversation_id":  textValue(task["conversation_id"]),
						"switched_account": false, "status": outcome, "outcome": normalizedOutcome,
						"result_status": resultStatus, "error_code": code, "public_error": cleanMessage,
						"status_code": statusCode, "duration_ms": duration, "timings_ms": timings,
						"monitor": map[string]any{
							"metrics": timings, "events": compactRequestEvents(attemptEvents, 40), "step_states": states,
						},
					}
					for key, value := range ImageFailureDiagnostics(code) {
						if key == "status_code" {
							continue
						}
						attemptDetail[key] = value
					}
					attemptDetails = append(attemptDetails, attemptDetail)
				}
				chatGenerationAttempt = false
			}
			if target.ChatGPT != nil {
				target.ChatGPT.ImageStageCallback = func(stage string) {
					recordAttemptStage(stage)
				}
				task["egress_label"] = "直连"
				task["egress_mode"] = "direct"
				generationPrompt := chatgpt.BuildImagePrompt(prompt, textValue(task["size"]), textValue(task["quality"]), textValue(task["output_format"]))
				references := []chatgpt.UploadedFile(nil)
				if edit {
					recordAttemptStage("uploading")
					uploadedReferences, uploadErr := uploadTaskEditImages(h.taskContext(), target.ChatGPT, bodyFile, contentType)
					if uploadErr != nil {
						lastErrorCode, lastError = "invalid_image_input", uploadErr.Error()
						finishAttempt("failed", lastErrorCode, lastError, 400)
						release()
						continue
					}
					references = uploadedReferences
				}
				extension := normalizeImageExtension(textValue(task["output_format"]))
				for slotOffset := 0; slotOffset < reservedSlots && completedCount() < requested; slotOffset++ {
					attemptSlot = completedCount() + 1
					markPreviousSlotAttemptSwitched(attemptSlot)
					if slotOffset > 0 {
						attemptStart = time.Now()
						attemptEvents = []map[string]any{{"time": beijingTimestamp(attemptStart), "event": "image_getting_account", "label": "等待账号", "status": "running"}}
						attemptUpstreamTimings = map[string]int{}
					}
					attemptFinished = false
					slotResultStart = len(results)
					chatGenerationAttempt = true
					activeQuotaReservation := quotaReservation
					if slotOffset < len(quotaReservations) {
						activeQuotaReservation = quotaReservations[slotOffset]
					}
					var releaseImageSlot func()
					if slotOffset < len(slotReleases) {
						releaseImageSlot = slotReleases[slotOffset]
					}
					images, conversationID, err := target.ChatGPT.GenerateImageWithConversation(h.taskContext(), generationPrompt, textValue(task["model"]), references, releaseImageSlot)
					// 上游图片响应已经返回，账号生成并发槽位可以立即复用。
					if slotOffset < len(slotReleases) {
						slotReleases[slotOffset]()
					}
					accumulateImageAttemptTimings(attemptUpstreamTimings, target.ChatGPT.LastImageTimings)
					for key, value := range target.ChatGPT.LastImageTimings {
						if strings.HasPrefix(key, "http_") || strings.HasPrefix(key, "sse_") || strings.HasPrefix(key, "poll_") || key == "resolve_ms" || key == "download_ms" || key == "response_ms" {
							upstreamTimings[key] += value
						}
					}
					task["upstream_timings_ms"] = upstreamTimings
					task["conversation_id"] = conversationID
					task["session_id"] = target.ChatGPT.LastImageSessionID
					if err != nil {
						var generationErr *chatgpt.ImageGenerationError
						if errors.As(err, &generationErr) {
							code, _ := classifyImageFailure(generationErr.Code, generationErr.Message)
							statusCode := imageFailureStatusCode(code)
							publicError := SanitizeDiagnosticText(truncateText(generationErr.Message, 8192))
							if target.Account != nil {
								_ = h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, false, statusCode, publicError, 0, activeQuotaReservation, code)
								if code == "image_quota_exhausted" {
									if resetAt, ok := parseQuotaResetTime(publicError, time.Now()); ok {
										h.store.MarkAccountQuotaCooldown(target.Account.ManagementID, resetAt, publicError)
									}
								} else if code == "rate_limited" {
									h.store.MarkAccountCooldown(target.Account.ManagementID, 60)
								}
							}
							lastErrorCode, lastError = code, publicError
							finishAttempt("failed", code, publicError, statusCode)
							if statusCode == http.StatusBadRequest {
								textResultCount++
								continue
							}
							break
						}
						var pollTimeout *chatgpt.ImagePollTimeoutError
						if errors.As(err, &pollTimeout) && conversationID != "" {
							if target.Account != nil {
								_ = h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, false, 504, err.Error(), 0, activeQuotaReservation, "image_poll_timeout")
								task["upstream_account_id"] = target.Account.ManagementID
							}
							task["conversation_id"] = conversationID
							lastErrorCode, lastError = "image_poll_timeout", err.Error()
							finishAttempt("failed", "image_poll_timeout", err.Error(), 504)
							break
						}
						statusCode := 502
						var statusErr *chatgpt.HTTPStatusError
						if errors.As(err, &statusErr) {
							statusCode = statusErr.StatusCode
						} else if index := strings.Index(err.Error(), "HTTP "); index >= 0 {
							_, _ = fmt.Sscanf(err.Error()[index+5:], "%d", &statusCode)
						}
						if h.store.ShouldResetProxySession(statusCode) {
							h.store.ResetProxyClearance()
						}
						code, _ := classifyImageFailure(fmt.Sprintf("http_%d", statusCode), err.Error())
						if code == "upstream_error" && statusCode >= 500 {
							code = "upstream_unavailable"
						}
						publicError := SanitizeDiagnosticText(truncateText(err.Error(), 8192))
						if target.Account != nil {
							_ = h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, false, statusCode, publicError, 0, activeQuotaReservation, code)
						}
						lastErrorCode, lastError = code, publicError
						finishAttempt("failed", code, publicError, statusCode)
						if statusCode == http.StatusBadRequest {
							textResultCount++
							continue
						}
						break
					}
					generationSucceeded := false
					for imageIndex := range images {
						if completedCount() >= requested {
							break
						}
						recordAttemptStage("resolving")
						image := &images[imageIndex]
						if item, ok, saveErr := h.saveTaskImageWithResponseSlot(task, prompt, &image.Data, extension, prompt); ok {
							recordAttemptStage("delivering")
							results = append(results, item)
							generationSucceeded = true
						} else if saveErr != nil {
							lastErrorCode, lastError = "image_save_failed", saveErr.Error()
						}
						// 图片已经持久化或处理失败，立即释放下载结果的字节缓冲。
						image.Data = nil
					}
					images = nil
					if generationSucceeded {
						if target.Account != nil {
							consumed := int64(max(0, len(results)-slotResultStart))
							if err := h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, true, 200, "", consumed, activeQuotaReservation); err != nil {
								logging.Errorf("图片任务成功后更新账号额度失败：%v", err)
							}
						}
						finishAttempt("success", "", "", 200)
					} else if !attemptFinished {
						if lastErrorCode == "" || lastError == "" {
							lastErrorCode, lastError = "no_image_generated", "上游未返回图片"
						}
						finishAttempt("failed", lastErrorCode, lastError, imageFailureStatusCode(lastErrorCode))
						break
					}
				}
				// 所有本账号的生成和轮询结束后，释放已上传参考图的引用切片。
				references = nil
				release()
				if completedCount() >= requested {
					break
				}
				continue
			}
			requestPayload := originalBody
			if !target.ChatGPTMode && reservedSlots > 0 {
				if normalized, normalizeErr := imageRequestBodyWithCount(originalBody, reservedSlots); normalizeErr == nil {
					requestPayload = normalized
				}
			}
			var requestBody io.Reader = bytes.NewReader(requestPayload)
			attemptSlot = completedCount() + 1
			for slot := attemptSlot; slot <= requested; slot++ {
				markPreviousSlotAttemptSwitched(slot)
			}
			recordAttemptStage("generating")
			var editBody *os.File
			temporaryEditBody := ""
			requestContentType := contentType
			if bodyFile != "" {
				openPath := bodyFile
				if !target.ChatGPTMode && reservedSlots > 0 {
					if normalizedPath, normalizedType, normalizeErr := rewriteMultipartImageCount(bodyFile, contentType, reservedSlots, filepath.Dir(bodyFile), textValue(task["response_format"])); normalizeErr == nil {
						openPath = normalizedPath
						temporaryEditBody = normalizedPath
						requestContentType = normalizedType
					}
				}
				openedBody, openErr := os.Open(openPath)
				if openErr != nil {
					lastErrorCode, lastError = "request_failed", openErr.Error()
					finishAttempt("failed", lastErrorCode, lastError, 502)
					release()
					if temporaryEditBody != "" { _ = os.Remove(temporaryEditBody) }
					continue
				}
				editBody = openedBody
				requestBody = editBody
			}
			request, err := http.NewRequestWithContext(h.taskContext(), http.MethodPost, target.BaseURL+path, requestBody)
			if err != nil {
				if editBody != nil {
					_ = editBody.Close()
				}
				lastErrorCode, lastError = "request_failed", err.Error()
				finishAttempt("failed", lastErrorCode, lastError, 502)
				release()
				continue
			}
			if editBody != nil {
				if info, statErr := editBody.Stat(); statErr == nil {
					request.ContentLength = info.Size()
				}
			}
			if target.APIKey != "" {
				request.Header.Set("Authorization", "Bearer "+target.APIKey)
			}
			request.Header.Set("Content-Type", requestContentType)
			request.Header.Set("Accept", "application/json")
			client := target.Client
			if client == nil {
				client = &http.Client{Timeout: 10 * time.Minute}
			}
			response, err := client.Do(request)
			if editBody != nil {
				_ = editBody.Close()
			}
				if temporaryEditBody != "" { _ = os.Remove(temporaryEditBody) }
			if temporaryEditBody != "" { _ = os.Remove(temporaryEditBody) }
			if err != nil {
				lastErrorCode, lastError = "upstream_request_failed", err.Error()
				finishAttempt("failed", lastErrorCode, lastError, 502)
				release()
				continue
			}
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				data, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
				response.Body.Close()
				if readErr != nil {
					lastErrorCode, lastError = "response_read_failed", readErr.Error()
					finishAttempt("failed", lastErrorCode, lastError, 502)
					release()
					continue
				}
				lastErrorCode, lastError = fmt.Sprintf("http_%d", response.StatusCode), truncateText(string(data), 500)
				classifiedCode, _ := classifyImageFailure(lastErrorCode, lastError)
				lastErrorCode = classifiedCode
				if target.Account != nil {
					if classifiedCode == "rate_limited" {
						seconds := 60
						if retryAfter := strings.TrimSpace(response.Header.Get("Retry-After")); retryAfter != "" {
							if parsed, err := strconv.Atoi(retryAfter); err == nil && parsed > 0 {
								seconds = parsed
							} else if retryAt, err := http.ParseTime(retryAfter); err == nil {
								seconds = int(time.Until(retryAt).Seconds())
							}
						}
						_ = h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, false, response.StatusCode, lastError, 0, quotaReservation, classifiedCode)
						h.store.MarkAccountCooldown(target.Account.ManagementID, seconds)
					} else {
						_ = h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, false, response.StatusCode, lastError, 0, quotaReservation, classifiedCode)
					}
				}
				finishAttempt("failed", lastErrorCode, lastError, response.StatusCode)
				if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
					release()
					continue
				}
				release()
				break
			}
			responseSpool, responseReadErr := os.CreateTemp("", "chatgpt2api-image-response-*.json")
			responseSpoolPath := ""
			var responseSize int64
			if responseReadErr == nil {
				responseSpoolPath = responseSpool.Name()
				responseSize, responseReadErr = io.Copy(responseSpool, io.LimitReader(response.Body, (64<<20)+1))
			}
			if closeErr := response.Body.Close(); responseReadErr == nil && closeErr != nil {
				responseReadErr = closeErr
			}
			if responseReadErr == nil && responseSize > 64<<20 {
				responseReadErr = fmt.Errorf("上游响应超过 64MB 限制")
			}
			if responseSpool != nil {
				if closeErr := responseSpool.Close(); responseReadErr == nil && closeErr != nil {
					responseReadErr = closeErr
				}
			}
			// 上游响应已落盘，先释放账号生成槽位，再等待图片响应处理队列。
			// 后续 release() 保留作为额度预留和异常路径的兜底清理。
			for _, releaseSlot := range slotReleases {
				releaseSlot()
			}
			if responseReadErr != nil {
				if responseSpoolPath != "" {
					_ = os.Remove(responseSpoolPath)
				}
				lastErrorCode, lastError = "response_read_failed", responseReadErr.Error()
				if target.Account != nil {
					_ = h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, false, 502, lastError, 0, quotaReservation, lastErrorCode)
				}
				finishAttempt("failed", lastErrorCode, lastError, 502)
				release()
				break
			}
			releaseResponseProcessing, processingErr := h.store.AcquireImageResponseProcessingSlot(h.taskContext())
			if processingErr != nil {
				_ = os.Remove(responseSpoolPath)
				lastErrorCode, lastError = "request_cancelled", processingErr.Error()
				finishAttempt("failed", lastErrorCode, lastError, 503)
				release()
				break
			}
			var payload map[string]any
			responseFile, decodeErr := os.Open(responseSpoolPath)
			if decodeErr == nil {
				decodeErr = json.NewDecoder(io.LimitReader(responseFile, (64<<20)+1)).Decode(&payload)
				if closeErr := responseFile.Close(); decodeErr == nil && closeErr != nil {
					decodeErr = closeErr
				}
			}
			_ = os.Remove(responseSpoolPath)
			if decodeErr != nil {
				releaseResponseProcessing()
				lastErrorCode, lastError = "invalid_response", "上游响应不是有效 JSON"
				if target.Account != nil {
					_ = h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, false, 502, lastError, 0, quotaReservation, lastErrorCode)
				}
				finishAttempt("failed", lastErrorCode, lastError, 502)
				release()
				break
			}
			items, _ := payload["data"].([]any)
			recordAttemptStage("resolving")
			extension := normalizeImageExtension(textValue(task["output_format"]))
			if len(items) == 0 {
				lastErrorCode, lastError = "no_image_generated", "上游未返回图片"
			}
			for _, raw := range items {
				if completedCount() >= requested {
					break
				}
				item, _ := raw.(map[string]any)
				var imageBytes []byte
				if encoded := textValue(item["b64_json"]); encoded != "" {
					decoded, decodeErr := base64.StdEncoding.DecodeString(encoded)
					if decodeErr != nil || len(decoded) == 0 {
						lastErrorCode, lastError = "upstream_error", "上游图片数据无效"
						continue
					}
					imageBytes = decoded
					item["b64_json"] = nil
				}
				if len(imageBytes) == 0 {
					if link := textValue(item["url"]); link != "" {
						recordAttemptStage("downloading")
						var downloadErr error
						imageBytes, downloadErr = h.downloadImageBytes(link)
						if downloadErr != nil {
							lastErrorCode, lastError = "image_download_failed", downloadErr.Error()
							continue
						}
					}
				}
				if len(imageBytes) == 0 {
					continue
				}
				if saved, ok, saveErr := h.saveTaskImage(task, prompt, imageBytes, extension, textValue(item["revised_prompt"])); ok {
					results = append(results, saved)
				} else if saveErr != nil {
					lastErrorCode, lastError = "image_save_failed", saveErr.Error()
				}
				imageBytes = nil
			}
			releaseResponseProcessing()
			items = nil
			payload = nil
			attemptSavedCount := len(results) - slotResultStart
			if attemptSavedCount > 0 {
				recordAttemptStage("delivering")
				lastErrorCode, lastError = "", ""
				if target.Account != nil {
					if err := h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, true, response.StatusCode, "", int64(attemptSavedCount), quotaReservation); err != nil {
						logging.Errorf("图片任务成功后更新账号额度失败：%v", err)
					}
				}
				finishAttempt("success", "", "", response.StatusCode)
			} else if !attemptFinished {
				if lastErrorCode == "" || lastError == "" {
					lastErrorCode, lastError = "no_image_generated", "上游未返回图片"
				}
				if target.Account != nil {
					_ = h.store.RecordImageAccountResultWithQuota(target.Account.ManagementID, false, response.StatusCode, lastError, 0, quotaReservation, lastErrorCode)
				}
				finishAttempt("failed", lastErrorCode, lastError, response.StatusCode)
			}
			stopSwitching = completedCount() >= requested
			break
		}
		if waitForAccountSlot && completedCount() < requested && attempts < maxAttempts && !stopSwitching {
			if !h.store.waitForImageSlot(h.taskContext(), waitDeadline) {
				break
			}
			for index := range attemptedTargets {
				attemptedTargets[index] = false
			}
			continue
		}
		if attempts >= maxAttempts || completedCount() >= requested || stopSwitching {
			break
		}
		pendingAccountSlot := false
		for index, target := range targets {
			if !attemptedTargets[index] && target.Account != nil {
				pendingAccountSlot = true
				break
			}
		}
		if !pendingAccountSlot {
			// 所有账号都尝试过且仍有未完成图片时，先等待已占用槽位
			// 释放，再开启下一轮账号选择，允许同一账号继续承接剩余图片。
			for index := range attemptedTargets {
				if !blockedTargets[index] {
					attemptedTargets[index] = false
				}
			}
			pendingAccountSlot = true
		}
		if !pendingAccountSlot || !h.store.waitForImageSlot(h.taskContext(), waitDeadline) {
			break
		}
	}
	if edit {
		_ = os.Remove(bodyFile)
		bodyFile = ""
	}
	if len(results) == 0 {
		if attempts == 0 {
			lastErrorCode, lastError = "no_available_account", "暂无可用账号"
		}
		classifiedCode, _ := classifyImageFailure(lastErrorCode, lastError)
		_ = lastAttemptAccount
		h.finishImageTask(task, "failed", classifiedCode, lastError, []any{}, start, attemptDetails)
		return
	}
	status := "failed"
	if len(results) >= requested {
		status = "success"
	} else if len(results) > 0 {
		status = "partial_success"
	}
	h.finishImageTask(task, status, "", "", results, start, attemptDetails)
}

func (h *Handler) runResumeImageTask(task map[string]any, timeout time.Duration, releaseUserKey func()) {
	if releaseUserKey != nil {
		defer releaseUserKey()
	}
	start := time.Now()
	accountID := textValue(task["upstream_account_id"])
	account, err := h.store.GetUpstreamAccount(accountID)
	if err != nil {
		h.finishImageTask(task, "failed", "upstream_unavailable", "继续轮询所需的上游账号不可用", []any{}, start)
		return
	}
	if base := upstreamOpenAIBase(account); base != "" {
		h.finishImageTask(task, "failed", "image_poll_unavailable", "当前上游不支持恢复 ChatGPT 图片轮询", []any{}, start)
		return
	}
	release, acquired := h.store.TryAcquireImageAccountSlot(account.ManagementID, h.store.ImageAccountConcurrencyFor(&account))
	if !acquired {
		h.finishImageTask(task, "failed", "image_poll_timeout", "上游账号当前繁忙，可稍后继续轮询", []any{}, start)
		return
	}
	defer release()
	base := strings.TrimSpace(accountText(account.Data, "chatgpt_base_url"))
	if base == "" {
		base = strings.TrimSpace(os.Getenv("CHATGPT2API_GO_CHATGPT_BASE_URL"))
	}
	if base == "" {
		base = "https://chatgpt.com"
	}
	client := h.store.HTTPClientForAccount(&account, 5*time.Minute, false)
	chatClient := chatgpt.NewClient(base, account.AccessToken, account.Data, client)
	cookie, userAgent := h.store.ProxyClearanceForTarget(base)
	chatClient.ClearanceCookie = cookie
	chatClient.ClearanceUserAgent = userAgent
	effective, _, _, _ := h.store.settingsSnapshot()
	chatClient.RemoveConversationAfterResult = effective["image_remove_conversation_after_result"] == true
	chatClient.ImageSettleEnabled = effective["image_settle_enabled"] != false
	chatClient.ImageSettleSecs = toFloat(effective["image_settle_secs"])
	if chatClient.ImageSettleSecs <= 0 {
		chatClient.ImageSettleSecs = 5
	}
	chatClient.ImageCheckBeforeHitEnabled = effective["image_check_before_hit_enabled"] != false
	initialWait := imageTaskSettingDuration(effective["image_poll_initial_wait_secs"], 5*time.Second)
	interval := imageTaskSettingDuration(effective["image_poll_interval_secs"], 5*time.Second)
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	images, err := chatClient.PollImageConversation(h.taskContext(), textValue(task["conversation_id"]), timeout, initialWait, interval)
	if err != nil {
		var generationErr *chatgpt.ImageGenerationError
		if errors.As(err, &generationErr) {
			code, _ := classifyImageFailure(generationErr.Code, generationErr.Message)
			publicError := SanitizeDiagnosticText(truncateText(generationErr.Message, 8192))
			h.store.RecordImageAccountResult(account.ManagementID, false, imageFailureStatusCode(code), publicError, code)
			if code == "image_quota_exhausted" {
				if resetAt, ok := parseQuotaResetTime(publicError, time.Now()); ok {
					h.store.MarkAccountQuotaCooldown(account.ManagementID, resetAt, publicError)
				}
			}
			h.finishImageTask(task, "failed", code, publicError, []any{}, start)
			return
		}
		var statusErr *chatgpt.HTTPStatusError
		if errors.As(err, &statusErr) {
			code, _ := classifyImageFailure(fmt.Sprintf("http_%d", statusErr.StatusCode), err.Error())
			publicError := SanitizeDiagnosticText(truncateText(err.Error(), 8192))
			h.store.RecordImageAccountResult(account.ManagementID, false, statusErr.StatusCode, publicError, code)
			h.finishImageTask(task, "failed", code, publicError, []any{}, start)
			return
		}
		var pollTimeout *chatgpt.ImagePollTimeoutError
		if errors.As(err, &pollTimeout) {
			h.finishImageTask(task, "failed", "image_poll_timeout", err.Error(), []any{}, start)
			return
		}
		h.finishImageTask(task, "failed", "chatgpt_poll_failed", err.Error(), []any{}, start)
		return
	}
	results := make([]any, 0, len(images))
	extension := normalizeImageExtension(textValue(task["output_format"]))
	for _, image := range images {
		if saved, ok, saveErr := h.saveTaskImageWithResponseSlot(task, textValue(task["prompt"]), &image.Data, extension, textValue(task["prompt"])); ok {
			results = append(results, saved)
		} else if saveErr != nil {
			image.Data = nil
			if len(results) > 0 {
				if err := h.store.RecordImageAccountResultWithQuota(account.ManagementID, true, http.StatusOK, "", int64(len(results)), nil); err != nil {
					logging.Errorf("恢复图片任务成功后更新账号额度失败：%v", err)
				}
			}
			h.finishImageTask(task, "failed", "image_save_failed", saveErr.Error(), results, start)
			return
		}
		// 轮询结果保存完成后立即释放图片字节，避免多张图片在任务结束前同时驻留。
		image.Data = nil
	}
	images = nil
	if len(results) == 0 {
		h.finishImageTask(task, "failed", "image_save_failed", "图片结果保存失败", results, start)
		return
	}
	if err := h.store.RecordImageAccountResultWithQuota(account.ManagementID, true, http.StatusOK, "", int64(len(results)), nil); err != nil {
		logging.Errorf("恢复图片任务成功后更新账号额度失败：%v", err)
	}
	status := "partial_success"
	if len(results) >= toInt(task["requested_count"], 1) {
		status = "success"
	}
	h.finishImageTask(task, status, "", "", results, start)
}

func imageTaskSettingDuration(value any, fallback time.Duration) time.Duration {
	var seconds float64
	switch typed := value.(type) {
	case float64:
		seconds = typed
	case float32:
		seconds = float64(typed)
	case int:
		seconds = float64(typed)
	case int64:
		seconds = float64(typed)
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		if err != nil {
			return fallback
		}
		seconds = parsed
	default:
		return fallback
	}
	if seconds < 0 || seconds > float64((24*time.Hour)/time.Second) {
		return fallback
	}
	return time.Duration(seconds * float64(time.Second))
}

func (h *Handler) finishImageTask(task map[string]any, status, errorCode, publicError string, results []any, start time.Time, attemptDetails ...[]any) {
	effectiveStatus := status
	if status == "failed" && imageFailureStatusCode(errorCode) == http.StatusBadRequest {
		effectiveStatus = "text_review"
	}
	status = effectiveStatus
	task["status"] = status
	task["results"] = results
	task["succeeded_count"] = len(results)
	requested := toInt(task["requested_count"], 1)
	failed := requested - len(results)
	if failed < 0 {
		failed = 0
	}
	task["failed_count"] = failed
	task["pending_count"] = 0
	task["duration_ms"] = time.Since(start).Milliseconds()
	task["error_code"] = errorCode
	task["public_error"] = publicError
	if errorCode != "" {
		task["status_code"] = imageFailureStatusCode(errorCode)
	}
	task["can_resume_poll"] = errorCode == "image_poll_timeout" && textValue(task["conversation_id"]) != ""
	var details []any
	if len(attemptDetails) > 0 {
		details = attemptDetails[0]
	}
	reservationID := textValue(task["quota_reservation_id"])
	if reservationID != "" {
		policyViolationCount := toInt(task["policy_violation_count"], 0)
		if policyViolationCount == 0 && IsContentPolicyViolation(errorCode, publicError) {
			policyViolationCount = 1
		}
		if len(results) == 0 && policyViolationCount > 0 {
			if err := h.store.SettleUserKeyQuotaWithPolicyCount(reservationID, 0, policyViolationCount, publicError, textValue(task["id"])); err != nil {
				logging.Errorf("结算图片任务额度和违规次数失败：%v", err)
			} else if notice := h.store.UserKeyPolicyNotice(textValue(task["owner_id"])); notice != "" {
				publicError = appendPolicyNotice(publicError, notice)
			}
		} else if len(results) == 0 {
			if err := h.store.ReleaseUserKeyQuota(reservationID); err != nil {
				logging.Errorf("释放图片任务额度失败：%v", err)
			}
		}
	}
	task["public_error"] = publicError
	task["updated_at"] = beijingTimestamp(time.Now())
	if err := h.store.SaveImageTask(task); err != nil {
		logging.Errorf("保存图片任务终态失败：%v", err)
		if reservationID != "" && len(results) > 0 {
			if releaseErr := h.store.ReleaseUserKeyQuota(reservationID); releaseErr != nil {
				logging.Errorf("图片任务结果未能持久化，释放额度失败：%v", releaseErr)
			}
		}
	}
	h.recordImageTaskCall(task, status, errorCode, publicError, results, start, details)
}

func appendPolicyNotice(message, notice string) string {
	if strings.TrimSpace(notice) == "" || strings.Contains(message, notice) {
		return message
	}
	if strings.TrimSpace(message) == "" {
		return notice
	}
	return message + "\n\n" + notice
}

// 任务进度文案与 Python image_task_view.py 保持一致，供工作台占位卡片直接渲染。
func imageTaskCallStatusCode(status, errorCode string) int {
	if status == "success" || status == "partial_success" {
		return http.StatusOK
	}
	return imageFailureStatusCode(errorCode)
}
func imageFailureStatusCode(errorCode string) int {
	switch strings.ToLower(strings.TrimSpace(errorCode)) {
	case "client_canceled":
		return 499
	case "content_policy_violation", "invalid_image_input", "upstream_text_reply", "unsupported_model":
		return http.StatusBadRequest
	case "auth_invalid":
		return http.StatusUnauthorized
	case "rate_limited", "upstream_rate_limited", "image_quota_exhausted", "file_upload_throttled", "insufficient_quota":
		return http.StatusTooManyRequests
	case "upstream_connection_timeout", "upstream_timeout":
		return http.StatusGatewayTimeout
	case "task_interrupted", "no_available_account":
		return http.StatusServiceUnavailable
	case "internal_error":
		return http.StatusInternalServerError
	default:
		return http.StatusBadGateway
	}
}

var imageTaskStageLabels = map[string]string{
	"queued":                     "排队中",
	"running":                    "生成中",
	"getting_account":            "等待账号",
	"image_egress_waiting":       "等待出口",
	"image_egress_ready":         "出口就绪",
	"uploading":                  "上传图片",
	"bootstrapping":              "初始化上游",
	"getting_token":              "获取令牌",
	"preparing_conversation":     "准备会话",
	"starting_generation":        "等待上游首包",
	"generating":                 "上游生成中",
	"image_stream_resolve_start": "等待图片结果",
	"receiving_image":            "接收图片",
}

// 查询和下载细分阶段只更新实时监控，不覆盖用户任务进度，行为与 Python 回调过滤一致。
var imageTaskMonitorStageLabels = map[string]string{
	"poll_waiting":    "等待结果",
	"poll_querying":   "查询结果",
	"poll_query_done": "结果查询完成",
	"resolving":       "解析结果",
	"downloading":     "下载图片",
	"download_done":   "下载图片",
	"delivering":      "结果交付",
	"delivery_done":   "交付完成",
}

func imageTaskStageCode(stage string) string {
	return imageTaskProgressStage(stage)
}

func (h *Handler) updateImageTaskStage(task map[string]any, stage string) {
	rawStage := strings.TrimSpace(stage)
	progressStage := imageTaskStageCode(rawStage)
	label := imageTaskStageLabels[progressStage]
	monitorLabel := label
	if monitorLabel == "" {
		monitorLabel = imageTaskMonitorStageLabels[progressStage]
	}
	if monitorLabel == "" {
		monitorLabel = rawStage
	}
	activeStage := progressStage
	if activeStage == "" {
		activeStage = rawStage
	}
	if !strings.HasPrefix(activeStage, "image_") && activeStage != "handler_started" {
		activeStage = "image_" + activeStage
	}
	if task != nil && label != "" && task["status"] != "success" && task["status"] != "partial_success" && task["status"] != "failed" && task["status"] != "text_review" {
		if textValue(task["stage_code"]) != progressStage || textValue(task["stage_label"]) != label {
			task["stage_code"] = progressStage
			task["stage_label"] = label
			task["updated_at"] = beijingTimestamp(time.Now())
			if progressStage == "image_stream_resolve_start" {
				task["started_ts"] = float64(time.Now().UnixNano()) / 1e9
			}
			if err := h.store.SaveImageTask(task); err != nil {
				logging.Errorf("保存图片任务阶段失败：%v", err)
			}
		}
	}
	if task != nil && progressStage != "receiving_image" {
		if callID := textValue(task["active_call_id"]); callID != "" {
			h.store.UpdateActiveCallStage(callID, activeStage, monitorLabel, monitorLabel)
		}
	}
}

func countSwitchedImageAttempts(attemptDetails []any) int {
	count := 0
	for _, raw := range attemptDetails {
		attempt, ok := raw.(map[string]any)
		if ok && imageTaskBool(attempt["switched_account"]) {
			count++
		}
	}
	return count
}

// recordImageTaskCall 将工作台生图的终态投影到统一调用日志。
// 工作台任务与公开 API 共用同一份日志契约，避免只在任务列表可见而日志页缺失。
func (h *Handler) recordImageTaskCall(task map[string]any, status, errorCode, publicError string, results []any, start time.Time, attemptDetails []any) {
	finishedAt := time.Now()
	imageURLs := make([]string, 0, len(results))
	maxWidth, maxHeight := 0, 0
	for _, raw := range results {
		item, _ := raw.(map[string]any)
		if url := strings.TrimSpace(textValue(item["url"])); url != "" {
			imageURLs = append(imageURLs, url)
		}
		maxWidth = max(maxWidth, toInt(item["width"], 0))
		maxHeight = max(maxHeight, toInt(item["height"], 0))
	}
	requested := max(1, toInt(task["requested_count"], 1))
	succeeded := len(imageURLs)
	resultStatus := "failed"
	if succeeded > 0 && succeeded < requested {
		resultStatus = "partial_success"
	} else if succeeded >= requested {
		resultStatus = "success"
	}
	outcome := status
	if outcome == "completed" {
		outcome = "success"
	}
	if outcome == "failed" && succeeded > 0 {
		outcome = "partial_success"
	}
	statusCode := imageTaskCallStatusCode(status, errorCode)
	outcome = NormalizeCallOutcome(statusCode, outcome, errorCode)
	startedAt := textValue(task["created_at"])
	if startedAt == "" {
		startedAt = start.UTC().Format(time.RFC3339Nano)
	}
	endpoint := "/v1/images/generations"
	if textValue(task["mode"]) == "edit" {
		endpoint = "/v1/images/edits"
	}
	requestText := textValue(task["prompt"])
	publicError = SanitizeDiagnosticText(truncateText(publicError, 8192))
	keyName := textValue(task["owner_id"])
	if keyName == "" || keyName == "admin" {
		keyName = "管理员"
	} else {
		keyName = h.store.userKeyLogName(keyName)
	}
	summaryPrefix := "文生图"
	if editTask := textValue(task["mode"]) == "edit"; editTask {
		summaryPrefix = "图生图"
	}
	summaryText := summaryPrefix + map[string]string{"success": "调用完成", "partial_success": "部分完成", "failed": "调用失败", "rate_limited": "触发限流", "text_review": "返回文本", "client_canceled": "调用已取消"}[outcome]
	if summaryText == summaryPrefix {
		summaryText = summaryPrefix + "调用完成"
	}
	data := map[string]any{
		"id":                    fmt.Sprintf("call_image_task_%d", time.Now().UnixNano()),
		"type":                  "call",
		"started_at":            startedAt,
		"ended_at":              beijingTimestamp(finishedAt),
		"duration_ms":           finishedAt.Sub(start).Milliseconds(),
		"endpoint":              endpoint,
		"model":                 textValue(task["model"]),
		"key_id":                fallbackText(textValue(task["owner_id"]), "admin"),
		"key_name":              keyName,
		"role":                  map[bool]string{true: "admin", false: "user"}[textValue(task["owner_id"]) == "" || textValue(task["owner_id"]) == "admin"],
		"account_email":         textValue(task["account_email"]),
		"status_code":           statusCode,
		"outcome":               outcome,
		"business":              map[bool]string{true: "image_edit", false: "image_generation"}[textValue(task["mode"]) == "edit"],
		"summary":               summaryText,
		"public_error":          publicError,
		"error_code":            errorCode,
		"request_text":          requestText,
		"request_text_full":     requestText,
		"image_urls":            imageURLs,
		"image_results":         results,
		"image_requested_count": requested,
		"image_succeeded_count": succeeded,
		"image_failed_count":    max(0, requested-succeeded),
		"image_result_status":   resultStatus,
		"attempt_count":         max(1, len(attemptDetails)),
		"switch_count":          countSwitchedImageAttempts(attemptDetails),
		"width":                 maxWidth,
		"height":                maxHeight,
		"request_meta":          map[string]any{"size": task["size"], "quality": task["quality"], "output_format": task["output_format"], "response_format": task["response_format"], "n": requested},
		"attempts":              attemptDetails,
		"egress_label":          fallbackText(textValue(task["egress_label"]), "直连"),
		"egress_mode":           fallbackText(textValue(task["egress_mode"]), "direct"),
		"conversation_id":       textValue(task["conversation_id"]),
		"session_id":            textValue(task["session_id"]),
	}
	for key, value := range ImageFailureDiagnostics(errorCode) {
		if key == "status_code" {
			continue
		}
		data[key] = value
	}
	timings := map[string]int{"total_ms": int(finishedAt.Sub(start).Milliseconds())}
	events := []map[string]any{}
	if activeID := textValue(task["active_call_id"]); activeID != "" {
		for _, active := range h.store.ListActiveCalls() {
			if textValue(active["id"]) == activeID || textValue(active["call_id"]) == activeID {
				if rawEvents, ok := active["events"]; ok {
					data["events"] = rawEvents
					events = requestStepEvents(rawEvents)
					timings = imageStageTimings(events, start, finishedAt)
					if extra, ok := task["upstream_timings_ms"].(map[string]int); ok {
						for key, value := range extra {
							if strings.HasPrefix(key, "poll_") || key == "resolve_ms" || key == "download_ms" || key == "response_ms" {
								timings[key] = value
							} else {
								timings[key] += value
							}
						}
					}
				}
				break
			}
		}
	}
	stateEvents := append([]map[string]any(nil), events...)
	if isTerminalLogOutcome(outcome) && !hasTerminalFailureEvent(stateEvents) {
		stateEvents = append(stateEvents, map[string]any{
			"event": "image_attempt_failed", "time": beijingTimestamp(finishedAt), "status": outcome,
			"failure_code": errorCode, "status_code": statusCode, "error": publicError,
		})
	}
	timings["total_ms"] = max(timings["total_ms"], int(finishedAt.Sub(start).Milliseconds()))
	stateList := compactRequestEvents(stateEvents, 40)
	data["events"] = stateList
	data["timings_ms"] = timings
	data["step_states"] = imageStageStepStates(stateEvents, timings, start, outcome)
	data["monitor"] = map[string]any{"metrics": timings, "events": stateList, "step_states": data["step_states"]}
	if err := h.store.RecordCall(data); err != nil {
		logging.Errorf("写入图片调用日志失败：%v", err)
	}
}

func imageStageTimings(raw any, started, ended time.Time) map[string]int {
	events, ok := raw.([]map[string]any)
	if !ok {
		items, ok := raw.([]any)
		if !ok {
			return map[string]int{}
		}
		events = make([]map[string]any, 0, len(items))
		for _, item := range items {
			if event, ok := item.(map[string]any); ok {
				events = append(events, event)
			}
		}
	}
	metrics := map[string]int{}
	metricForStage := map[string]string{
		"image_getting_account":        "account_wait_ms",
		"image_egress_waiting":         "egress_wait_ms",
		"image_uploading":              "upload_ms",
		"image_bootstrapping":          "bootstrap_ms",
		"image_getting_token":          "requirements_ms",
		"image_preparing_conversation": "prepare_conversation_ms",
		"image_starting_generation":    "generation_start_ms",
		"image_generating":             "conversation_stream_ms",
		"image_poll_waiting":           "poll_wait_ms",
		"image_poll_querying":          "poll_request_ms",
		"image_resolving":              "resolve_ms",
		"image_downloading":            "download_ms",
		"image_delivering":             "delivery_ms",
	}
	lastTime := started
	lastStage := ""
	for _, event := range events {
		current := parseImageStageTime(textValue(event["time"]))
		if current.IsZero() {
			continue
		}
		if lastStage != "" && current.After(lastTime) {
			if metric := metricForStage[lastStage]; metric != "" {
				metrics[metric] += int(current.Sub(lastTime).Milliseconds())
			}
		}
		lastTime = current
		lastStage = textValue(event["event"])
	}
	if lastStage != "" && ended.After(lastTime) {
		if metric := metricForStage[lastStage]; metric != "" {
			metrics[metric] += int(ended.Sub(lastTime).Milliseconds())
		}
	}
	return metrics
}

func accumulateImageAttemptTimings(destination, source map[string]int) {
	for key, value := range source {
		if value <= 0 || !strings.HasSuffix(key, "_ms") {
			continue
		}
		switch key {
		case "sse_first_event_ms", "sse_max_gap_ms", "sse_last_gap_ms":
			if value > destination[key] {
				destination[key] = value
			}
		default:
			destination[key] += value
		}
	}
}

func imageStageStepStates(raw any, timings any, started time.Time, outcomes ...string) map[string]any {
	outcome := ""
	if len(outcomes) > 0 {
		outcome = strings.ToLower(strings.TrimSpace(outcomes[0]))
	}
	events := requestStepEvents(raw)
	states := buildRequestStepStates(events, outcome)
	metrics := timelineMap(timings)
	stageMetric := map[string]string{
		"handler_queue_ms": "handler_started", "account_wait_ms": "image_getting_account",
		"egress_wait_ms": "image_egress_waiting", "upload_ms": "image_uploading",
		"bootstrap_ms": "image_bootstrapping", "requirements_ms": "image_getting_token",
		"prepare_conversation_ms": "image_preparing_conversation", "generation_start_ms": "image_starting_generation",
		"conversation_stream_ms": "image_generating", "stream_error_ms": "image_generating",
		"poll_wait_ms": "image_poll_waiting", "poll_request_ms": "image_poll_querying",
		"resolve_ms": "image_resolving", "download_ms": "image_downloading", "delivery_ms": "image_delivering",
	}
	stageTime := map[string]string{}
	for _, event := range events {
		if name := textValue(event["event"]); name != "" {
			stageTime[name] = textValue(event["time"])
		}
	}
	for _, definition := range []struct{ key, label string }{
		{"handler_queue_ms", "等待入口"}, {"stream_first_queue_ms", "读取首包"},
		{"account_wait_ms", "等待账号"}, {"egress_wait_ms", "等待出口"}, {"egress_acquire_ms", "出口租约"},
		{"upload_ms", "上传输入图"}, {"bootstrap_ms", "预热页面"}, {"requirements_ms", "获取请求令牌"}, {"prepare_conversation_ms", "准备会话"},
		{"http_dns_ms", "HTTP DNS"}, {"http_tcp_ms", "HTTP TCP"}, {"http_tls_ms", "HTTP TLS"}, {"http_wait_ms", "HTTP 等待"}, {"http_ttfb_ms", "HTTP 首包"},
		{"generation_start_ms", "启动生成"}, {"sse_stream_ms", "SSE 流耗时"}, {"sse_first_event_ms", "SSE 首事件"}, {"sse_max_gap_ms", "SSE 最大空窗"}, {"sse_last_gap_ms", "SSE 收尾空窗"},
		{"conversation_stream_ms", "上游生成"}, {"stream_error_ms", "上游断流"}, {"poll_wait_ms", "等待结果"}, {"poll_request_ms", "查询结果"},
		{"resolve_ms", "解析结果"}, {"response_ms", "响应整理"}, {"download_ms", "下载图片"}, {"delivery_ms", "结果交付"}, {"result_validation_ms", "结果校验"},
	} {
		value := toInt(metrics[definition.key], 0)
		stage := stageMetric[definition.key]
		timeText := stageTime[stage]
		if existing := timelineMap(states[definition.key]); len(existing) > 0 {
			if textValue(existing["time"]) == "" && timeText != "" {
				existing["time"] = timeText
			}
			continue
		}
		if value == 0 && timeText == "" {
			continue
		}
		state := "unknown"
		if value > 0 && (outcome == "" || outcome == "success" || outcome == "partial_success") {
			state = "success"
		}
		if timeText == "" && value > 0 && !started.IsZero() {
			timeText = beijingTimestamp(started)
		}
		states[definition.key] = map[string]any{"state": state, "time": timeText}
	}
	return states
}

func parseImageStageTime(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return time.Time{}
	}
	return parsed
}
func (h *Handler) normalizeTaskImageOutputFormat(model, outputFormat string, edit bool) (string, error) {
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
		if edit && format == "svg" {
			return "", errors.New("SVG 输出不支持图生图")
		}
		configured := false
		if h.store != nil {
			settings := h.store.PublicSettings()
			switch values := settings["gif_models"].(type) {
			case []string:
				for _, value := range values {
					if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(model)) {
						configured = true
					}
				}
			case []any:
				for _, raw := range values {
					if strings.EqualFold(textValue(raw), strings.TrimSpace(model)) {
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
func (h *Handler) downloadImageBytes(address string) ([]byte, error) {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("图片地址无效")
	}
	client := h.store.HTTPClientDefault(30*time.Second, true)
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
	data, err := io.ReadAll(io.LimitReader(response.Body, (32<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 32<<20 {
		return nil, errors.New("下载图片超过 32MB 限制")
	}
	return data, nil
}

func isImagePolicyFailure(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "policy") || strings.Contains(lower, "moderation") || strings.Contains(lower, "content") || strings.Contains(lower, "违规")
}
