package admin

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"chatgptapi/internal/logging"
)

// 包含 Vue 构建生成的下划线开头模块，避免默认目录嵌入规则漏掉依赖。
//
//go:embed all:web_dist
var webAssets embed.FS

type Handler struct {
	store                   *Store
	requestLimiter          *RequestLimiter
	adminKey                string
	startedAt               time.Time
	updateModel             func([]string) error
	progressMu              sync.RWMutex
	progress                map[string]map[string]any
	progressAt              map[string]time.Time
	oauthMu                 sync.Mutex
	oauth                   map[string]oauthSession
	releaseMu               sync.Mutex
	releaseCache            map[string]any
	releaseAt               time.Time
	updateMu                sync.Mutex
	updateTask              map[string]any
	imageTaskQueue          chan func()
	imageTaskMu             sync.Mutex
	imageTaskClosed         bool
	imageTaskWorkers        sync.WaitGroup
	imageTaskSlotMu         sync.Mutex
	imageTaskSlotUsed       int
	imageTaskSlotChanged    chan struct{}
	imageTaskRunMu          sync.Mutex
	imageTaskRunning        int
	imageTaskRunChanged     chan struct{}
	imageTaskContext        context.Context
	accountProcessingMu     sync.Mutex
	accountProcessingCond   *sync.Cond
	accountProcessingActive int
	dashboardMetricsMu      sync.Mutex
	dashboardMetricsAt      time.Time
	dashboardRanges         map[string]dashboardRange
	dashboardTotals         [3]int
}

func NewHandler(store *Store, adminKey string, updateModels func([]string) error) *Handler {
	handler := &Handler{
		store: store, adminKey: adminKey, startedAt: time.Now(), updateModel: updateModels,
		requestLimiter: NewRequestLimiter(store),
		progress:       map[string]map[string]any{}, progressAt: map[string]time.Time{}, oauth: map[string]oauthSession{},
		imageTaskQueue: make(chan func(), 1088), imageTaskRunChanged: make(chan struct{}), imageTaskSlotChanged: make(chan struct{}),
		imageTaskContext: context.Background(),
	}
	handler.accountProcessingCond = sync.NewCond(&handler.accountProcessingMu)
	for worker := 0; worker < 256; worker++ {
		handler.imageTaskWorkers.Add(1)
		go func() {
			defer handler.imageTaskWorkers.Done()
			for task := range handler.imageTaskQueue {
				if !handler.acquireImageTaskWorker() {
					return
				}
				task()
				handler.releaseImageTaskWorker()
			}
		}()
	}
	return handler
}

func (h *Handler) SetRequestLimiter(limiter *RequestLimiter) {
	if limiter != nil {
		h.requestLimiter = limiter
	}
}

func (h *Handler) notifyRequestLimiterSettingsChanged() {
	if h != nil && h.requestLimiter != nil {
		h.requestLimiter.NotifySettingsChanged()
	}
}

func (h *Handler) notifyImageTaskSettingsChanged() {
	if h == nil {
		return
	}
	h.imageTaskRunMu.Lock()
	close(h.imageTaskRunChanged)
	h.imageTaskRunChanged = make(chan struct{})
	h.imageTaskRunMu.Unlock()
	h.imageTaskSlotMu.Lock()
	close(h.imageTaskSlotChanged)
	h.imageTaskSlotChanged = make(chan struct{})
	h.imageTaskSlotMu.Unlock()
}

func (h *Handler) imageTaskRuntimeSnapshot() (active, queued int) {
	if h == nil {
		return 0, 0
	}
	h.imageTaskSlotMu.Lock()
	accepted := h.imageTaskSlotUsed
	h.imageTaskSlotMu.Unlock()
	h.imageTaskRunMu.Lock()
	active = h.imageTaskRunning
	h.imageTaskRunMu.Unlock()
	queued = max(0, accepted-active)
	return active, queued
}

func imageTaskWorkersSetting(store *Store) int {
	if store != nil {
		if value := toInt(store.PublicSettings()["image_task_workers"], 16); value >= 1 {
			return min(value, 256)
		}
	}
	return positiveEnvInt("CHATGPT2API_IMAGE_TASK_WORKERS", 16)
}

