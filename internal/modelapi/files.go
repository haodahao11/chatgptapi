package modelapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	"sync"
	"time"

	"chatgptapi/internal/admin"
	"chatgptapi/internal/chatgpt"
)

var attachmentMimes = map[string]string{"txt": "text/plain", "md": "text/markdown", "csv": "text/csv", "json": "application/json", "pdf": "application/pdf", "docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document"}

var attachmentPublishMu sync.Mutex
var errEditableTasksBusy = errors.New("可编辑文件任务繁忙，请稍后重试")
var errEditableTaskIDInvalid = errors.New("client_task_id 必须为 1-160 个字母、数字、点、下划线或短横线")
var errEditableTasksClosed = errors.New("服务正在停止，不再接收文件任务")

func (h *Handler) serveAttachments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, status, ok, authMessage := h.authenticate(r, "models"); !ok {
		if strings.TrimSpace(authMessage) == "" {
			authMessage = "unauthorized"
		}
		writeError(w, status, authMessage)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 11<<20)
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		writeError(w, http.StatusBadRequest, "附件上传请求无效")
		return
	}
	reader := multipart.NewReader(r.Body, params["boundary"])
	var file *multipart.Part
	var filename string
	for {
		part, nextErr := reader.NextPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			writeError(w, http.StatusBadRequest, "附件上传请求无效")
			return
		}
		if part.FormName() == "file" && part.FileName() != "" {
			file = part
			filename = part.FileName()
			break
		}
		if _, err := io.Copy(io.Discard, part); err != nil {
			_ = part.Close()
			writeError(w, http.StatusBadRequest, "附件上传请求无效")
			return
		}
		_ = part.Close()
	}
	if file == nil {
		writeError(w, http.StatusBadRequest, "缺少 file 字段")
		return
	}
	defer file.Close()
	extension := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
	mimeType, allowed := attachmentMimes[extension]
	if !allowed {
		writeError(w, http.StatusBadRequest, "仅支持 txt、md、csv、json、pdf、docx 附件")
		return
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "附件存储不可用")
		return
	}
	directory := filepath.Join(store.DataDirectory(), "attachments")
	if err := os.MkdirAll(directory, 0700); err != nil {
		writeError(w, http.StatusInternalServerError, "创建附件目录失败")
		return
	}
	staged, err := os.CreateTemp(directory, ".upload-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建附件临时文件失败")
		return
	}
	stagedPath := staged.Name()
	defer os.Remove(stagedPath)
	hasher := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(staged, hasher), io.LimitReader(file, (10<<20)+1))
	if copyErr != nil {
		_ = staged.Close()
		writeError(w, http.StatusBadRequest, "附件读取失败")
		return
	}
	if size == 0 {
		_ = staged.Close()
		writeError(w, http.StatusBadRequest, "附件内容不能为空")
		return
	}
	if size > 10<<20 {
		_ = staged.Close()
		writeError(w, http.StatusBadRequest, "文件过大，请压缩在 10MB 以内再使用")
		return
	}
	if err := staged.Sync(); err != nil {
		_ = staged.Close()
		writeError(w, http.StatusInternalServerError, "保存附件失败")
		return
	}
	if err := staged.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, "保存附件失败")
		return
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	id := "att_" + digest[:32]
	meta := map[string]any{"id": id, "name": filename, "size": size, "mime": mimeType, "sha256": digest, "ext": extension}
	blobPath := filepath.Join(directory, id+".bin")
	metaPath := filepath.Join(directory, id+".json")
	attachmentPublishMu.Lock()
	if encoded, readErr := os.ReadFile(metaPath); readErr == nil {
		var existing map[string]any
		if json.Unmarshal(encoded, &existing) != nil || existing["sha256"] != digest {
			attachmentPublishMu.Unlock()
			writeError(w, http.StatusConflict, "附件标识与已有内容不一致")
			return
		}
		if _, statErr := os.Stat(blobPath); os.IsNotExist(statErr) {
			if renameErr := os.Rename(stagedPath, blobPath); renameErr != nil {
				attachmentPublishMu.Unlock()
				writeError(w, http.StatusInternalServerError, "保存附件失败")
				return
			}
		}
		meta = existing
	} else if !os.IsNotExist(readErr) {
		attachmentPublishMu.Unlock()
		writeError(w, http.StatusInternalServerError, "读取附件元数据失败")
		return
	} else {
		if existingBlob, openErr := os.Open(blobPath); openErr == nil {
			existingHash := sha256.New()
			_, hashErr := io.Copy(existingHash, existingBlob)
			closeErr := existingBlob.Close()
			if hashErr != nil || closeErr != nil || hex.EncodeToString(existingHash.Sum(nil)) != digest {
				attachmentPublishMu.Unlock()
				writeError(w, http.StatusConflict, "附件标识与已有内容不一致")
				return
			}
		} else if os.IsNotExist(openErr) {
			if err := os.Rename(stagedPath, blobPath); err != nil {
				attachmentPublishMu.Unlock()
				writeError(w, http.StatusInternalServerError, "保存附件失败")
				return
			}
		} else {
			attachmentPublishMu.Unlock()
			writeError(w, http.StatusInternalServerError, "读取已有附件失败")
			return
		}
		encoded, marshalErr := json.Marshal(meta)
		if marshalErr != nil {
			attachmentPublishMu.Unlock()
			writeError(w, http.StatusInternalServerError, "生成附件元数据失败")
			return
		}
		metadata, createErr := os.CreateTemp(directory, ".metadata-*")
		if createErr != nil {
			attachmentPublishMu.Unlock()
			writeError(w, http.StatusInternalServerError, "创建附件元数据失败")
			return
		}
		metadataPath := metadata.Name()
		_, writeErr := metadata.Write(encoded)
		if writeErr == nil {
			writeErr = metadata.Sync()
		}
		closeErr := metadata.Close()
		if writeErr != nil || closeErr != nil {
			_ = os.Remove(metadataPath)
			attachmentPublishMu.Unlock()
			writeError(w, http.StatusInternalServerError, "保存附件元数据失败")
			return
		}
		if err := os.Rename(metadataPath, metaPath); err != nil {
			_ = os.Remove(metadataPath)
			attachmentPublishMu.Unlock()
			writeError(w, http.StatusInternalServerError, "保存附件元数据失败")
			return
		}
	}
	attachmentPublishMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"id": meta["id"], "name": meta["name"], "size": meta["size"], "mime": meta["mime"], "sha256": meta["sha256"]})
}

