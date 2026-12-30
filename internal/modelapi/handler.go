package modelapi

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"chatgptapi/internal/admin"
	"chatgptapi/internal/logging"
)

func writeCompleteResponse(w http.ResponseWriter, status int, contentType string, body []byte) error {
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(status)
	written, err := w.Write(body)
	if err != nil {
		return err
	}
	if written != len(body) {
		return io.ErrShortWrite
	}
	return nil
}

func writeCompleteImageResponse(w http.ResponseWriter, status int, contentType string, body *imageResponsePayload) error {
	if body == nil {
		return errors.New("图片响应内容为空")
	}
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(body.Size(), 10))
	w.WriteHeader(status)
	return body.WriteTo(w)
}

func writeCompleteJSONResponse(w http.ResponseWriter, status int, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeCompleteResponse(w, status, "application/json; charset=utf-8", body)
}

type Handler struct {
	apiKey              string
	response            []byte
	models              []string
	keyValidator        func(string) bool
	store               *admin.Store
	mu                  sync.RWMutex
	cacheMu             sync.Mutex
	cache               map[string]cacheEntry
	cacheBytes          int64
	cacheDone           chan struct{}
	inflightCacheMu     sync.Mutex
	inflightCacheCalls  map[string]*cacheInflight
	editableTaskSlots   chan struct{}
	editableTaskQueue   chan editableTaskJob
	editableTaskMu      sync.Mutex
	editableTaskClosed  bool
	editableTaskWorkers sync.WaitGroup
	editableTaskContext context.Context
	editableTaskCancel  context.CancelFunc
	editableTaskDone    chan struct{}
	requestLimiter      *admin.RequestLimiter
	modelCatalogMu      sync.RWMutex
	modelCatalogRefresh sync.Mutex
	modelCatalog        apiModelCatalogCache
}

type apiModelCatalogCache struct {
	chat         map[string]struct{}
	image        map[string]struct{}
	defaultChat  string
	defaultImage string
	loadedAt     time.Time
}

const apiModelCatalogCacheTTL = 30 * time.Minute

type editableTaskJob struct {
	store   *admin.Store
	task    map[string]any
	release func()
}
type modelList struct {
	Object string      `json:"object"`
	Data   []modelItem `json:"data"`
}
type modelItem struct {
	ID         string `json:"id"`
	Object     string `json:"object"`
	Created    int    `json:"created"`
	OwnedBy    string `json:"owned_by"`
	Permission []any  `json:"permission"`
	Root       string `json:"root"`
	Parent     any    `json:"parent"`
}

func New(apiKey string, models []string) (*Handler, error) {
	if apiKey == "" {
		return nil, errors.New("API Key 不能为空")
	}
	normalized, err := normalizeModels(models)
	if err != nil {
		return nil, err
	}
	workers := positiveEnvInt("CHATGPT2API_EDITABLE_FILE_TASK_WORKERS", 2)
	queueSize := positiveEnvInt("CHATGPT2API_EDITABLE_FILE_TASK_QUEUE_SIZE", 8)
	capacity := workers + queueSize
	taskContext, cancelTasks := context.WithCancel(context.Background())
	h := &Handler{apiKey: apiKey, models: normalized, editableTaskSlots: make(chan struct{}, capacity), editableTaskQueue: make(chan editableTaskJob, capacity), editableTaskContext: taskContext, editableTaskCancel: cancelTasks, editableTaskDone: make(chan struct{}), inflightCacheCalls: map[string]*cacheInflight{}}
	if err := h.rebuildModels(); err != nil {
		cancelTasks()
		return nil, err
	}
	h.cacheDone = make(chan struct{})
	go h.cleanProtocolCache(taskContext)
	h.editableTaskWorkers.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go h.runEditableTaskWorker()
	}
	go func() {
		h.editableTaskWorkers.Wait()
		close(h.editableTaskDone)
	}()
	return h, nil
}

func (h *Handler) SetRequestLimiter(limiter *admin.RequestLimiter) {
	h.mu.Lock()
	h.requestLimiter = limiter
	h.mu.Unlock()
}