func imageTaskQueueSizeSetting(store *Store) int {
	if store != nil {
		if value := toInt(store.PublicSettings()["image_task_queue_size"], 256); value >= 1 {
			return min(value, 1024)
		}
	}
	return positiveEnvInt("CHATGPT2API_IMAGE_TASK_QUEUE_SIZE", 256)
}

func (h *Handler) acquireImageTaskWorker() bool {
	for {
		limit := imageTaskWorkersSetting(h.store)
		h.imageTaskMu.Lock()
		closed := h.imageTaskClosed
		h.imageTaskMu.Unlock()
		h.imageTaskRunMu.Lock()
		if closed {
			h.imageTaskRunMu.Unlock()
			return false
		}
		if h.imageTaskRunning < limit {
			h.imageTaskRunning++
			h.imageTaskRunMu.Unlock()
			return true
		}
		changed := h.imageTaskRunChanged
		h.imageTaskRunMu.Unlock()
		<-changed
	}
}

func (h *Handler) releaseImageTaskWorker() {
	h.imageTaskRunMu.Lock()
	if h.imageTaskRunning > 0 {
		h.imageTaskRunning--
	}
	close(h.imageTaskRunChanged)
	h.imageTaskRunChanged = make(chan struct{})
	h.imageTaskRunMu.Unlock()
}

// acquireAccountProcessingSlot 按当前配置动态限制账号维护请求。
// 设置变更时会广播唤醒等待者，降低容量只影响新进入的操作，已运行操作正常收尾。
func (h *Handler) acquireAccountProcessingSlot() func() {
	h.accountProcessingMu.Lock()
	for {
		limit := 30
		if h.store != nil {
			limit = toInt(h.store.PublicSettings()["account_processing_concurrency"], 30)
		}
		if limit < 1 {
			limit = 1
		}
		if limit > 100 {
			limit = 100
		}
		if h.accountProcessingActive < limit {
			h.accountProcessingActive++
			h.accountProcessingMu.Unlock()
			return func() {
				h.accountProcessingMu.Lock()
				h.accountProcessingActive--
				h.accountProcessingCond.Broadcast()
				h.accountProcessingMu.Unlock()
			}
		}
		h.accountProcessingCond.Wait()
	}
}

func (h *Handler) notifyAccountProcessingSettingsChanged() {
	h.accountProcessingMu.Lock()
	h.accountProcessingCond.Broadcast()
	h.accountProcessingMu.Unlock()
}

func (h *Handler) taskContext() context.Context {
	h.imageTaskMu.Lock()
	defer h.imageTaskMu.Unlock()
	return h.imageTaskContext
}

func positiveEnvInt(name string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value < 1 {
		return fallback
	}
	return value
}

func (h *Handler) enqueueImageTask(task func()) {
	h.imageTaskMu.Lock()
	defer h.imageTaskMu.Unlock()
	if !h.imageTaskClosed {
		h.imageTaskQueue <- task
	}
}