func ownerFor(identity requestIdentity) string {
	if identity.Admin {
		return "admin"
	}
	return identity.Key.ID
}
func editableTaskView(task map[string]any) map[string]any {
	status := fmt.Sprint(task["status"])
	label := "排队中"
	tone := "muted"
	icon := "clock"
	active := true
	switch status {
	case "running":
		label = "生成中"
		tone = "warning"
		icon = "loader"
	case "success":
		label = "生成完成"
		tone = "success"
		icon = "check"
		active = false
	case "error":
		label = "生成失败"
		tone = "danger"
		icon = "alert"
		active = false
	}
	created, _ := time.Parse(time.RFC3339Nano, textValue(task["created_at"]))
	if started, err := time.Parse(time.RFC3339Nano, textValue(task["started_at"])); err == nil {
		created = started
	}
	end := time.Now()
	if ended, err := time.Parse(time.RFC3339Nano, textValue(task["ended_at"])); err == nil {
		end = ended
	} else if !active {
		if updated, err := time.Parse(time.RFC3339Nano, textValue(task["updated_at"])); err == nil {
			end = updated
		}
	}
	elapsed := 0
	if !created.IsZero() {
		elapsed = int(end.Sub(created).Seconds())
	}
	if elapsed < 0 {
		elapsed = 0
	}
	view := map[string]any{"id": task["id"], "kind": task["kind"], "status": status, "status_label": label, "status_tone": tone, "status_icon": icon, "is_active": active, "created_at": task["created_at"], "updated_at": task["updated_at"], "elapsed_seconds": elapsed, "can_download": status == "success" && task["delete_pending"] != true, "can_delete": !active}
	if status == "success" {
		view["result"] = task["result"]
	}
	if status == "error" {
		view["error"] = task["error"]
	}
	return view
}