func normalizeModels(models []string) ([]string, error) {
	normalized := []string{}
	seen := map[string]bool{}
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			return nil, errors.New("模型名称不能为空")
		}
		if !seen[model] {
			seen[model] = true
			normalized = append(normalized, model)
		}
	}
	if len(normalized) == 0 {
		return nil, errors.New("模型列表不能为空")
	}
	return normalized, nil
}

func positiveEnvInt(name string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value < 1 {
		return fallback
	}
	return value
}

func (h *Handler) runEditableTaskWorker() {
	defer h.editableTaskWorkers.Done()
	for job := range h.editableTaskQueue {
		func() {
			defer func() {
				job.release()
				<-h.editableTaskSlots
			}()
			if h.editableTaskContext.Err() != nil {
				job.task["status"] = "error"
				job.task["error"] = "服务停止，排队文件任务已取消"
			} else {
				job.task["status"] = "running"
				job.task["started_at"] = nowRFC3339()
				if err := job.store.SaveEditableTask(job.task); err != nil {
					logging.Errorf("保存可编辑文件任务运行状态失败：%v", err)
					return
				}
				ctx, cancel := context.WithTimeout(h.editableTaskContext, 20*time.Minute)
				h.runEditableTask(ctx, job.store, job.task)
				cancel()
			}
			job.task["ended_at"] = nowRFC3339()
			// 输入仅执行时需要，终态不再保留大体积图片及提示词。
			delete(job.task, "base64_images")
			delete(job.task, "prompt")
			if err := job.store.SaveEditableTask(job.task); err != nil {
				logging.Errorf("保存可编辑文件任务结束状态失败：%v", err)
			}
		}()
	}
}

// Shutdown 停止接收任务、取消上游请求，并等待已接收任务释放资源。
func (h *Handler) Shutdown(ctx context.Context) error {
	h.editableTaskMu.Lock()
	if !h.editableTaskClosed {
		h.editableTaskClosed = true
		h.editableTaskCancel()
		close(h.editableTaskQueue)
	}
	h.editableTaskMu.Unlock()
	select {
	case <-h.editableTaskDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-h.cacheDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (h *Handler) SetKeyValidator(validator func(string) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.keyValidator = validator
}
func (h *Handler) SetStore(store *admin.Store) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.store = store
	if store != nil {
		if models := store.APIModels(); len(models) > 0 {
			h.models = models
			_ = h.rebuildModels()
		}
		_ = h.refreshAPIModelCatalog(store, true)
	}
}

func (h *Handler) refreshAPIModelCatalog(store *admin.Store, force bool) error {
	if store == nil {
		return nil
	}
	h.modelCatalogRefresh.Lock()
	defer h.modelCatalogRefresh.Unlock()
	if !force {
		h.modelCatalogMu.RLock()
		fresh := !h.modelCatalog.loadedAt.IsZero() && time.Since(h.modelCatalog.loadedAt) < apiModelCatalogCacheTTL
		h.modelCatalogMu.RUnlock()
		if fresh {
			return nil
		}
	}
	chat, image, defaultChat, defaultImage, err := store.APIModelCatalog()
	if err != nil {
		return err
	}
	cache := apiModelCatalogCache{
		chat:         make(map[string]struct{}, len(chat)),
		image:        make(map[string]struct{}, len(image)),
		defaultChat:  defaultChat,
		defaultImage: defaultImage,
		loadedAt:     time.Now(),
	}
	for _, model := range chat {
		cache.chat[strings.TrimSpace(model)] = struct{}{}
	}
	for _, model := range image {
		cache.image[strings.TrimSpace(model)] = struct{}{}
	}
	h.modelCatalogMu.Lock()
	h.modelCatalog = cache
	h.modelCatalogMu.Unlock()
	return nil
}

func (h *Handler) apiModelEnabled(model, kind string) (bool, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return false, nil
	}
	h.modelCatalogMu.RLock()
	cache := h.modelCatalog
	if !cache.loadedAt.IsZero() && time.Since(cache.loadedAt) < apiModelCatalogCacheTTL {
		_, chatEnabled := cache.chat[model]
		_, imageEnabled := cache.image[model]
		h.modelCatalogMu.RUnlock()
		if kind == "image" {
			return imageEnabled, nil
		}
		return chatEnabled, nil
	}
	h.modelCatalogMu.RUnlock()

	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return false, errors.New("系统模型目录未初始化")
	}
	if err := h.refreshAPIModelCatalog(store, false); err != nil {
		return false, err
	}
	h.modelCatalogMu.RLock()
	defer h.modelCatalogMu.RUnlock()
	if kind == "image" {
		_, ok := h.modelCatalog.image[model]
		return ok, nil
	}
	_, ok := h.modelCatalog.chat[model]
	return ok, nil
}