func (h *Handler) closeImageTaskQueue() <-chan struct{} {
	done := make(chan struct{})
	h.imageTaskMu.Lock()
	if !h.imageTaskClosed {
		h.imageTaskClosed = true
		close(h.imageTaskQueue)
	}
	h.imageTaskMu.Unlock()
	h.notifyImageTaskSettingsChanged()
	go func() {
		h.imageTaskWorkers.Wait()
		close(done)
	}()
	return done
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/auth/") {
		release, ok := h.requestLimiter.Acquire(r.Context())
		if !ok {
			if r.Context().Err() == nil {
				w.Header().Set("Retry-After", "1")
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": h.requestLimiter.BusyMessage()})
			}
			return
		}
		defer release()
	}
	switch {
	case strings.HasPrefix(path, "/api/auth/users"):
		h.serveManagedUserKeys(w, r)
	case strings.HasPrefix(path, "/api/account-groups"):
		h.serveAccountGroups(w, r)
	case strings.HasPrefix(path, "/api/accounts"):
		h.serveAccountsV2(w, r)
	case path == "/api/cpa/pools" || strings.HasPrefix(path, "/api/cpa/pools/") || path == "/api/sub2api/servers" || strings.HasPrefix(path, "/api/sub2api/servers/"):
		h.serveRemoteImports(w, r)
	case path == "/api/settings" || path == "/api/third-party-apps" || strings.HasPrefix(path, "/api/settings/backup") || strings.HasPrefix(path, "/api/settings/retention-cleanup") || strings.HasPrefix(path, "/api/settings/account-cleanup"):
		if path == "/api/third-party-apps" {
			h.servePublicThirdParty(w, r)
		} else if strings.HasPrefix(path, "/api/settings/backup") {
			h.serveSettingsBackup(w, r)
		} else if strings.HasPrefix(path, "/api/settings/retention-cleanup") || strings.HasPrefix(path, "/api/settings/account-cleanup") {
			h.serveCleanupPreview(w, r)
		} else {
			h.serveSettings(w, r)
		}
	case strings.HasPrefix(path, "/api/proxy"):
		h.serveProxy(w, r)
	case strings.HasPrefix(path, "/api/model-catalog"):
		h.serveModelCatalog(w, r)
	case path == "/api/prompts" || strings.HasPrefix(path, "/api/admin/prompt-sources"):
		h.servePrompts(w, r)
	case strings.HasPrefix(path, "/api/image-tasks"):
		h.serveImageTasks(w, r)
	case strings.HasPrefix(path, "/api/images") || strings.HasPrefix(path, "/images/") || strings.HasPrefix(path, "/image-thumbnails/"):
		h.serveGallery(w, r)
	case strings.HasPrefix(path, "/api/image-storage"):
		h.serveImageStorageTargets(w, r)
	case strings.HasPrefix(path, "/api/logs"):
		h.serveLogs(w, r)
	case strings.HasPrefix(path, "/api/monitor"):
		h.serveMonitor(w, r)
	case strings.HasPrefix(path, "/api/system/"):
		h.serveSystem(w, r)
	case strings.HasPrefix(path, "/api/admin/"):
		h.serveAPI(w, r)
	case path == "/api/dashboard":
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		if !h.authorized(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
			return
		}
		payload, err := h.dashboard()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, payload)
	case path == "/auth/status" || path == "/auth/login":
		h.serveIdentity(w, r)
	case path == "/version" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]string{"version": appVersion})
	case strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/auth/"):
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "该接口尚未迁移到 Go 服务"})
	default:
		h.serveWeb(w, r)
	}
}