func (h *Handler) serveEditableTasks(w http.ResponseWriter, r *http.Request) {
	identity, status, ok, authMessage := h.authenticate(r, "chat")
	if !ok {
		if strings.TrimSpace(authMessage) == "" {
			authMessage = "unauthorized"
		}
		writeError(w, status, authMessage)
		return
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "任务存储不可用")
		return
	}
	switch r.Method {
	case http.MethodGet:
		ids := []string{}
		for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		items, err := store.ListEditableTasks(ownerFor(identity), ids, limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取任务失败")
			return
		}
		views := make([]map[string]any, 0, len(items))
		found := map[string]bool{}
		for _, task := range items {
			views = append(views, editableTaskView(task))
			found[fmt.Sprint(task["id"])] = true
		}
		missing := []string{}
		for _, id := range ids {
			if !found[id] {
				missing = append(missing, id)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": views, "missing_ids": missing})
	case http.MethodPost:
		var input struct {
			Kind         string   `json:"kind"`
			Prompt       string   `json:"prompt"`
			Base64Images []string `json:"base64_images"`
			ClientTaskID string   `json:"client_task_id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&input); err != nil || strings.TrimSpace(input.Prompt) == "" {
			writeError(w, http.StatusBadRequest, "prompt is required")
			return
		}
		if input.Kind == "" {
			input.Kind = "ppt"
		}
		if input.Kind != "ppt" && input.Kind != "psd" {
			writeError(w, http.StatusBadRequest, "kind must be ppt or psd")
			return
		}
		if !h.checkRequestContent(w, input.Prompt) {
			return
		}
		if !h.checkUserAPIModel(w, identity, "auto", "chat") {
			return
		}
		task, err := h.createEditableTask(store, identity, input.Kind, input.Prompt, input.ClientTaskID, input.Base64Images)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errEditableTasksBusy) {
				status = http.StatusTooManyRequests
			} else if errors.Is(err, errEditableTasksClosed) {
				status = http.StatusServiceUnavailable
			} else if errors.Is(err, admin.ErrEditableTaskOwnerConflict) {
				status = http.StatusConflict
			} else if errors.Is(err, errEditableTaskIDInvalid) {
				status = http.StatusBadRequest
			}
			writeError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, editableTaskView(task))
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) createEditableTask(store *admin.Store, identity requestIdentity, kind, prompt, clientID string, base64Images []string) (map[string]any, error) {
	id := strings.TrimSpace(clientID)
	if id == "" {
		id = kind + "-" + fmt.Sprint(time.Now().UnixNano())
	} else if !validEditableTaskID(id) {
		return nil, errEditableTaskIDInvalid
	} else {
		existing, err := store.GetEditableTask(id)
		if err == nil {
			if textValue(existing["owner_id"]) != ownerFor(identity) {
				return nil, admin.ErrEditableTaskOwnerConflict
			}
			return existing, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	h.editableTaskMu.Lock()
	defer h.editableTaskMu.Unlock()
	if h.editableTaskClosed {
		return nil, errEditableTasksClosed
	}
	select {
	case h.editableTaskSlots <- struct{}{}:
	default:
		return nil, errEditableTasksBusy
	}
	release, err := h.acquireConcurrency(identity)
	if err != nil {
		<-h.editableTaskSlots
		return nil, fmt.Errorf("%w：%v", errEditableTasksBusy, err)
	}
	storageID := "asset-" + rand.Text()
	now := nowRFC3339()
	task := map[string]any{"id": id, "storage_id": storageID, "owner_id": ownerFor(identity), "kind": kind, "status": "queued", "created_at": now, "updated_at": now, "prompt": prompt, "base64_images": base64Images}
	created, existing, err := store.CreateEditableTask(task)
	if err != nil {
		release()
		<-h.editableTaskSlots
		return nil, err
	}
	if !created {
		release()
		<-h.editableTaskSlots
		return existing, nil
	}
	responseTask := make(map[string]any, len(task))
	for key, value := range task {
		responseTask[key] = value
	}
	h.editableTaskQueue <- editableTaskJob{store: store, task: task, release: release}
	return responseTask, nil
}

func validEditableTaskID(id string) bool {
	if len(id) > 160 || id == "." || id == ".." {
		return false
	}
	for _, char := range id {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '.' || char == '_' || char == '-' {
			continue
		}
		return false
	}
	return id != ""
}

func editableBase64Images(task map[string]any) []string {
	result := []string{}
	switch value := task["base64_images"].(type) {
	case []string:
		return value
	case []any:
		for _, item := range value {
			if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
				result = append(result, text)
			}
		}
	}
	return result
}

func validEditableArtifactName(name, kind string, archive bool) bool {
	if name == "" || len(name) > 240 || name == "." || name == ".." || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return false
	}
	for _, char := range name {
		if char < 32 || strings.ContainsRune(`<>:"/\\|?*`, char) {
			return false
		}
	}
	base := strings.ToUpper(strings.SplitN(name, ".", 2)[0])
	switch base {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return false
	}
	extension := strings.ToLower(filepath.Ext(name))
	if archive {
		return extension == ".zip"
	}
	if kind == "psd" {
		return extension == ".psd"
	}
	return extension == ".ppt" || extension == ".pptx"
}

func saveEditableArtifact(directory, name string, data []byte) error {
	temporary, err := os.CreateTemp(directory, ".export-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, filepath.Join(directory, name))
}

func publishEditableArtifacts(root, kind, storageID, primaryName, archiveName string, primary, archive []byte) error {
	parent := filepath.Join(root, "files", kind)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".export-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := saveEditableArtifact(staging, primaryName, primary); err != nil {
		return err
	}
	if err := saveEditableArtifact(staging, archiveName, archive); err != nil {
		return err
	}
	// 仅在两个文件均已持久化后发布目录，避免下载到半成品。
	return os.Rename(staging, filepath.Join(parent, storageID))
}

func downloadEditableArtifact(ctx context.Context, client *http.Client, link string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Minute}
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("下载可编辑文件失败：HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("可编辑文件超过大小限制")
	}
	if len(data) == 0 {
		return nil, errors.New("上游返回空的可编辑文件")
	}
	return data, nil
}