func (h *Handler) defaultAPIModel(kind string) (string, error) {
	h.modelCatalogMu.RLock()
	cache := h.modelCatalog
	if !cache.loadedAt.IsZero() && time.Since(cache.loadedAt) < apiModelCatalogCacheTTL {
		model := cache.defaultChat
		if kind == "image" {
			model = cache.defaultImage
		}
		h.modelCatalogMu.RUnlock()
		if model == "" {
			return "", errors.New("系统未启用可用模型")
		}
		return model, nil
	}
	h.modelCatalogMu.RUnlock()
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return "", errors.New("系统模型目录未初始化")
	}
	if err := h.refreshAPIModelCatalog(store, false); err != nil {
		return "", err
	}
	h.modelCatalogMu.RLock()
	defer h.modelCatalogMu.RUnlock()
	model := h.modelCatalog.defaultChat
	if kind == "image" {
		model = h.modelCatalog.defaultImage
	}
	if model == "" {
		return "", errors.New("系统未启用可用模型")
	}
	return model, nil
}

func (h *Handler) requireAPIModel(w http.ResponseWriter, model, kind string) bool {
	enabled, err := h.apiModelEnabled(model, kind)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取系统启用模型失败")
		return false
	}
	if enabled {
		return true
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"message": "不支持该模型！", "type": "invalid_request_error", "param": "model", "code": "unsupported_model",
	}})
	return false
}

// checkUserAPIModel 校验模型目录和 User Key 能力，避免工作台入口绕过模型限制。
func (h *Handler) checkUserAPIModel(w http.ResponseWriter, identity requestIdentity, model, kind string) bool {
	model = strings.TrimSpace(model)
	if !identity.Admin {
		if kind == "image" && !identity.Key.AllowImage {
			writeError(w, http.StatusForbidden, "当前密钥不支持画图")
			return false
		}
		if kind == "chat" && !identity.Key.AllowChat {
			writeError(w, http.StatusForbidden, "当前密钥不支持对话")
			return false
		}
	}
	if model == "" || strings.EqualFold(model, "auto") {
		if _, err := h.defaultAPIModel(kind); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "不支持该模型！", "type": "invalid_request_error", "param": "model", "code": "unsupported_model"}})
			return false
		}
		return true
	}
	enabled, err := h.apiModelEnabled(model, kind)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取系统启用模型失败")
		return false
	}
	if !enabled {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "不支持该模型！", "type": "invalid_request_error", "param": "model", "code": "unsupported_model"}})
		return false
	}
	return true
}

func (h *Handler) rebuildModels() error {
	encoded, err := marshalModelList(h.models)
	if err != nil {
		return err
	}
	h.response = encoded
	return nil
}

func marshalModelList(models []string) ([]byte, error) {
	data := make([]modelItem, 0, len(models))
	for _, model := range models {
		data = append(data, modelItem{ID: model, Object: "model", Created: 0, OwnedBy: "chatgpt2api", Permission: []any{}, Root: model, Parent: nil})
	}
	return json.Marshal(modelList{Object: "list", Data: data})
}