func (h *Handler) serveManagedUserKeys(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	if r.URL.Path == "/api/auth/users/export" && r.Method == http.MethodGet {
		items, err := h.store.ListManagedUserKeys(r.URL.Query().Get("keyword"))
		if err != nil {
			writeStoreError(w, err)
			return
		}
		var output bytes.Buffer
		writer := csv.NewWriter(&output)
		writer.Comma = '|'
		_ = writer.Write([]string{"key", "name", "created_at", "first_used_at", "status", "allow_chat", "allow_image", "chat_limit", "chat_used", "image_limit", "image_used", "concurrency_limit"})
		for _, item := range items {
			if r.URL.Query().Get("enabled_only") == "true" && !item.Enabled {
				continue
			}
			first := ""
			if item.FirstUsedAt != nil {
				first = *item.FirstUsedAt
			}
			status := "正常"
			if item.Status == "invalid" {
				status = "失效"
			}
			_ = writer.Write([]string{item.KeyValue, item.Name, item.CreatedAt, first, status, strconv.FormatBool(item.AllowChat), strconv.FormatBool(item.AllowImage), strconv.FormatInt(item.ChatLimit, 10), strconv.FormatInt(item.ChatUsed, 10), strconv.FormatInt(item.ImageLimit, 10), strconv.FormatInt(item.ImageUsed, 10), strconv.FormatInt(item.ConcurrencyLimit, 10)})
		}
		writer.Flush()
		if err := writer.Error(); err != nil {
			writeStoreError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="chatgptapi-user-keys.txt"`)
		_, _ = w.Write(output.Bytes())
		return
	}
	if r.URL.Path == "/api/auth/users/import" && r.Method == http.MethodPost {
		var input struct {
			Content string `json:"content"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		rows, err := parseUserKeyBackup(input.Content)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		for _, row := range rows {
			if hmac.Equal([]byte(row.Key), []byte(h.adminKey)) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "导入 Key 与管理员密钥冲突"})
				return
			}
		}
		items, err := h.store.ImportManagedUserKeys(rows)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	if (r.URL.Path == "/api/auth/users/batch-update" || r.URL.Path == "/api/auth/users/batch-delete") && r.Method == http.MethodPost {
		var input struct {
			IDs         []string `json:"ids"`
			All         bool     `json:"all"`
			ExcludedIDs []string `json:"excluded_ids"`
			Filter      struct {
				Keyword        string `json:"keyword"`
				Status         string `json:"status"`
				CreatedDate    string `json:"created_date"`
				TimezoneOffset int    `json:"timezone_offset_minutes"`
			} `json:"filter"`
			Updates map[string]any `json:"updates"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		ids := append([]string(nil), input.IDs...)
		if input.All {
			items, err := h.store.ListManagedUserKeys(input.Filter.Keyword)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			excluded := map[string]struct{}{}
			for _, id := range input.ExcludedIDs {
				excluded[id] = struct{}{}
			}
			ids = ids[:0]
			for _, item := range items {
				invalid := item.Status == "invalid"
				if input.Filter.Status != "" && input.Filter.Status != "all" && ((input.Filter.Status == "invalid") != invalid) {
					continue
				}
				if input.Filter.CreatedDate != "" {
					created, err1 := time.Parse(time.RFC3339Nano, item.CreatedAt)
					date, err2 := time.Parse("2006-01-02", input.Filter.CreatedDate)
					if err1 != nil || err2 != nil || created.Add(time.Duration(-input.Filter.TimezoneOffset)*time.Minute).Format("2006-01-02") != date.Format("2006-01-02") {
						continue
					}
				}
				if _, skip := excluded[item.ID]; !skip {
					ids = append(ids, item.ID)
				}
			}
		}
		if r.URL.Path == "/api/auth/users/batch-update" {
			items, err := h.store.BatchUpdateManagedUserKeys(ids, input.Updates)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"items": items})
			return
		}
		deleted, err := h.store.BatchDeleteManagedUserKeys(ids)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted_ids": deleted})
		return
	}
	if r.URL.Path == "/api/auth/users" {
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Get("page") != "" {
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
				if page < 1 {
					page = 1
				}
				if size < 1 || size > 200 {
					size = 20
				}
				status := r.URL.Query().Get("status")
				if status == "" {
					status = "all"
				}
				offset, _ := strconv.Atoi(r.URL.Query().Get("timezone_offset_minutes"))
				items, total, chatRemaining, imageRemaining, err := h.store.ListManagedUserKeysPage(r.URL.Query().Get("keyword"), status, strings.TrimSpace(r.URL.Query().Get("created_date")), offset, page, size)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				effective, _, _, _ := h.store.settingsSnapshot()
				writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "page_size": size, "total_chat_remaining": chatRemaining, "total_image_remaining": imageRemaining, "image_policy_cooldown_enabled": effective["image_policy_cooldown_enabled"] == true})
				return
			}
			items, err := h.store.ListManagedUserKeys(r.URL.Query().Get("keyword"))
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"items": items})
		case http.MethodPost:
			var input UserKeyInput
			if !decodeJSON(w, r, &input) {
				return
			}
			created, err := h.store.CreateManagedUserKeys(input)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, created)
		default:
			methodNotAllowed(w)
		}
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/auth/users/") {
		id := strings.TrimPrefix(r.URL.Path, "/api/auth/users/")
		if id == "" || strings.Contains(id, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "密钥编号无效"})
			return
		}
		switch r.Method {
		case http.MethodPost:
			var updates map[string]any
			if !decodeJSON(w, r, &updates) {
				return
			}
			item, err := h.store.UpdateManagedUserKey(id, updates)
			if errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "用户密钥不存在"})
			} else if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			} else {
				writeJSON(w, http.StatusOK, map[string]any{"item": item})
			}
		case http.MethodDelete:
			if err := h.store.DeleteUserKeyString(id); errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "用户密钥不存在"})
			} else if err != nil {
				writeStoreError(w, err)
			} else {
				writeJSON(w, http.StatusOK, map[string]any{"deleted_ids": []string{id}})
			}
		default:
			methodNotAllowed(w)
		}
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
}

func (h *Handler) serveAccountGroups(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	if r.URL.Path == "/api/account-groups" {
		if r.Method == http.MethodGet {
			groups, err := h.store.ListAccountGroups()
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"groups": groups, "proxy_groups": h.proxyView()["groups"]})
			return
		}
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		var input struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Proxy        string `json:"proxy"`
			ProxyGroupID string `json:"proxy_group_id"`
			Priority     int    `json:"priority"`
			Enabled      *bool  `json:"enabled"`
			Notes        string `json:"notes"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		if input.Priority == 0 {
			input.Priority = 1
		}
		enabled := true
		if input.Enabled != nil {
			enabled = *input.Enabled
		}
		group, err := h.store.SaveAccountGroup(AccountGroupInput{ID: input.ID, Name: input.Name, Proxy: input.Proxy, ProxyGroupID: input.ProxyGroupID, Priority: input.Priority, Enabled: enabled, Notes: input.Notes})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		groups, err := h.store.ListAccountGroups()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"group": group, "groups": groups, "proxy_groups": h.proxyView()["groups"]})
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/account-groups/") || r.Method != http.MethodDelete {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/account-groups/")
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "分组编号无效"})
		return
	}
	if err := h.store.DeleteAccountGroup(id); errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "分组不存在"})
	} else if err != nil {
		status := http.StatusConflict
		if strings.Contains(err.Error(), "默认分组") {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
	} else {
		groups, listErr := h.store.ListAccountGroups()
		if listErr != nil {
			writeStoreError(w, listErr)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": id, "groups": groups, "proxy_groups": h.proxyView()["groups"]})
	}
}

func (h *Handler) serveAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	switch {
	case r.URL.Path == "/api/admin/session" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
	case r.URL.Path == "/api/admin/overview" && r.Method == http.MethodGet:
		accounts, keys, err := h.store.Counts()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "运行中", "uptime_seconds": int64(time.Since(h.startedAt).Seconds()), "accounts": accounts, "active_user_keys": keys})
	case r.URL.Path == "/api/admin/accounts":
		h.serveAccounts(w, r)
	case r.URL.Path == "/api/admin/keys":
		h.serveKeys(w, r)
	case r.URL.Path == "/api/admin/models":
		h.serveModels(w, r)
	default:
		if strings.HasPrefix(r.URL.Path, "/api/admin/accounts/") {
			h.serveAccountByID(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/admin/keys/") {
			h.serveKeyByID(w, r)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
	}
}