// downloadEditableArtifactWithFallback 兼容部分 OpenAI 兼容上游返回的不可达
// 外部文件域名：先按上游给出的签名 URL 下载，失败后仅使用受信任上游的
// scheme/host 加原始路径重试，不接受用户输入的替代主机。
func downloadEditableArtifactWithFallback(ctx context.Context, client *http.Client, link, trustedBaseURL string, limit int64) ([]byte, error) {
	data, err := downloadEditableArtifact(ctx, client, link, limit)
	if err == nil {
		return data, nil
	}

	original, parseErr := url.Parse(link)
	trusted, trustedErr := url.Parse(strings.TrimRight(strings.TrimSpace(trustedBaseURL), "/"))
	if parseErr != nil || trustedErr != nil || original.Hostname() == "" || trusted.Hostname() == "" || original.User != nil || original.Path == "" {
		return nil, err
	}
	if strings.EqualFold(original.Hostname(), trusted.Hostname()) {
		return nil, err
	}
	fallback := &url.URL{Scheme: trusted.Scheme, Host: trusted.Host, Path: original.Path, RawQuery: original.RawQuery}
	data, fallbackErr := downloadEditableArtifact(ctx, client, fallback.String(), limit)
	if fallbackErr != nil {
		return nil, fmt.Errorf("原始地址下载失败：%v；受信任上游重试失败：%w", err, fallbackErr)
	}
	return data, nil
}