func (h *Handler) ReplaceModels(models []string) error {
	normalized, err := normalizeModels(models)
	if err != nil {
		return err
	}
	response, err := marshalModelList(normalized)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.models = normalized
	h.response = response
	h.mu.Unlock()
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if err := h.refreshAPIModelCatalog(store, true); err != nil {
		h.modelCatalogMu.Lock()
		h.modelCatalog = apiModelCatalogCache{}
		h.modelCatalogMu.Unlock()
		logging.Errorf("公开 API 模型目录刷新失败：%v", err)
	}
	return nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, x-api-key, anthropic-version")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if kind, required := requestConcurrencyKind(r.Method, r.URL.Path); required {
		admission, status, message, ok := h.admitRequestConcurrency(r, kind)
		if !ok {
			writeError(w, status, message)
			return
		}
		if admission != nil {
			r = r.WithContext(context.WithValue(r.Context(), requestAdmissionContextKey{}, admission))
			defer admission.releaseOnce()
		}
	}
	if strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/files/") {
		h.mu.RLock()
		limiter := h.requestLimiter
		h.mu.RUnlock()
		if limiter == nil {
			limiter = admin.NewRequestLimiter(h.store)
		}
		release, ok := limiter.Acquire(r.Context())
		if !ok {
			if r.Context().Err() == nil {
				w.Header().Set("Retry-After", "1")
				writeError(w, http.StatusServiceUnavailable, limiter.BusyMessage())
			}
			return
		}
		defer release()
	}
	switch r.URL.Path {
	case "/healthz":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case "/v1/models":
		h.serveModels(w, r)
	case "/v1/chat/completions":
		h.serveChat(w, r)
	case "/v1/responses":
		h.serveResponses(w, r)
	case "/v1/messages":
		h.serveMessages(w, r)
	case "/v1/search":
		h.serveSearch(w, r)
	case "/v1/images/generations":
		h.serveImageGenerations(w, r)
	case "/v1/images/edits":
		h.serveImageEdits(w, r)
	case "/v1/attachments":
		h.serveAttachments(w, r)
	case "/v1/editable-file-tasks":
		h.serveEditableTasks(w, r)
	case "/v1/ppt/generations":
		h.serveEditableGeneration(w, r, "ppt")
	case "/v1/psd/generations":
		h.serveEditableGeneration(w, r, "psd")
	default:
		if strings.HasPrefix(r.URL.Path, "/v1/editable-file-tasks/") {
			h.serveEditableTaskByID(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/files/") {
			h.serveFile(w, r)
			return
		}
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (h *Handler) serveModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, _, ok, _ := h.authenticate(r, "models"); !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	h.mu.RLock()
	response := h.response
	h.mu.RUnlock()
	_, _ = w.Write(response)
}
func (h *Handler) validKey(key string) bool {
	if equalSecret(key, h.apiKey) {
		return true
	}
	h.mu.RLock()
	validator := h.keyValidator
	h.mu.RUnlock()
	return validator != nil && validator(key)
}

func equalSecret(candidate, expected string) bool {
	return len(candidate) == len(expected) && subtle.ConstantTimeCompare([]byte(candidate), []byte(expected)) == 1
}

type requestIdentity struct {
	Admin     bool
	Key       admin.ManagedUserKey
	admission *requestAdmission
}

type requestAdmissionContextKey struct{}

type requestAdmission struct {
	kind     string
	identity requestIdentity
	release  func()
	once     sync.Once
}

func (admission *requestAdmission) releaseOnce() {
	if admission == nil {
		return
	}
	admission.once.Do(func() {
		if admission.release != nil {
			admission.release()
		}
	})
}

func requestConcurrencyKind(method, path string) (string, bool) {
	if method != http.MethodPost {
		return "", false
	}
	switch path {
	case "/v1/chat/completions", "/v1/responses", "/v1/messages":
		return "chat", true
	case "/v1/images/generations", "/v1/images/edits":
		return "image", true
	default:
		return "", false
	}
}

func (h *Handler) admitRequestConcurrency(r *http.Request, kind string) (*requestAdmission, int, string, bool) {
	identity, status, ok, message := h.authenticate(r, kind)
	if !ok {
		return nil, status, message, false
	}
	admission := &requestAdmission{kind: kind, identity: identity}
	if !identity.Admin && identity.Key.ID != "" && identity.Key.ConcurrencyLimit > 0 {
		h.mu.RLock()
		store := h.store
		h.mu.RUnlock()
		if store != nil {
			release, acquired := store.TryAcquireUserKeyConcurrency(identity.Key.ID, identity.Key.ConcurrencyLimit)
			if !acquired {
				return nil, http.StatusTooManyRequests, admin.ErrUserKeyConcurrencyLimit.Error(), false
			}
			admission.release = release
		}
	}
	admission.identity.admission = admission
	return admission, 0, "", true
}

func (h *Handler) authenticate(r *http.Request, kind string) (requestIdentity, int, bool, string) {
	if admission, ok := r.Context().Value(requestAdmissionContextKey{}).(*requestAdmission); ok && admission != nil && admission.kind == kind {
		return admission.identity, 0, true, ""
	}
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	// Anthropic 客户端允许通过 x-api-key 调用 Messages；与 Python 路由保持一致。
	if authorization == "" && r.URL.Path == "/v1/messages" {
		if key := strings.TrimSpace(r.Header.Get("x-api-key")); key != "" {
			authorization = "Bearer " + key
		}
	}
	if len(authorization) < 7 || !strings.EqualFold(authorization[:7], "Bearer ") {
		return requestIdentity{}, http.StatusUnauthorized, false, "unauthorized"
	}
	key := strings.TrimSpace(authorization[7:])
	if equalSecret(key, h.apiKey) {
		return requestIdentity{Admin: true}, 0, true, ""
	}
	h.mu.RLock()
	store := h.store
	validator := h.keyValidator
	h.mu.RUnlock()
	if store != nil {
		if allowed, retryAfter := store.AuthAttemptAllowed(r.RemoteAddr); !allowed {
			return requestIdentity{}, http.StatusTooManyRequests, false, "认证尝试过于频繁，请稍后再试（" + strconv.Itoa(admin.AuthRetryAfterSeconds(retryAfter)) + " 秒后重试）"
		}
		identity, err := store.AuthorizeUserKey(key, kind)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				store.RecordAuthFailure(r.RemoteAddr)
			}
			if errors.Is(err, admin.ErrUserKeyQuotaExhausted) || errors.Is(err, admin.ErrUserKeyImageCooldown) {
				return requestIdentity{}, http.StatusTooManyRequests, false, err.Error()
			}
			return requestIdentity{}, http.StatusForbidden, false, err.Error()
		}
		store.ClearAuthFailures(r.RemoteAddr)
		return requestIdentity{Key: identity}, 0, true, ""
	}
	if validator != nil && validator(key) {
		return requestIdentity{}, 0, true, ""
	}
	return requestIdentity{}, http.StatusUnauthorized, false, "unauthorized"
}
func writeError(w http.ResponseWriter, status int, message string) {
	if status == http.StatusConflict || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError {
		message = publicProtocolErrorMessage(status, "", message, nil)
	} else {
		message = admin.SanitizeDiagnosticText(message)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": message, "type": "invalid_request_error", "param": nil, "code": nil}})
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// appendUserKeyPolicyNotice 在官方违规响应后追加本地用户密钥冷却提示。
// 查询发生在策略结算之后，不会占用新的并发、额度或任务槽位。
func (h *Handler) appendUserKeyPolicyNotice(identity requestIdentity, message string) string {
	if identity.Admin || identity.Key.ID == "" {
		return message
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return message
	}
	notice := store.UserKeyPolicyNotice(identity.Key.ID)
	if notice == "" || strings.Contains(message, notice) {
		return message
	}
	if strings.TrimSpace(message) == "" {
		return notice
	}
	return message + "\n\n" + notice
}

// appendPolicyNoticeToJSONResponse 将本地违规冷却提示追加到非流式 JSON 响应正文。
func appendPolicyNoticeToJSONResponse(body []byte, notice string, responseKind string) []byte {
	if strings.TrimSpace(notice) == "" {
		return body
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return body
	}
	appendText := func(value string) string {
		if strings.Contains(value, notice) {
			return value
		}
		if strings.TrimSpace(value) == "" {
			return notice
		}
		return value + "\n\n" + notice
	}
	switch responseKind {
	case "chat":
		if choices, ok := payload["choices"].([]any); ok && len(choices) > 0 {
			if choice, ok := choices[0].(map[string]any); ok {
				if message, ok := choice["message"].(map[string]any); ok {
					if content, ok := message["content"].(string); ok {
						message["content"] = appendText(content)
					}
				}
			}
		}
	case "responses":
		if output, ok := payload["output"].([]any); ok {
			for _, raw := range output {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				content, ok := item["content"].([]any)
				if !ok {
					continue
				}
				for _, rawPart := range content {
					part, ok := rawPart.(map[string]any)
					if ok {
						if text, ok := part["text"].(string); ok {
							part["text"] = appendText(text)
						}
					}
				}
			}
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return encoded
}
func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339Nano) }