func (h *Handler) serveAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		items, err := h.store.ListAccounts()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"accounts": items})
	case http.MethodPost:
		var input AccountInput
		if !decodeJSON(w, r, &input) {
			return
		}
		item, err := h.store.SaveAccount(0, input)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, item)
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) serveAccountByID(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r.URL.Path, "/api/admin/accounts/")
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号编号无效"})
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var input AccountInput
		if !decodeJSON(w, r, &input) {
			return
		}
		item, err := h.store.SaveAccount(id, input)
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, item)
	case http.MethodDelete:
		if err := h.store.DeleteAccount(id); errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		} else if err != nil {
			writeStoreError(w, err)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) serveKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		items, err := h.store.ListUserKeys()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"keys": items})
	case http.MethodPost:
		var input struct {
			Name  string `json:"name"`
			Quota int64  `json:"quota"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		item, err := h.store.CreateUserKey(input.Name, input.Quota)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, item)
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) serveKeyByID(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r.URL.Path, "/api/admin/keys/")
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Key 编号无效"})
		return
	}
	if r.Method != http.MethodDelete {
		methodNotAllowed(w)
		return
	}
	if err := h.store.DeleteUserKey(id); errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Key 不存在"})
	} else if err != nil {
		writeStoreError(w, err)
	} else {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *Handler) serveModels(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		items, err := h.store.Models([]string{})
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"models": items})
		return
	}
	if r.Method != http.MethodPut {
		methodNotAllowed(w)
		return
	}
	var input struct {
		Models []string `json:"models"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	models := make([]string, 0, len(input.Models))
	seen := make(map[string]struct{}, len(input.Models))
	for _, model := range input.Models {
		model = strings.TrimSpace(model)
		if model == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "模型名称不能为空"})
			return
		}
		if _, exists := seen[model]; exists {
			continue
		}
		seen[model] = struct{}{}
		models = append(models, model)
	}
	if len(models) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "模型列表不能为空"})
		return
	}
	if err := h.store.SaveModels(models); err != nil {
		writeStoreError(w, err)
		return
	}
	if h.updateModel != nil {
		if err := h.updateModel(models); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

func (h *Handler) authorized(r *http.Request) bool {
	value := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(value) < 7 || !strings.EqualFold(value[:7], "Bearer ") {
		return false
	}
	key := strings.TrimSpace(value[7:])
	return key != "" && len(key) == len(h.adminKey) && subtle.ConstantTimeCompare([]byte(key), []byte(h.adminKey)) == 1
}

type webAssetEntry struct {
	etag        string
	contentType string
	raw         []byte
	gzip        []byte
}

var webAssetCache sync.Map

func loadWebAsset(assets fs.FS, name string) (*webAssetEntry, error) {
	if cached, ok := webAssetCache.Load(name); ok {
		return cached.(*webAssetEntry), nil
	}
	data, err := fs.ReadFile(assets, name)
	if err != nil {
		return nil, err
	}
	contentType := mime.TypeByExtension(strings.ToLower(path.Ext(name)))
	switch strings.ToLower(path.Ext(name)) {
	case ".js":
		contentType = "text/javascript; charset=utf-8"
	case ".css":
		contentType = "text/css; charset=utf-8"
	case ".woff2":
		contentType = "font/woff2"
	}
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	sum := sha256.Sum256(data)
	entry := &webAssetEntry{etag: `"` + hex.EncodeToString(sum[:]) + `"`, contentType: contentType, raw: data}
	var compressed bytes.Buffer
	zw, gzipErr := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if gzipErr == nil {
		_, _ = zw.Write(data)
		if zw.Close() == nil && compressed.Len() > 0 {
			entry.gzip = compressed.Bytes()
		}
	}
	actual, _ := webAssetCache.LoadOrStore(name, entry)
	return actual.(*webAssetEntry), nil
}

func (h *Handler) serveWeb(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}
	assets, err := fs.Sub(webAssets, "web_dist")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Go 面板资源不可用"})
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	if !fs.ValidPath(name) || strings.Contains(name, "\\") {
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
		return
	}
	info, err := fs.Stat(assets, name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取面板资源失败"})
		return
	}
	if err != nil || info.IsDir() {
		// 静态资源缺失必须返回 404；只有无扩展名的前端页面路由回退到入口。
		if name == "assets" || strings.HasPrefix(name, "assets/") || path.Ext(name) != "" {
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, r)
			return
		}
		name = "index.html"
	}
	if strings.HasPrefix(name, "assets/") {
		entry, loadErr := loadWebAsset(assets, name)
		if loadErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取面板资源失败"})
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("ETag", entry.etag)
		w.Header().Set("Vary", "Accept-Encoding")
		if match := strings.TrimSpace(r.Header.Get("If-None-Match")); match != "" && (match == entry.etag || match == "*" || strings.Contains(match, entry.etag)) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", entry.contentType)
		payload := entry.raw
		if strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip") && len(entry.gzip) > 0 {
			w.Header().Set("Content-Encoding", "gzip")
			payload = entry.gzip
		}
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(payload))
		return
	}
	// index.html 等入口资源禁止长期缓存，避免继续加载旧的模块入口。
	w.Header().Set("Cache-Control", "no-cache, must-revalidate")
	http.ServeFileFS(w, r, assets, name)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	// 管理面板的账号、备份和远程导入都可能包含较多凭据。保持上限，
	// 同时由前端按批次发送，避免一次请求占用过多内存。
	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(target); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "request body too large") {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "请求内容超过 32 MiB，请分批处理"})
			return false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求内容无效"})
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求只能包含一个 JSON 对象"})
		return false
	}
	return true
}

func pathID(path, prefix string) (int64, bool) {
	text := strings.TrimPrefix(path, prefix)
	if text == "" || strings.Contains(text, "/") {
		return 0, false
	}
	id, err := strconv.ParseInt(text, 10, 64)
	return id, err == nil && id > 0
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeStoreError(w http.ResponseWriter, err error) {
	if err != nil {
		logging.Errorf("管理数据操作失败：%v", err)
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "管理数据操作失败"})
}
func methodNotAllowed(w http.ResponseWriter) {
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "请求方法不支持"})
}