func (h *Handler) runEditableTask(ctx context.Context, store *admin.Store, task map[string]any) {
	prompt := fmt.Sprint(task["prompt"])
	kind := fmt.Sprint(task["kind"])
	if kind == "psd" && len(editableBase64Images(task)) == 0 {
		task["status"] = "error"
		task["error"] = "base64_images is empty"
		return
	}
	if os.Getenv("CHATGPT2API_GO_UPSTREAM_BASE_URL") == "" {
		if accounts, listErr := store.ListUpstreamAccounts(); listErr == nil {
			for _, account := range accounts {
				if ctx.Err() != nil {
					break
				}
				status := fmt.Sprint(account.Data["status"])
				if status == "禁用" || status == "异常" {
					continue
				}
				if base := strings.TrimSpace(fmt.Sprint(account.Data["base_url"])); base != "" && base != "<nil>" {
					continue
				}
				chatBase := strings.TrimSpace(fmt.Sprint(account.Data["chatgpt_base_url"]))
				if chatBase == "" || chatBase == "<nil>" {
					chatBase = strings.TrimSpace(os.Getenv("CHATGPT2API_GO_CHATGPT_BASE_URL"))
				}
				if chatBase == "" {
					chatBase = "https://chatgpt.com"
				}
				client := store.HTTPClientForAccount(&account, 20*time.Minute, false)
				chatClient := chatgpt.NewClient(chatBase, account.AccessToken, account.Data, client)
				cookie, userAgent := store.ProxyClearanceForTarget(chatBase)
				chatClient.ClearanceCookie = cookie
				chatClient.ClearanceUserAgent = userAgent
				result, err := chatClient.RunEditableFile(ctx, prompt, kind, editableBase64Images(task))
				if err != nil {
					continue
				}
				primaryName := filepath.Base(result.PrimaryName)
				if primaryName == "" || primaryName == "." {
					primaryName = "output.pptx"
					if kind == "psd" {
						primaryName = "output.psd"
					}
				}
				archiveName := filepath.Base(result.ArchiveName)
				if archiveName == "" || archiveName == "." {
					archiveName = "output.zip"
				}
				if len(result.PrimaryData) == 0 || len(result.ArchiveData) == 0 || !validEditableArtifactName(primaryName, kind, false) || !validEditableArtifactName(archiveName, kind, true) {
					continue
				}
				storageID := textValue(task["storage_id"])
				if err := publishEditableArtifacts(store.DataDirectory(), kind, storageID, primaryName, archiveName, result.PrimaryData, result.ArchiveData); err != nil {
					task["status"] = "error"
					task["error"] = "发布可编辑文件失败"
					return
				}
				task["status"] = "success"
				task["result"] = map[string]any{"conversation_id": result.ConversationID, "primary_url": "/files/" + kind + "/" + storageID + "/" + url.PathEscape(primaryName), "zip_url": "/files/" + kind + "/" + storageID + "/" + url.PathEscape(archiveName)}
				return
			}
		}
	}
	body, _ := json.Marshal(map[string]any{"model": "auto", "input": promptWithGlobalSystem(prompt, h.globalSystemPrompt())})
	response, target, err := h.forwardWithFailover(ctx, http.MethodPost, "/responses", body, "application/json", false)
	if err == nil {
		text := string(response.Body)
		primary := ""
		archive := ""
		extension := ".pptx"
		if kind == "psd" {
			extension = ".psd"
		}
		for _, link := range urlPattern.FindAllString(text, -1) {
			link = strings.TrimRight(link, ".,);]\"'")
			parsed, parseErr := url.Parse(link)
			if parseErr != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
				continue
			}
			lower := strings.ToLower(parsed.Path)
			if strings.HasSuffix(lower, extension) || strings.HasSuffix(lower, ".ppt") && kind == "ppt" {
				if primary == "" {
					primary = link
				}
			}
			if strings.HasSuffix(lower, ".zip") && archive == "" {
				archive = link
			}
		}
		if primary != "" && archive != "" {
			primaryName := filepath.Base(mustURLPath(primary))
			archiveName := filepath.Base(mustURLPath(archive))
			if primaryName == "." || primaryName == "" {
				primaryName = "output" + extension
			}
			if archiveName == "." || archiveName == "" {
				archiveName = "output.zip"
			}
			if !validEditableArtifactName(primaryName, kind, false) || !validEditableArtifactName(archiveName, kind, true) {
				task["status"] = "error"
				task["error"] = "上游文件名无效"
				return
			}
			primaryData, primaryErr := downloadEditableArtifactWithFallback(ctx, target.Client, primary, target.BaseURL, 100<<20)
			archiveData, archiveErr := downloadEditableArtifactWithFallback(ctx, target.Client, archive, target.BaseURL, 100<<20)
			if primaryErr != nil || archiveErr != nil {
				task["status"] = "error"
				task["error"] = "下载上游可编辑文件失败"
				return
			}
			storageID := textValue(task["storage_id"])
			if err := publishEditableArtifacts(store.DataDirectory(), kind, storageID, primaryName, archiveName, primaryData, archiveData); err != nil {
				task["status"] = "error"
				task["error"] = "发布可编辑文件失败"
				return
			}
			conversationID := fmt.Sprint(task["id"])
			var parsed map[string]any
			if json.Unmarshal(response.Body, &parsed) == nil {
				if id := fmt.Sprint(parsed["id"]); id != "" && id != "<nil>" {
					conversationID = id
				}
			}
			task["status"] = "success"
			task["result"] = map[string]any{"conversation_id": conversationID, "primary_url": "/files/" + kind + "/" + storageID + "/" + url.PathEscape(primaryName), "zip_url": "/files/" + kind + "/" + storageID + "/" + url.PathEscape(archiveName)}
			return
		}
	}
	message := "上游未返回可下载的可编辑文件"
	if err != nil {
		message = err.Error()
	}
	task["status"] = "error"
	task["error"] = message
}

func mustURLPath(value string) string {
	parsed, err := url.Parse(value)
	if err != nil {
		return ""
	}
	return parsed.Path
}
func (h *Handler) serveEditableGeneration(w http.ResponseWriter, r *http.Request, kind string) {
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
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "任务存储不可用")
		return
	}
	var input struct {
		Prompt       string   `json:"prompt"`
		Base64Images []string `json:"base64_images"`
		ClientTaskID string   `json:"client_task_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&input); err != nil || strings.TrimSpace(input.Prompt) == "" {
		writeError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	if !h.checkRequestContent(w, input.Prompt) {
		return
	}
	if !h.checkUserAPIModel(w, identity, "auto", "chat") {
		return
	}
	task, err := h.createEditableTask(store, identity, kind, input.Prompt, input.ClientTaskID, input.Base64Images)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errEditableTasksBusy) {
			status = http.StatusTooManyRequests
		} else if errors.Is(err, errEditableTasksClosed) {
			status = http.StatusServiceUnavailable
		} else if errors.Is(err, admin.ErrEditableTaskOwnerConflict) {
			status = http.StatusConflict
		} else if errors.Is(err, errEditableTaskIDInvalid) {
			status = http.StatusBadRequest
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, editableTaskView(task))
}
func (h *Handler) serveEditableTaskByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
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
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "任务存储不可用")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/editable-file-tasks/")
	task, err := store.GetEditableTask(id)
	if err != nil || fmt.Sprint(task["owner_id"]) != ownerFor(identity) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	deleted, err := store.DeleteEditableTask(id)
	if err != nil {
		if errors.Is(err, admin.ErrEditableTaskNotTerminal) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "删除任务失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task_id": id, "deleted": deleted})
}
func (h *Handler) serveFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	relative := strings.TrimPrefix(r.URL.Path, "/files/")
	parts := strings.Split(relative, "/")
	if len(parts) != 3 || (parts[0] != "ppt" && parts[0] != "psd") || !strings.HasPrefix(parts[1], "asset-") || !validEditableTaskID(parts[1]) || (!validEditableArtifactName(parts[2], parts[0], false) && !validEditableArtifactName(parts[2], parts[0], true)) {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	root := filepath.Join(store.DataDirectory(), "files")
	full := filepath.Join(root, filepath.FromSlash(relative))
	cleanRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	cleanFull, err := filepath.EvalSymlinks(full)
	if err != nil {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	resolved, err := filepath.Rel(cleanRoot, cleanFull)
	if err != nil || resolved == ".." || strings.HasPrefix(resolved, ".."+string(filepath.Separator)) || filepath.IsAbs(resolved) {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	if stat, err := os.Stat(cleanFull); err != nil || !stat.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(cleanFull)}))
	http.ServeFile(w, r, cleanFull)
}
