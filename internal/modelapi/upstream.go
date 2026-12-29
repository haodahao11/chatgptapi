package modelapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"chatgptapi/internal/admin"
	"chatgptapi/internal/chatgpt"
	"chatgptapi/internal/logging"
)

type imageProgressContextKey struct{}

func withImageProgressCallback(ctx context.Context, callback func(string)) context.Context {
	if callback == nil {
		return ctx
	}
	return context.WithValue(ctx, imageProgressContextKey{}, callback)
}

type upstreamTarget struct {
	BaseURL, APIKey, AccountID, Email string
	Mode                              string
	Account                           *admin.UpstreamAccount
	Client                            *http.Client
	ChatGPT                           *chatgpt.Client
	attemptMonitor                    *upstreamAttemptMonitor
	imageQuotaReservation             *admin.ImageAccountQuotaReservation
	imageQuotaUnits                   int64
	initialize                        func(*upstreamTarget)
}

func (target *upstreamTarget) ensureClient() {
	if target == nil || target.initialize == nil {
		return
	}
	initialize := target.initialize
	target.initialize = nil
	initialize(target)
}

type upstreamAttemptMonitor struct {
	mu     sync.Mutex
	events []map[string]any
}

var upstreamAttemptTimeZone = time.FixedZone("Asia/Shanghai", 8*60*60)

func newUpstreamAttemptMonitor() *upstreamAttemptMonitor {
	return &upstreamAttemptMonitor{events: make([]map[string]any, 0, 16)}
}

func (m *upstreamAttemptMonitor) recordStage(stage string) {
	if m == nil {
		return
	}
	stage = strings.TrimSpace(stage)
	if stage == "" {
		return
	}
	if !strings.HasPrefix(stage, "image_") && stage != "handler_started" {
		stage = "image_" + stage
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.events) > 0 {
		if previous, _ := m.events[len(m.events)-1]["event"].(string); previous == stage {
			return
		}
	}
	m.events = append(m.events, map[string]any{"time": time.Now().In(upstreamAttemptTimeZone).Format(time.RFC3339Nano), "event": stage, "status": "running"})
	if len(m.events) > 40 {
		m.events = append([]map[string]any(nil), m.events[len(m.events)-40:]...)
	}
}

func (m *upstreamAttemptMonitor) snapshot() []map[string]any {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]map[string]any(nil), m.events...)
}

func toInt(value any, fallback int) int {
	switch typed := value.(type) {
	case int:
		return typed
	case int64:
		return int(typed)
	case float64:
		return int(typed)
	case float32:
		return int(typed)
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err == nil {
			return parsed
		}
	}
	return fallback
}

type upstreamResponse struct {
	Status      int
	Header      http.Header
	Body        []byte
	Meta        map[string]any
	Images      []chatgpt.ImageResult
	ImagePrompt string
}

func (h *Handler) upstreamTargets(image bool) []upstreamTarget {
	return h.upstreamTargetsWithContext(context.Background(), image)
}

func (h *Handler) upstreamTargetsWithContext(ctx context.Context, image bool) []upstreamTarget {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("CHATGPT2API_GO_UPSTREAM_BASE_URL")), "/")
	if base != "" && !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	envKey := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_UPSTREAM_API_KEY"))
	targets := []upstreamTarget{}
	if store != nil {
		publicSettings := store.PublicSettings()
		accounts, _ := store.ListUpstreamAccounts()
		for _, account := range accounts {
			status := strings.TrimSpace(fmt.Sprint(account.Data["status"]))
			if status == "禁用" || status == "异常" || account.Data["enabled"] == false {
				continue
			}
			if status == "限流" {
				if admin.AccountCooldownUntil(account.Data) > time.Now().Unix() {
					continue
				}
				if admin.AccountBool(account.Data, "image_quota_sync_required", false) {
					continue
				}
			}
			if admin.AccountCooldownUntil(account.Data) > time.Now().Unix() {
				continue
			}
			accountBase := strings.TrimSpace(fmt.Sprint(account.Data["base_url"]))
			// JSON 缺失字段经 fmt.Sprint 后会变成 "<nil>"；必须按未配置处理，
			// 否则会被误判为 OpenAI 兼容上游并拼出 "<nil>/v1"。
			if accountBase == "<nil>" {
				accountBase = ""
			}
			if accountBase == "" {
				accountBase = base
			}
			item := account
			if accountBase == "" {
				// 未配置 OpenAI 兼容上游时，走 ChatGPT 网页后端协议。
				chatBase := strings.TrimSpace(fmt.Sprint(account.Data["chatgpt_base_url"]))
				if chatBase == "" || chatBase == "<nil>" {
					chatBase = strings.TrimSpace(os.Getenv("CHATGPT2API_GO_CHATGPT_BASE_URL"))
				}
				if chatBase == "" {
					chatBase = "https://chatgpt.com"
				}
				clientFactory := store.HTTPClientFactoryForAccount(&item, 5*time.Minute, false)
				target := upstreamTarget{
					BaseURL: chatBase, APIKey: account.AccessToken, AccountID: account.ManagementID,
					Email: fmt.Sprint(account.Data["email"]), Mode: "chatgpt", Account: &item,
					initialize: func(candidate *upstreamTarget) {
						candidate.Client = clientFactory()
						chatClient := chatgpt.NewClient(chatBase, account.AccessToken, account.Data, candidate.Client)
						if callback, ok := ctx.Value(imageProgressContextKey{}).(func(string)); ok && callback != nil {
							chatClient.ImageTextCallback = callback
						}
						cookie, userAgent := store.ProxyClearanceForTarget(chatBase)
						chatClient.ClearanceCookie, chatClient.ClearanceUserAgent = cookie, userAgent
						chatClient.RemoveConversationAfterResult = publicSettings["image_remove_conversation_after_result"] == true
						chatClient.ImageSettleEnabled = publicSettings["image_settle_enabled"] != false
						if value, ok := publicSettings["image_settle_secs"].(float64); ok && value > 0 {
							chatClient.ImageSettleSecs = value
						} else {
							chatClient.ImageSettleSecs = 5
						}
						chatClient.ImageCheckBeforeHitEnabled = publicSettings["image_check_before_hit_enabled"] != false
						candidate.ChatGPT = chatClient
					},
				}
				targets = append(targets, target)
				continue
			}
			accountBase = strings.TrimRight(accountBase, "/")
			if !strings.HasSuffix(accountBase, "/v1") {
				accountBase += "/v1"
			}
			clientFactory := store.HTTPClientFactoryForAccount(&item, 10*time.Minute, false)
			targets = append(targets, upstreamTarget{BaseURL: accountBase, APIKey: account.AccessToken, AccountID: account.ManagementID, Email: fmt.Sprint(account.Data["email"]), Mode: "openai", Account: &item, initialize: func(candidate *upstreamTarget) { candidate.Client = clientFactory() }})
		}
	}
	// 候选账号与账号管理页保持同一稳定顺序：账号组优先级、组内最早导入时间、行号。
	// 不按请求轮换起点，保证页面排序首位就是调度首选。
	if len(targets) > 1 && store != nil {
		groupPriorities := make(map[string]int)
		if groups, err := store.ListAccountGroupsWithoutCounts(); err == nil {
			for _, group := range groups {
				groupPriorities[group.ID] = group.Priority
			}
		}
		maxPriority := int(^uint(0) >> 1)
		sort.SliceStable(targets, func(i, j int) bool {
			left, right := targets[i].Account, targets[j].Account
			if left == nil || right == nil {
				return left != nil
			}
			leftGroup := strings.TrimSpace(fmt.Sprint(left.Data["group_id"]))
			rightGroup := strings.TrimSpace(fmt.Sprint(right.Data["group_id"]))
			if leftGroup == "" || leftGroup == "<nil>" {
				leftGroup = "__ungrouped__"
			}
			if rightGroup == "" || rightGroup == "<nil>" {
				rightGroup = "__ungrouped__"
			}
			leftPriority, leftOK := groupPriorities[leftGroup]
			rightPriority, rightOK := groupPriorities[rightGroup]
			if !leftOK {
				leftPriority = maxPriority
			}
			if !rightOK {
				rightPriority = maxPriority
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
	}
	if base != "" && envKey != "" {
		target := upstreamTarget{BaseURL: base, APIKey: envKey, AccountID: "env", Email: ""}
		if store != nil {
			clientFactory := store.HTTPClientFactoryDefault(10*time.Minute, false)
			target.initialize = func(candidate *upstreamTarget) { candidate.Client = clientFactory() }
		}
		targets = append(targets, target)
	}
	return targets
}

func (h *Handler) imageTargetConcurrency() int {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return 0
	}
	return store.ImageAccountConcurrency()
}

func (h *Handler) acquireImageTargetSlot(target *upstreamTarget, limit int, quotaUnits int64) (func(), bool) {
	release, acquired, _ := h.acquireImageTargetSlotDetailed(target, limit, quotaUnits)
	return release, acquired
}

func (h *Handler) acquireImageTargetSlotDetailed(target *upstreamTarget, limit int, quotaUnits int64) (func(), bool, bool) {
	if target == nil || target.Account == nil {
		return func() {}, true, false
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return func() {}, true, false
	}
	// 账号显式并发优先于系统默认值。调用方传入的 limit 仅用于兼容
	// 旧调用链，不能覆盖账号自己的并发配置。
	accountLimit := store.ImageAccountConcurrencyFor(target.Account)
	if accountLimit <= 0 {
		accountLimit = limit
	}
	releaseSlot, acquired := store.TryAcquireImageAccountSlot(target.Account.ManagementID, accountLimit)
	if !acquired {
		return nil, false, true
	}
	if quotaUnits < 1 {
		quotaUnits = 1
	}
	reservation, reserved := store.TryReserveImageAccountQuota(*target.Account, quotaUnits)
	if !reserved {
		releaseSlot()
		return nil, false, false
	}
	target.imageQuotaReservation = reservation
	target.imageQuotaUnits = quotaUnits
	return releaseSlot, true, false
}

func (h *Handler) doUpstream(ctx context.Context, target upstreamTarget, method, path string, body []byte, contentType string) (upstreamResponse, error) {
	return h.doUpstreamReader(ctx, target, method, path, bytes.NewReader(body), int64(len(body)), contentType, nil)
}

func (h *Handler) doUpstreamReader(ctx context.Context, target upstreamTarget, method, path string, body io.Reader, contentLength int64, contentType string, replayBody func() (io.ReadCloser, error)) (upstreamResponse, error) {
	request, err := http.NewRequestWithContext(ctx, method, target.BaseURL+path, body)
	if err != nil {
		return upstreamResponse{}, err
	}
	request.ContentLength = contentLength
	if replayBody != nil {
		request.GetBody = replayBody
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if target.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+target.APIKey)
	}
	request.Header.Set("Accept", "application/json")
	client := target.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	response, err := client.Do(request)
	if err != nil {
		return upstreamResponse{}, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, (64<<20)+1))
	if err != nil {
		return upstreamResponse{}, err
	}
	if len(data) > 64<<20 {
		return upstreamResponse{}, fmt.Errorf("上游响应超过 64MB 限制")
	}
	return upstreamResponse{Status: response.StatusCode, Header: response.Header.Clone(), Body: data}, nil
}

func (h *Handler) forwardWithFailover(ctx context.Context, method, path string, body []byte, contentType string, image bool) (upstreamResponse, upstreamTarget, error) {
	response, target, err, _ := h.forwardWithFailoverTracked(ctx, method, path, body, contentType, image, false)
	return response, target, err
}

func (h *Handler) forwardWithFailoverTracked(ctx context.Context, method, path string, body []byte, contentType string, image, collectAttempts bool) (upstreamResponse, upstreamTarget, error, []map[string]any) {
	return h.forwardWithFailoverTrackedLimit(ctx, method, path, body, contentType, image, collectAttempts, 0)
}

func (h *Handler) forwardWithFailoverTrackedLimit(ctx context.Context, method, path string, body []byte, contentType string, image, collectAttempts bool, maxAttemptsOverride int) (upstreamResponse, upstreamTarget, error, []map[string]any) {
	targets := h.upstreamTargetsWithContext(ctx, image)
	targets = h.limitTargetAttempts(targets, image)
	if len(targets) == 0 {
		return upstreamResponse{}, upstreamTarget{}, fmt.Errorf("未配置可用的 OpenAI 兼容上游。请设置 CHATGPT2API_GO_UPSTREAM_BASE_URL 或为账号配置 base_url"), nil
	}
	imageLimit := 0
	imageSlotWaitDeadline := time.Time{}
	if image {
		imageLimit = h.imageTargetConcurrency()
		settings := map[string]any{}
		if h.store != nil {
			settings = h.store.PublicSettings()
		}
		waitSeconds := toInt(settings["image_stream_timeout_secs"], 80) + toInt(settings["image_poll_timeout_secs"], 60) + 30
		if waitSeconds < 30 {
			waitSeconds = 30
		}
		imageSlotWaitDeadline = time.Now().Add(time.Duration(waitSeconds) * time.Second)
	}
	attempts := []map[string]any{}
	appendAttempt := func(target upstreamTarget, started time.Time, outcome string, statusCode int, message, errorCode string) {
		if !collectAttempts {
			return
		}
		if len(attempts) > 0 {
			attempts[len(attempts)-1]["switched_account"] = true
		}
		attempts = append(attempts, upstreamAttemptRecord(len(attempts)+1, target, started, outcome, statusCode, message, errorCode))
	}
	var lastErr error
	var lastTarget upstreamTarget
	maxAttempts := h.maxUpstreamAttempts(image, len(targets))
	if maxAttemptsOverride > 0 && maxAttemptsOverride < maxAttempts {
		maxAttempts = maxAttemptsOverride
	}
	attemptsUsed := 0
	attemptedTargets := make([]bool, len(targets))
	for attemptsUsed < maxAttempts {
		slotBlocked := false
		blockedTarget := upstreamTarget{}
		for targetIndex := range targets {
			if attemptedTargets[targetIndex] || attemptsUsed >= maxAttempts {
				continue
			}
			target := targets[targetIndex]
			started := time.Now()
			lastTarget = target
			target.attemptMonitor = newUpstreamAttemptMonitor()
			release := func() {}
			if image {
				var acquired bool
				var full bool
				release, acquired, full = h.acquireImageTargetSlotDetailed(&target, imageLimit, requestedImageQuotaUnits(body))
				if !acquired {
					if imageTargetHasNoUsableQuota(target) {
						attemptedTargets[targetIndex] = true
						continue
					}
					if full {
						lastErr = fmt.Errorf("上游账号图片并发已满")
						slotBlocked = true
						blockedTarget = target
					} else {
						attemptedTargets[targetIndex] = true
						lastErr = fmt.Errorf("上游账号可用图片额度不足")
					}
					// 并发满不是一次上游尝试，不写入 attempts，也不计账号失败。
					continue
				}
			}
			attemptedTargets[targetIndex] = true
			attemptsUsed++
			target.ensureClient()
			if target.ChatGPT != nil {
				target.ChatGPT.ImageStageCallback = target.attemptMonitor.recordStage
			}
			if target.Mode == "chatgpt" {
				response, err := h.forwardChatGPT(ctx, target, path, body, contentType, release)
				release()
				if err != nil {
					if ctx.Err() != nil {
						h.releaseImageTargetQuota(target)
						return upstreamResponse{}, target, ctx.Err(), attempts
					}
					statusCode, _, errorCode, _ := imageProtocolError(err)
					if statusCode == 0 {
						statusCode = statusCodeFromError(err)
					}
					if accountStatus, retry := conversationAccountFailure(err); retry {
						statusCode = accountStatus
						if accountStatus == http.StatusUnauthorized {
							errorCode = "auth_invalid"
						} else {
							errorCode = "account_quota_exhausted"
						}
					}
					if image && errorCode == "account_quota_exhausted" {
						h.markImageTargetQuotaSyncRequired(target)
					}
					h.recordTargetResult(target, false, statusCode, err.Error(), errorCode)
					lastErr = err
					appendAttempt(target, started, "failed", statusCode, err.Error(), errorCode)
					if statusCode == http.StatusBadRequest && !retryConversationAccountFailure(err) {
						return upstreamResponse{}, target, err, attempts
					}
					continue
				}
				if !image {
					h.recordTargetResult(target, true, response.Status, "")
				}
				appendAttempt(target, started, "success", response.Status, "", "")
				return response, target, nil, attempts
			}
			requestBody := body
			requestContentType := contentType
			if path == "/images/edits" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "application/json") {
				converted, convertedType, convertErr := buildOpenAICompatibleImageEditMultipart(ctx, target, body)
				if convertErr != nil {
					release()
					if ctx.Err() != nil {
						h.releaseImageTargetQuota(target)
						return upstreamResponse{}, target, ctx.Err(), attempts
					}
					statusCode, _, errorCode, message := imageProtocolError(convertErr)
					h.recordTargetResult(target, false, statusCode, message, errorCode)
					lastErr = convertErr
					appendAttempt(target, started, "failed", statusCode, message, errorCode)
					if statusCode == http.StatusBadRequest && !retryConversationAccountFailure(convertErr) {
						return upstreamResponse{}, target, convertErr, attempts
					}
					continue
				}
				requestBody = converted
				requestContentType = convertedType
			}
			response, err := h.doUpstream(ctx, target, method, path, requestBody, requestContentType)
			release()
			if err != nil {
				if ctx.Err() != nil {
					h.releaseImageTargetQuota(target)
					return upstreamResponse{}, target, ctx.Err(), attempts
				}
				statusCode := statusCodeFromError(err)
				errorCode := "upstream_error"
				if statusCode > 0 {
					errorCode = fmt.Sprintf("http_%d", statusCode)
				}
				h.recordTargetResult(target, false, statusCode, err.Error(), errorCode)
				lastErr = err
				appendAttempt(target, started, "failed", statusCode, err.Error(), errorCode)
				continue
			}
			if response.Status >= 200 && response.Status < 300 {
				if !image {
					h.recordTargetResult(target, true, response.Status, "")
				}
				appendAttempt(target, started, "success", response.Status, "", "")
				return response, target, nil, attempts
			}
			detail := string(response.Body)
			failureCode := ""
			if image && response.Status == http.StatusTooManyRequests && isImageQuotaExhaustedResponse(detail) {
				failureCode = "image_quota_exhausted"
			}
			h.recordTargetResult(target, false, response.Status, detail, failureCode)
			if image && response.Status == http.StatusTooManyRequests && failureCode != "image_quota_exhausted" {
				h.markImageTargetRateLimited(target, response.Header.Get("Retry-After"))
			}
			lastErr = fmt.Errorf("上游返回 HTTP %d: %s", response.Status, truncate(string(response.Body), 300))
			appendAttempt(target, started, "failed", response.Status, lastErr.Error(), fmt.Sprintf("http_%d", response.Status))
			if response.Status == http.StatusBadRequest && !retryConversationAccountFailure(lastErr) {
				return response, target, lastErr, attempts
			}
		}
		if attemptsUsed >= maxAttempts || !slotBlocked {
			break
		}
		remainingWait := time.Until(imageSlotWaitDeadline)
		if remainingWait <= 0 {
			break
		}
		timer := time.NewTimer(min(500*time.Millisecond, remainingWait))
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return upstreamResponse{}, blockedTarget, ctx.Err(), attempts
		case <-timer.C:
			if !time.Now().Before(imageSlotWaitDeadline) {
				break
			}
		}
	}
	return upstreamResponse{}, lastTarget, lastErr, attempts
}

func upstreamAttemptRecord(number int, target upstreamTarget, started time.Time, outcome string, statusCode int, message, errorCode string) map[string]any {
	accountEmail := strings.TrimSpace(target.Email)
	if accountEmail == "" && target.Account != nil {
		accountEmail = strings.TrimSpace(fmt.Sprint(target.Account.Data["email"]))
		if accountEmail == "<nil>" {
			accountEmail = ""
		}
	}
	publicError := admin.SanitizeDiagnosticText(truncate(message, 8192))
	resultStatus := "failed"
	if outcome == "success" {
		resultStatus = "success"
	}
	record := map[string]any{
		"slot": 1, "attempt": number, "account_email": accountEmail,
		"status": outcome, "outcome": outcome, "result_status": resultStatus,
		"duration_ms": time.Since(started).Milliseconds(), "status_code": statusCode,
		"error_code": errorCode, "public_error": publicError, "switched_account": false,
	}
	attachUpstreamAttemptMonitor(record, target, outcome, statusCode, publicError, errorCode)
	return record
}

func attachUpstreamAttemptMonitor(record map[string]any, target upstreamTarget, outcome string, statusCode int, publicError, errorCode string) {
	if target.attemptMonitor == nil {
		return
	}
	events := target.attemptMonitor.snapshot()
	if outcome != "success" && !hasUpstreamAttemptFailureEvent(events) {
		events = append(events, map[string]any{
			"time":  time.Now().In(upstreamAttemptTimeZone).Format(time.RFC3339Nano),
			"event": "image_attempt_failed", "status": outcome, "failure_code": errorCode,
			"status_code": statusCode, "error": publicError,
		})
	}
	monitor := map[string]any{}
	timings := map[string]any{}
	if target.ChatGPT != nil {
		for key, value := range target.ChatGPT.LastImageTimings {
			if value > 0 && strings.HasSuffix(key, "_ms") {
				timings[key] = value
			}
		}
	}
	if len(events) > 0 {
		monitor["events"] = upstreamAttemptEvents(events)
	}
	if len(timings) > 0 {
		monitor["metrics"] = timings
		record["timings_ms"] = timings
	}
	if len(monitor) > 0 {
		record["monitor"] = monitor
	}
}

func hasUpstreamAttemptFailureEvent(events []map[string]any) bool {
	for _, event := range events {
		name, _ := event["event"].(string)
		switch name {
		case "image_attempt_failed", "image_local_rejected", "failed", "rate_limited":
			return true
		}
	}
	return false
}

func upstreamAttemptEvents(events []map[string]any) []any {
	if len(events) > 40 {
		events = events[len(events)-40:]
	}
	items := make([]any, 0, len(events))
	for _, event := range events {
		items = append(items, event)
	}
	return items
}

func (h *Handler) maxUpstreamAttempts(image bool, fallback int) int {
	if h.store == nil {
		return fallback
	}
	value := toInt(h.store.PublicSettings()["image_max_account_attempts"], fallback)
	if image && h.store.PublicSettings()["image_account_retry_enabled"] == false {
		value = 1
	}
	if value < 1 {
		value = 1
	}
	return value
}

func imageTargetHasNoUsableQuota(target upstreamTarget) bool {
	if target.Account == nil {
		return false
	}
	if admin.AccountBool(target.Account.Data, "image_quota_sync_required", false) {
		return true
	}
	// SQLite 的 json_set 可能把布尔值读回为 0/1 数字，必须统一兼容，
	// 否则未知额度账号会被误判为 quota=0 并提前排除。
	if admin.AccountBool(target.Account.Data, "image_quota_unknown", false) {
		return false
	}
	quota := 0
	switch value := target.Account.Data["quota"].(type) {
	case int:
		quota = value
	case int64:
		quota = int(value)
	case float64:
		quota = int(value)
	case string:
		quota, _ = strconv.Atoi(strings.TrimSpace(value))
	}
	return quota <= 0
}

func (h *Handler) limitTargetAttempts(targets []upstreamTarget, image bool) []upstreamTarget {
	if h.store == nil || len(targets) <= 1 {
		return targets
	}
	settings := h.store.PublicSettings()
	maxAttempts := toInt(settings["image_max_account_attempts"], 4)
	// 对齐 Python：文本对话按最大尝试次数切号，图片链路才受图片重试开关影响。
	if image && settings["image_account_retry_enabled"] == false {
		maxAttempts = 1
	}
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	// 保留完整候选列表，最大尝试次数在真正发起上游请求时计算，
	// 避免额度不足或并发已满的账号提前消耗候选名额。
	return targets
}
func (h *Handler) limitImageTargetAttempts(targets []upstreamTarget) []upstreamTarget {
	return h.limitTargetAttempts(targets, true)
}

func (h *Handler) recordTargetResult(target upstreamTarget, success bool, statusCode int, detail string, failureCode ...string) {
	if target.Account == nil {
		return
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store != nil {
		quotaUnits := int64(0)
		if success && target.imageQuotaReservation != nil {
			quotaUnits = target.imageQuotaUnits
		}
		if err := store.RecordImageAccountResultWithQuota(target.Account.ManagementID, success, statusCode, detail, quotaUnits, target.imageQuotaReservation, failureCode...); err != nil {
			logging.Errorf("更新上游账号调用结果失败：%v", err)
		}
	}
}

func isImageQuotaExhaustedResponse(detail string) bool {
	lower := strings.ToLower(detail)
	for _, marker := range []string{
		"image_quota_exhausted", "insufficient_quota", "quota_exhausted", "quota exhausted",
		"no image generation quota", "image generation quota is exhausted", "image quota exhausted",
		"图片额度已用尽", "图片生成额度已用完", "图片额度不足",
	} {
		if strings.Contains(lower, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

func (h *Handler) recordImageTargetResult(target upstreamTarget, success bool, statusCode int, detail string, image bool, consumedUnits ...int64) {
	if !image {
		h.recordTargetResult(target, success, statusCode, detail)
		return
	}
	if target.Account == nil {
		return
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return
	}
	units := int64(0)
	if success {
		units = target.imageQuotaUnits
		if len(consumedUnits) > 0 {
			units = consumedUnits[0]
		}
	}
	if err := store.RecordImageAccountResultWithQuota(target.Account.ManagementID, success, statusCode, detail, units, target.imageQuotaReservation); err != nil {
		logging.Errorf("更新上游图片账号额度失败：%v", err)
	}
}

func (h *Handler) releaseImageTargetQuota(target upstreamTarget) {
	if target.imageQuotaReservation != nil {
		target.imageQuotaReservation.Release()
	}
}

func (h *Handler) markImageTargetRateLimited(target upstreamTarget, retryAfter string) {
	if h.store == nil || target.Account == nil {
		return
	}
	seconds := 60
	if parsed, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && parsed > 0 {
		seconds = parsed
	} else if retryAt, err := http.ParseTime(strings.TrimSpace(retryAfter)); err == nil {
		if remaining := time.Until(retryAt); remaining > 0 {
			seconds = max(1, int(remaining.Seconds()))
		}
	}
	h.store.MarkAccountCooldown(target.Account.ManagementID, seconds)
}

func (h *Handler) markImageTargetQuotaSyncRequired(target upstreamTarget) {
	if h.store != nil && target.Account != nil {
		h.store.MarkAccountImageQuotaSyncRequired(target.Account.ManagementID)
	}
}

func requestedImageQuotaUnits(body []byte) int64 {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return 1
	}
	units := int64(toInt(payload["n"], 1))
	if units < 1 {
		return 1
	}
	return units
}

func (h *Handler) forwardImageEditFile(ctx context.Context, path, bodyPath, contentType string) (upstreamResponse, upstreamTarget, error) {
	response, target, err, _ := h.forwardImageEditFileTracked(ctx, path, bodyPath, contentType, 1, false)
	return response, target, err
}

func (h *Handler) forwardImageEditFileTracked(ctx context.Context, path, bodyPath, contentType string, quotaUnits int64, collectAttempts bool) (upstreamResponse, upstreamTarget, error, []map[string]any) {
	return h.forwardImageEditFileTrackedLimit(ctx, path, bodyPath, contentType, quotaUnits, collectAttempts, 0)
}

func (h *Handler) forwardImageEditFileTrackedLimit(ctx context.Context, path, bodyPath, contentType string, quotaUnits int64, collectAttempts bool, maxAttemptsOverride int) (upstreamResponse, upstreamTarget, error, []map[string]any) {
	targets := h.upstreamTargetsWithContext(ctx, true)
	targets = h.limitTargetAttempts(targets, true)
	if len(targets) == 0 {
		return upstreamResponse{}, upstreamTarget{}, fmt.Errorf("未配置可用的 OpenAI 兼容上游。请设置 CHATGPT2API_GO_UPSTREAM_BASE_URL 或为账号配置 base_url"), nil
	}
	imageLimit := h.imageTargetConcurrency()
	attempts := []map[string]any{}
	appendAttempt := func(target upstreamTarget, started time.Time, outcome string, statusCode int, message, errorCode string) {
		if !collectAttempts {
			return
		}
		if len(attempts) > 0 {
			attempts[len(attempts)-1]["switched_account"] = true
		}
		attempts = append(attempts, upstreamAttemptRecord(len(attempts)+1, target, started, outcome, statusCode, message, errorCode))
	}
	var lastErr error
	var lastTarget upstreamTarget
	maxAttempts := h.maxUpstreamAttempts(true, len(targets))
	if maxAttemptsOverride > 0 && maxAttemptsOverride < maxAttempts {
		maxAttempts = maxAttemptsOverride
	}
	attemptsUsed := 0
	attemptedTargets := make([]bool, len(targets))
	for attemptsUsed < maxAttempts {
		slotBlocked := false
		blockedTarget := upstreamTarget{}
		for targetIndex := range targets {
			if attemptedTargets[targetIndex] || attemptsUsed >= maxAttempts {
				continue
			}
			target := targets[targetIndex]
			started := time.Now()
			lastTarget = target
			target.attemptMonitor = newUpstreamAttemptMonitor()
			release, acquired, full := h.acquireImageTargetSlotDetailed(&target, imageLimit, quotaUnits)
			if !acquired {
				if imageTargetHasNoUsableQuota(target) {
					attemptedTargets[targetIndex] = true
					continue
				}
				if full {
					lastErr = fmt.Errorf("上游账号图片并发已满")
					slotBlocked = true
					blockedTarget = target
				} else {
					attemptedTargets[targetIndex] = true
					lastErr = fmt.Errorf("上游账号可用图片额度不足")
				}
				// 并发满不是一次上游尝试，不写入 attempts，也不计账号失败。
				continue
			}
			attemptedTargets[targetIndex] = true
			attemptsUsed++
			target.ensureClient()
			if target.ChatGPT != nil {
				target.ChatGPT.ImageStageCallback = target.attemptMonitor.recordStage
			}
			body, err := os.Open(bodyPath)
			if err != nil {
				release()
				h.releaseImageTargetQuota(target)
				return upstreamResponse{}, upstreamTarget{}, err, attempts
			}
			info, err := body.Stat()
			if err != nil {
				_ = body.Close()
				release()
				h.releaseImageTargetQuota(target)
				return upstreamResponse{}, upstreamTarget{}, err, attempts
			}
			var response upstreamResponse
			if target.Mode == "chatgpt" {
				response, err = h.forwardChatGPTImageEdit(ctx, target, body, contentType)
			} else {
				// 初始文件由本层关闭；HTTP 传输层只拥有包装器及重定向时新打开的文件。
				response, err = h.doUpstreamReader(ctx, target, http.MethodPost, path, io.NopCloser(body), info.Size(), contentType, func() (io.ReadCloser, error) {
					return os.Open(bodyPath)
				})
			}
			closeErr := body.Close()
			if err == nil {
				err = closeErr
			}
			release()
			if err != nil {
				if ctx.Err() != nil {
					h.releaseImageTargetQuota(target)
					return upstreamResponse{}, target, ctx.Err(), attempts
				}
				statusCode, _, errorCode, _ := imageProtocolError(err)
				if statusCode == 0 {
					statusCode = statusCodeFromError(err)
				}
			h.recordTargetResult(target, false, statusCode, err.Error(), errorCode)
				lastErr = err
				appendAttempt(target, started, "failed", statusCode, err.Error(), errorCode)
				if statusCode == http.StatusBadRequest {
					return upstreamResponse{}, target, err, attempts
				}
				continue
			}
			if response.Status >= 200 && response.Status < 300 {
				appendAttempt(target, started, "success", response.Status, "", "")
				return response, target, nil, attempts
			}
		detail := string(response.Body)
		failureCode := ""
		if response.Status == http.StatusTooManyRequests && isImageQuotaExhaustedResponse(detail) {
			failureCode = "image_quota_exhausted"
		}
		h.recordTargetResult(target, false, response.Status, detail, failureCode)
		if response.Status == http.StatusTooManyRequests && failureCode != "image_quota_exhausted" {
				h.markImageTargetRateLimited(target, response.Header.Get("Retry-After"))
			}
			lastErr = fmt.Errorf("上游返回 HTTP %d: %s", response.Status, truncate(string(response.Body), 300))
			appendAttempt(target, started, "failed", response.Status, lastErr.Error(), fmt.Sprintf("http_%d", response.Status))
			if response.Status == http.StatusBadRequest {
				return response, target, lastErr, attempts
			}
		}
		if attemptsUsed >= maxAttempts || !slotBlocked {
			break
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return upstreamResponse{}, blockedTarget, ctx.Err(), attempts
		case <-timer.C:
		}
	}
	return upstreamResponse{}, lastTarget, lastErr, attempts
}

// chatGPTMessageText 提取消息内容中的纯文本。
func chatGPTMessageText(value any) string {
	switch current := value.(type) {
	case string:
		return current
	case []any:
		parts := make([]string, 0, len(current))
		for _, item := range current {
			if text := chatGPTMessageText(item); strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		for _, key := range []string{"text", "input_text", "content", "output_text"} {
			if child, ok := current[key]; ok {
				if text := chatGPTMessageText(child); strings.TrimSpace(text) != "" {
					return text
				}
			}
		}
	}
	return ""
}

func historicalChatGPTText(value any) string {
	switch current := value.(type) {
	case string:
		trimmed := strings.TrimSpace(current)
		if strings.HasPrefix(strings.ToLower(trimmed), "data:") {
			return ""
		}
		return current
	case []any:
		parts := make([]string, 0, len(current))
		for _, item := range current {
			if text := historicalChatGPTText(item); strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		partType := strings.ToLower(strings.TrimSpace(fmt.Sprint(current["type"])))
		switch partType {
		case "image", "image_url", "input_image", "attachment", "document", "file", "input_file":
			return ""
		}
		for _, key := range []string{"text", "input_text", "content", "output_text"} {
			if child, ok := current[key]; ok {
				if text := historicalChatGPTText(child); strings.TrimSpace(text) != "" {
					return text
				}
			}
		}
	}
	return ""
}

// stripHistoricalChatGPTMedia 保留最后一条用户消息中的图片和文件，
// 历史消息只保留可提取的文本，避免在上下文压缩前解码或上传历史媒体。
func stripHistoricalChatGPTMedia(raw []any) []any {
	lastUserIndex := -1
	for index, item := range raw {
		message, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role := strings.TrimSpace(fmt.Sprint(message["role"]))
		if role == "" || role == "<nil>" {
			role = "user"
		}
		if strings.EqualFold(role, "user") {
			lastUserIndex = index
		}
	}
	if lastUserIndex < 0 {
		return raw
	}
	result := make([]any, len(raw))
	copy(result, raw)
	for index, item := range raw[:lastUserIndex] {
		message, ok := item.(map[string]any)
		if !ok {
			continue
		}
		content := message["content"]
		clone := make(map[string]any, len(message))
		for key, value := range message {
			clone[key] = value
		}
		clone["content"] = historicalChatGPTText(content)
		result[index] = clone
	}
	return result
}

func extractChatGPTImageLinks(content any) []string {
	links := []string{}
	list, ok := content.([]any)
	if !ok {
		return links
	}
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		switch fmt.Sprint(item["type"]) {
		case "image_url":
			if object, ok := item["image_url"].(map[string]any); ok {
				if link := firstValue(object["url"], firstValue(object["image_url"], "")); link != "" {
					links = append(links, link)
				}
			} else if link := chatGPTMessageText(item["image_url"]); link != "" {
				links = append(links, link)
			} else if link := chatGPTMessageText(item["url"]); link != "" {
				links = append(links, link)
			}
		case "image", "input_image":
			link := ""
			for _, key := range []string{"image_url", "url"} {
				if value, ok := item[key]; ok {
					if object, ok := value.(map[string]any); ok {
						link = firstValue(object["url"], firstValue(object["image_url"], ""))
					} else {
						link = chatGPTMessageText(value)
					}
					if link != "" {
						break
					}
				}
			}
			if link == "" {
				for _, key := range []string{"b64_json", "base64", "data"} {
					if value := chatGPTMessageText(item[key]); value != "" {
						mimeType := firstValue(item["mime_type"], firstValue(item["mimeType"], firstValue(item["mime"], "image/png")))
						link = "data:" + mimeType + ";base64," + value
						break
					}
				}
			}
			if link == "" {
				if source, ok := item["source"].(map[string]any); ok && strings.EqualFold(fmt.Sprint(source["type"]), "base64") {
					encoded := chatGPTMessageText(source["data"])
					if encoded != "" {
						mimeType := firstValue(source["media_type"], firstValue(source["mime_type"], "image/png"))
						link = "data:" + mimeType + ";base64," + encoded
					}
				}
			}
			if link != "" {
				links = append(links, link)
			}
		}
	}
	return links
}

func uploadChatGPTImageLink(ctx context.Context, target upstreamTarget, link string) (chatgpt.UploadedFile, error) {
	if target.ChatGPT == nil {
		return chatgpt.UploadedFile{}, fmt.Errorf("ChatGPT 后端客户端不可用")
	}
	link = strings.TrimSpace(link)
	if link == "" {
		return chatgpt.UploadedFile{}, invalidImageInputError("图片内容为空")
	}
	var item imageEditInput
	var err error
	switch {
	case strings.HasPrefix(strings.ToLower(link), "data:"):
		item, err = decodeDataImageURL(link)
	case strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://"):
		item, err = downloadImageEditURL(ctx, target, link)
	default:
		item, err = decodeBase64ImageInput(link, "image.png", "image/png")
	}
	if err != nil {
		return chatgpt.UploadedFile{}, err
	}
	item, err = spoolImageEditInput(item)
	if err != nil {
		return chatgpt.UploadedFile{}, err
	}
	defer item.cleanup()
	data, err := item.readBytes()
	if err != nil {
		return chatgpt.UploadedFile{}, err
	}
	return target.ChatGPT.UploadImage(ctx, data, item.filename)
}

func chatGPTMessagesFromChat(ctx context.Context, store *admin.Store, target upstreamTarget, payload map[string]any) ([]chatgpt.Message, error) {
	messages := []chatgpt.Message{}
	if raw, ok := payload["messages"].([]any); ok {
		raw = stripHistoricalChatGPTMedia(raw)
		for _, item := range raw {
			message, _ := item.(map[string]any)
			role := strings.TrimSpace(fmt.Sprint(message["role"]))
			if role == "" || role == "<nil>" {
				role = "user"
			}
			content := chatGPTMessageText(message["content"])
			if role == "tool" {
				content = fmt.Sprintf("Tool result %s: %s", chatGPTMessageText(message["tool_call_id"]), content)
				role = "user"
			}
			if rawCalls, ok := message["tool_calls"].([]any); ok && len(rawCalls) > 0 {
				builder := strings.Builder{}
				builder.WriteString(content)
				builder.WriteString("\n<tool_calls>")
				for _, rawCall := range rawCalls {
					call, _ := rawCall.(map[string]any)
					function, _ := call["function"].(map[string]any)
					builder.WriteString("<tool_call><tool_name>")
					builder.WriteString(fmt.Sprint(function["name"]))
					builder.WriteString("</tool_name><parameters>")
					builder.WriteString(fmt.Sprint(function["arguments"]))
					builder.WriteString("</parameters></tool_call>")
				}
				builder.WriteString("</tool_calls>")
				content = builder.String()
			}
			entry := chatgpt.Message{Role: role, Content: content}
			for _, link := range extractChatGPTImageLinks(message["content"]) {
				uploaded, uploadErr := uploadChatGPTImageLink(ctx, target, link)
				if uploadErr != nil {
					return nil, uploadErr
				}
				entry.Images = append(entry.Images, uploaded)
			}
			for _, ref := range extractChatGPTAttachmentRefs(message["content"]) {
				document, uploadErr := uploadChatGPTAttachment(ctx, store, target, ref)
				if uploadErr != nil {
					return nil, uploadErr
				}
				entry.Documents = append(entry.Documents, document)
			}
			messages = append(messages, entry)
		}
	} else if prompt := chatGPTMessageText(payload["prompt"]); strings.TrimSpace(prompt) != "" {
		messages = append(messages, chatgpt.Message{Role: "user", Content: prompt})
	}
	return compactChatGPTMessages(messages), nil
}

const (
	chatContextCharBudget = 24000
	chatContextKeepTurns  = 3
)

// compactChatGPTMessages 只压缩发送给上游的副本，不修改前端会话历史。
// 独立请求不带入旧轮次，续聊只保留预算范围内最近三轮。
func compactChatGPTMessages(messages []chatgpt.Message) []chatgpt.Message {
	systemMessages := make([]chatgpt.Message, 0)
	turns := make([][]chatgpt.Message, 0)
	var current []chatgpt.Message
	latestUserText := ""
	for _, message := range messages {
		if message.Role == "system" {
			systemMessages = append(systemMessages, message)
			continue
		}
		if message.Role == "user" || current == nil {
			if current != nil {
				turns = append(turns, current)
			}
			current = []chatgpt.Message{message}
			if message.Role == "user" {
				latestUserText = message.Content
			}
			continue
		}
		current = append(current, message)
	}
	if current != nil {
		turns = append(turns, current)
	}
	if len(turns) == 0 {
		return systemMessages
	}
	currentTurn := turns[len(turns)-1]
	useHistory := shouldUseChatGPTHistory(latestUserText)
	result := make([]chatgpt.Message, 0, len(messages)+1)
	result = append(result, systemMessages...)
	result = append(result, chatgpt.Message{Role: "system", Content: chatContextPolicy})
	if !useHistory {
		return append(result, currentTurn...)
	}
	keepFrom := len(turns) - chatContextKeepTurns
	if keepFrom < 0 {
		keepFrom = 0
	}
	selected := make([][]chatgpt.Message, 0, chatContextKeepTurns)
	selected = append(selected, currentTurn)
	usedBytes := len(chatContextPolicy)
	for _, message := range systemMessages {
		usedBytes += len(message.Content)
	}
	for _, message := range currentTurn {
		usedBytes += len(message.Content)
	}
	for index := len(turns) - 2; index >= keepFrom; index-- {
		turn := turns[index]
		turnBytes := 0
		for _, message := range turn {
			turnBytes += len(message.Content)
		}
		if usedBytes+turnBytes > chatContextCharBudget {
			continue
		}
		selected = append(selected, turn)
		usedBytes += turnBytes
	}
	for index := len(selected) - 1; index >= 0; index-- {
		turn := selected[index]
		result = append(result, turn...)
	}
	return result
}

func chatGPTAssistantHistory(messages []chatgpt.Message) []string {
	history := make([]string, 0, len(messages))
	for _, message := range messages {
		if message.Role == "assistant" && strings.TrimSpace(message.Content) != "" {
			history = append(history, message.Content)
		}
	}
	return history
}

func stripChatGPTHistoricalAssistantText(current string, history []string) string {
	for _, previous := range history {
		previous = strings.TrimSpace(previous)
		if previous == "" || len(current) <= len(previous) || !strings.HasPrefix(current, previous) {
			continue
		}
		current = strings.TrimLeft(current[len(previous):], " \t\r\n")
	}
	return current
}

func chatGPTMessagesFromResponses(ctx context.Context, store *admin.Store, target upstreamTarget, payload map[string]any) ([]chatgpt.Message, error) {
	messages := []chatgpt.Message{}
	if instructions := chatGPTMessageText(payload["instructions"]); strings.TrimSpace(instructions) != "" {
		messages = append(messages, chatgpt.Message{Role: "system", Content: instructions})
	}
	switch input := payload["input"].(type) {
	case string:
		messages = append(messages, chatgpt.Message{Role: "user", Content: input})
	case []any:
		input = stripHistoricalChatGPTMedia(input)
		for _, item := range input {
			if text, ok := item.(string); ok {
				messages = append(messages, chatgpt.Message{Role: "user", Content: text})
				continue
			}
			message, _ := item.(map[string]any)
			if fmt.Sprint(message["type"]) == "function_call_output" {
				messages = append(messages, chatgpt.Message{Role: "user", Content: fmt.Sprintf("Tool result %s: %s", chatGPTMessageText(message["call_id"]), chatGPTMessageText(message["output"]))})
				continue
			}
			role := strings.TrimSpace(fmt.Sprint(message["role"]))
			if role == "" || role == "<nil>" {
				role = "user"
			}
			entry := chatgpt.Message{Role: role, Content: chatGPTMessageText(message["content"])}
			for _, link := range extractChatGPTImageLinks(message["content"]) {
				uploaded, uploadErr := uploadChatGPTImageLink(ctx, target, link)
				if uploadErr != nil {
					return nil, uploadErr
				}
				entry.Images = append(entry.Images, uploaded)
			}
			for _, ref := range extractChatGPTAttachmentRefs(message["content"]) {
				document, uploadErr := uploadChatGPTAttachment(ctx, store, target, ref)
				if uploadErr != nil {
					return nil, uploadErr
				}
				entry.Documents = append(entry.Documents, document)
			}
			for _, link := range extractChatGPTImageLinks([]any{item}) {
				uploaded, uploadErr := uploadChatGPTImageLink(ctx, target, link)
				if uploadErr != nil {
					return nil, uploadErr
				}
				entry.Images = append(entry.Images, uploaded)
			}
			messages = append(messages, entry)
		}
	case map[string]any:
		role := strings.TrimSpace(fmt.Sprint(input["role"]))
		if role == "" || role == "<nil>" {
			role = "user"
		}
		entry := chatgpt.Message{Role: role, Content: chatGPTMessageText(input["content"])}
		for _, link := range extractChatGPTImageLinks(input["content"]) {
			uploaded, uploadErr := uploadChatGPTImageLink(ctx, target, link)
			if uploadErr != nil {
				return nil, uploadErr
			}
			entry.Images = append(entry.Images, uploaded)
		}
		for _, ref := range extractChatGPTAttachmentRefs(input["content"]) {
			document, uploadErr := uploadChatGPTAttachment(ctx, store, target, ref)
			if uploadErr != nil {
				return nil, uploadErr
			}
			entry.Documents = append(entry.Documents, document)
		}
		messages = append(messages, entry)
	}
	if len(messages) == 0 {
		if prompt := chatGPTMessageText(payload["prompt"]); strings.TrimSpace(prompt) != "" {
			messages = append(messages, chatgpt.Message{Role: "user", Content: prompt})
		}
	}
	return compactChatGPTMessages(messages), nil
}

func chatGPTThinkingEffort(payload map[string]any) string {
	for _, key := range []string{"reasoning_effort", "thinking_effort"} {
		if value := strings.TrimSpace(fmt.Sprint(payload[key])); value != "" && value != "<nil>" {
			return value
		}
	}
	if reasoning, ok := payload["reasoning"].(map[string]any); ok {
		if value := strings.TrimSpace(fmt.Sprint(reasoning["effort"])); value != "" && value != "<nil>" {
			return value
		}
	}
	return ""
}

func (h *Handler) forwardChatGPT(ctx context.Context, target upstreamTarget, path string, body []byte, contentType string, readyCallbacks ...func()) (upstreamResponse, error) {
	if target.ChatGPT == nil {
		return upstreamResponse{}, fmt.Errorf("ChatGPT 后端客户端不可用")
	}
	if path == "/images/edits" {
		return h.forwardChatGPTImageEdit(ctx, target, bytes.NewReader(body), contentType, readyCallbacks...)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return upstreamResponse{}, err
	}
	model := strings.TrimSpace(fmt.Sprint(payload["model"]))
	if model == "" || model == "<nil>" {
		model = "auto"
	}
	if path == "/images/generations" {
		prompt := chatGPTMessageText(payload["prompt"])
		if strings.TrimSpace(prompt) == "" {
			return upstreamResponse{}, invalidImageInputError("prompt is required")
		}
		n := 1
		if value, ok := payload["n"].(float64); ok && value >= 1 {
			n = int(value)
		}
		prompt = chatgpt.BuildImagePrompt(prompt, chatGPTMessageText(payload["size"]), chatGPTMessageText(payload["quality"]), chatGPTMessageText(payload["output_format"]))
		results := make([]chatgpt.ImageResult, 0, n)
		conversationID := ""
		for i := 0; i < n; i++ {
			generated, currentConversationID, err := target.ChatGPT.GenerateImageWithConversation(ctx, prompt, model, nil, readyCallbacks...)
			if err != nil {
				return upstreamResponse{}, err
			}
			conversationID = currentConversationID
			results = append(results, generated...)
		}
		returnResponse := chatGPTImageResponse(prompt, results)
		returnResponse.Meta = map[string]any{"conversation_id": conversationID, "timings_ms": target.ChatGPT.LastImageTimings}
		return returnResponse, nil
	}
	effort := chatGPTThinkingEffort(payload)
	var messages []chatgpt.Message
	var messageErr error
	switch path {
	case "/responses":
		messages, messageErr = chatGPTMessagesFromResponses(ctx, h.store, target, payload)
	default:
		messages, messageErr = chatGPTMessagesFromChat(ctx, h.store, target, payload)
	}
	if messageErr != nil {
		return upstreamResponse{}, messageErr
	}
	if path == "/responses" || path == "/chat/completions" {
		if toolPrompt := buildChatGPTToolPrompt(payload["tools"]); toolPrompt != "" {
			messages = append([]chatgpt.Message{{Role: "system", Content: toolPrompt}}, messages...)
		}
	}
	if len(messages) == 0 {
		return upstreamResponse{}, fmt.Errorf("请求缺少可发送给 ChatGPT 后端的消息")
	}
	text, conversationID, err := target.ChatGPT.CollectConversation(ctx, messages, model, effort)
	if err != nil {
		if code := statusCodeFromError(err); code > 0 {
			h.resetProxySessionForStatus(code)
		}
		return upstreamResponse{}, err
	}
	rawText := text
	text = normalizeChatGPTResponseText(text, true)
	var response map[string]any
	if path == "/responses" {
		toolCalls := parseChatGPTToolCalls(rawText)
		output := []any{}
		if len(toolCalls) > 0 {
			for index, call := range toolCalls {
				output = append(output, map[string]any{
					"id":        fmt.Sprintf("fc_%s_%d", conversationID, index),
					"type":      "function_call",
					"call_id":   fmt.Sprintf("call_%s_%d", conversationID, index),
					"name":      call.Name,
					"arguments": call.Arguments,
					"status":    "completed",
				})
			}
		} else {
			output = append(output, map[string]any{
				"id": "msg_" + conversationID, "type": "message", "role": "assistant", "status": "completed",
				"content": []any{map[string]any{"type": "output_text", "text": text}},
			})
		}
		response = map[string]any{
			"id":          "resp_" + conversationID,
			"object":      "response",
			"created_at":  time.Now().Unix(),
			"status":      "completed",
			"model":       model,
			"output":      output,
			"output_text": text,
			"usage":       responsesUsagePayload(messages, text, model),
		}
	} else {
		toolCalls := parseChatGPTToolCalls(rawText)
		message := map[string]any{"role": "assistant", "content": text}
		finishReason := "stop"
		if len(toolCalls) > 0 {
			calls := make([]any, 0, len(toolCalls))
			for index, call := range toolCalls {
				calls = append(calls, map[string]any{
					"id": fmt.Sprintf("call_%s_%d", conversationID, index), "type": "function",
					"function": map[string]any{"name": call.Name, "arguments": call.Arguments},
				})
			}
			message = map[string]any{"role": "assistant", "content": nil, "tool_calls": calls}
			finishReason = "tool_calls"
		}
		rawMessages, _ := payload["messages"].([]any)
		response = map[string]any{
			"id":      newCompletionID("chatcmpl-"),
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []any{map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finishReason,
			}},
			"usage": chatCompletionUsage(rawMessages, text, model),
		}
	}
	encoded, _ := json.Marshal(response)
	return upstreamResponse{Status: http.StatusOK, Body: encoded}, nil
}

func (h *Handler) streamChatGPT(w http.ResponseWriter, r *http.Request, target upstreamTarget, path, model string, body []byte) (bool, error) {
	if target.ChatGPT == nil {
		return false, fmt.Errorf("ChatGPT 后端客户端不可用")
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return false, err
	}
	var messages []chatgpt.Message
	var err error
	if path == "/responses" {
		messages, err = chatGPTMessagesFromResponses(r.Context(), h.store, target, payload)
	} else {
		messages, err = chatGPTMessagesFromChat(r.Context(), h.store, target, payload)
	}
	if err != nil {
		return false, err
	}
	if path == "/responses" {
		if toolPrompt := buildChatGPTToolPrompt(payload["tools"]); toolPrompt != "" {
			messages = append([]chatgpt.Message{{Role: "system", Content: toolPrompt}}, messages...)
		}
	}
	stream, err := target.ChatGPT.StreamConversation(r.Context(), messages, model, chatGPTThinkingEffort(payload))
	if err != nil {
		return false, err
	}
	defer stream.Body.Close()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	id := newCompletionID("chatcmpl-")
	if path == "/responses" {
		id = newCompletionID("resp_")
	}
	created := time.Now().Unix()
	sentText := ""
	latestRawText := ""
	startedText := false
	conversationID := ""
	assistantHistory := chatGPTAssistantHistory(messages)
	parseErr := chatgpt.ParseSSE(stream.Body, func(event chatgpt.ConversationEvent) error {
		if event.ConversationID != "" {
			conversationID = event.ConversationID
		}
		if event.Error != "" {
			return errors.New(event.Error)
		}
		if event.Role != "assistant" {
			return nil
		}
		current := stripChatGPTHistoricalAssistantText(event.Text, assistantHistory)
		latestRawText = current
		current = normalizeChatGPTResponseText(current, false)
		if len(current) < len(sentText) || !strings.HasPrefix(current, sentText) {
			// 上游偶尔发送完整替换内容，无法安全计算增量时发送完整文本，避免丢字。
			sentText = ""
		}
		delta := current[len(sentText):]
		if path == "/responses" {
			if delta != "" {
				encoded, _ := json.Marshal(map[string]any{"type": "response.output_text.delta", "delta": delta})
				if _, err := fmt.Fprintf(w, "event: response.output_text.delta\ndata: %s\n\n", encoded); err != nil {
					return err
				}
				startedText = true
			}
		} else if delta != "" {
			deltaPayload := map[string]any{"content": delta}
			if !startedText {
				deltaPayload["role"] = "assistant"
			}
			chunk, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model, "choices": []any{map[string]any{"index": 0, "delta": deltaPayload, "finish_reason": nil}}})
			if _, err := fmt.Fprintf(w, "data: %s\n\n", chunk); err != nil {
				return err
			}
			startedText = true
		}
		if current != "" {
			sentText = current
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	})
	if parseErr != nil {
		return true, parseErr
	}
	finalText := normalizeChatGPTResponseText(latestRawText, true)
	if strings.HasPrefix(finalText, sentText) {
		delta := finalText[len(sentText):]
		if path == "/responses" {
			if delta != "" {
				encoded, _ := json.Marshal(map[string]any{"type": "response.output_text.delta", "delta": delta})
				if _, err := fmt.Fprintf(w, "event: response.output_text.delta\ndata: %s\n\n", encoded); err != nil {
					return true, err
				}
			}
		} else if delta != "" {
			deltaPayload := map[string]any{"content": delta}
			if !startedText {
				deltaPayload["role"] = "assistant"
			}
			chunk, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model, "choices": []any{map[string]any{"index": 0, "delta": deltaPayload, "finish_reason": nil}}})
			if _, err := fmt.Fprintf(w, "data: %s\n\n", chunk); err != nil {
				return true, err
			}
			startedText = true
		}
		sentText = finalText
		if flusher != nil {
			flusher.Flush()
		}
	}
	if path == "/responses" {
		completed, _ := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"id": id, "object": "response", "status": "completed", "model": model, "output_text": sentText, "conversation_id": conversationID, "usage": responsesUsagePayload(messages, sentText, model)}})
		if _, err := fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", completed); err != nil {
			return true, err
		}
	} else {
		if !startedText {
			empty, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model, "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": ""}, "finish_reason": nil}}})
			if _, err := fmt.Fprintf(w, "data: %s\n\n", empty); err != nil {
				return true, err
			}
		}
		stop, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model, "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}})
		if _, err := fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", stop); err != nil {
			return true, err
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
	return true, nil
}

func newCompletionID(prefix string) string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s%x", prefix, time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(buf)
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
func (h *Handler) consumeQuota(identity requestIdentity, kind string, units int64) {
	if identity.Admin || identity.Key.ID == "" {
		return
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store != nil {
		_ = store.ConsumeUserKey(identity.Key.ID, kind, units)
	}
}

// reserveQuota 在真正发起上游请求前原子预留额度。
// 管理员不受用户密钥额度限制，因此返回空预留。
func (h *Handler) reserveQuota(identity requestIdentity, kind string, units int64) (*admin.QuotaReservation, error) {
	if identity.Admin || identity.Key.ID == "" || units <= 0 {
		return nil, nil
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return nil, fmt.Errorf("用户密钥存储未初始化")
	}
	return store.ReserveUserKeyQuota(identity.Key.ID, kind, units)
}

func (h *Handler) settleQuota(reservation *admin.QuotaReservation, actualUnits int64) error {
	if reservation == nil {
		return nil
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return fmt.Errorf("用户密钥存储未初始化")
	}
	return store.SettleUserKeyQuota(reservation.ID, actualUnits)
}

func (h *Handler) settleDeliveredQuota(reservation *admin.QuotaReservation, actualUnits int64) error {
	if reservation == nil {
		return nil
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return fmt.Errorf("用户密钥存储未初始化")
	}
	markErr := store.MarkUserKeyQuotaDelivered(reservation.ID, actualUnits)
	settleErr := store.SettleUserKeyQuota(reservation.ID, actualUnits)
	if settleErr != nil {
		if markErr != nil {
			return errors.Join(markErr, settleErr)
		}
		return settleErr
	}
	return nil
}

func (h *Handler) settleQuotaWithPolicy(reservation *admin.QuotaReservation, actualUnits int64, policyFailure bool, reason, requestID string) error {
	if reservation == nil || reservation.ID == "" {
		return nil
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return fmt.Errorf("用户密钥存储未初始化")
	}
	return store.SettleUserKeyQuotaWithPolicy(reservation.ID, actualUnits, policyFailure, reason, requestID)
}

func (h *Handler) settleDeliveredQuotaWithPolicy(reservation *admin.QuotaReservation, actualUnits int64, policyFailure bool, reason, requestID string) error {
	if reservation == nil || reservation.ID == "" {
		return nil
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return fmt.Errorf("用户密钥存储未初始化")
	}
	markErr := store.MarkUserKeyQuotaDelivered(reservation.ID, actualUnits)
	settleErr := store.SettleUserKeyQuotaWithPolicy(reservation.ID, actualUnits, policyFailure, reason, requestID)
	if settleErr != nil {
		if markErr != nil {
			return errors.Join(markErr, settleErr)
		}
		return settleErr
	}
	return nil
}

func (h *Handler) releaseQuota(reservation *admin.QuotaReservation) error {
	if reservation == nil {
		return nil
	}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return fmt.Errorf("用户密钥存储未初始化")
	}
	return store.ReleaseUserKeyQuota(reservation.ID)
}

func writeQuotaReservationError(w http.ResponseWriter, err error) {
	status := http.StatusTooManyRequests
	message := "用户密钥额度不足"
	if !errors.Is(err, admin.ErrUserKeyQuotaExhausted) && !errors.Is(err, admin.ErrUserKeyImageCooldown) {
		status = http.StatusInternalServerError
		message = "额度预留失败"
	}
	writeError(w, status, message)
}

// beginLimitedRequest 在请求完成解析后先占用并发名额，再原子预留额度。
// 并发拒绝的请求不会短暂占用余额，额度拒绝时会立即释放并发名额。
func (h *Handler) beginLimitedRequest(w http.ResponseWriter, identity requestIdentity, kind string, units int64) (*admin.QuotaReservation, func(), bool) {
	release, err := h.acquireConcurrency(identity)
	if err != nil {
		writeError(w, http.StatusTooManyRequests, err.Error())
		return nil, nil, false
	}
	reservation, err := h.reserveQuota(identity, kind, units)
	if err != nil {
		release()
		writeQuotaReservationError(w, err)
		return nil, nil, false
	}
	return reservation, release, true
}

func (h *Handler) acquireConcurrency(identity requestIdentity) (func(), error) {
	if identity.admission != nil {
		return identity.admission.releaseOnce, nil
	}
	limit := identity.Key.ConcurrencyLimit
	if identity.Admin || limit <= 0 {
		return func() {}, nil
	}
	release, acquired := h.store.TryAcquireUserKeyConcurrency(identity.Key.ID, limit)
	if !acquired {
		return nil, admin.ErrUserKeyConcurrencyLimit
	}
	return release, nil
}

func (h *Handler) recordCall(identity requestIdentity, target upstreamTarget, endpoint, model string, start time.Time, statusCode int, outcome, publicError, requestText, responseText string, imageURLs []string) {
	h.recordCallWithMeta(identity, target, endpoint, model, start, statusCode, outcome, publicError, requestText, responseText, imageURLs, nil)
}

func (h *Handler) recordCallWithMeta(identity requestIdentity, target upstreamTarget, endpoint, model string, start time.Time, statusCode int, outcome, publicError, requestText, responseText string, imageURLs []string, meta map[string]any) {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return
	}
	role, keyID, keyName := "admin", "admin", "管理员"
	if !identity.Admin {
		role = "user"
		keyID = identity.Key.ID
		keyName = identity.Key.Name
	}
	duration := time.Since(start).Milliseconds()
	requestPreview := truncate(requestText, 8192)
	requestFull := truncate(requestText, 65536)
	publicError = admin.SanitizeDiagnosticText(truncate(publicError, 8192))
	responseStored := admin.SanitizeDiagnosticText(truncate(responseText, 65536))
	requestTruncated := len([]rune(requestText)) > len([]rune(requestFull))
	business := "chat"
	if strings.Contains(endpoint, "/images/edits") {
		business = "image_edit"
	} else if strings.Contains(endpoint, "/images/generations") {
		business = "image_generation"
	} else if strings.Contains(endpoint, "/responses") {
		business = "responses"
	} else if strings.Contains(endpoint, "/messages") {
		business = "messages"
	} else if strings.Contains(endpoint, "/search") {
		business = "search"
	} else if strings.Contains(endpoint, "/files") || strings.Contains(endpoint, "/file") {
		business = "file"
	} else if strings.Contains(endpoint, "/chat/completions") && strings.Contains(strings.ToLower(model), "image") {
		business = "image_chat"
	}
	timings := map[string]int{"total_ms": int(duration)}
	conversationID := ""
	recordMeta := map[string]any{}
	if meta != nil {
		if value := strings.TrimSpace(fmt.Sprint(meta["business"])); value != "" && value != "<nil>" {
			business = value
		}
		if value, ok := meta["timings_ms"].(map[string]int); ok {
			for key, value := range value {
				timings[key] = value
			}
		}
		if value, ok := meta["timings_ms"].(map[string]any); ok {
			for key, raw := range value {
				timings[key] = toInt(raw, 0)
			}
		}
		conversationID = fmt.Sprint(meta["conversation_id"])
		if conversationID == "<nil>" {
			conversationID = ""
		}
		for _, key := range []string{"request_meta", "request_shape", "metrics", "perf", "monitor", "events", "step_states", "image_results", "result_images", "error_code", "image_result_status", "attempts", "attempt_count", "switch_count"} {
			if value, exists := meta[key]; exists {
				recordMeta[key] = value
			}
		}
	}
	errorCode := textValue(recordMeta["error_code"])
	if errorCode == "" && meta != nil {
		errorCode = textValue(meta["failure_code"])
	}
	outcome = admin.NormalizeCallOutcome(statusCode, outcome, errorCode)
	attempt := map[string]any{"slot": 1, "attempt": 1, "account_email": target.Email, "conversation_id": conversationID, "status": outcome, "outcome": outcome, "result_status": map[bool]string{true: "success", false: "failed"}[outcome == "success"], "duration_ms": duration, "status_code": statusCode, "error_code": errorCode, "error_label": "", "public_error": publicError, "internal_error": "", "upstream_error": publicError, "upstream_text": "", "switched_account": false, "presentation": map[string]any{"status": map[string]any{"label": outcome, "tone": map[bool]string{true: "success", false: "danger"}[outcome == "success"]}, "failure_label": "", "marker_tone": map[bool]string{true: "success", false: "danger"}[outcome == "success"], "switch_label": "", "error_code_text": "", "status_code_text": fmt.Sprint(statusCode), "show_failure": outcome != "success", "show_error_details": publicError != "", "timeline": map[string]any{"segments": []any{}, "legend_items": []any{}, "groups": []any{}}}, "timings_ms": timings, "monitor": map[string]any{}}
	for key, value := range admin.ImageFailureDiagnostics(errorCode) {
		if key == "status_code" {
			continue
		}
		attempt[key] = value
	}
	attempts := []any{attempt}
	if meta != nil {
		switch values := meta["attempts"].(type) {
		case []map[string]any:
			if len(values) > 0 {
				attempts = make([]any, 0, len(values))
				for _, value := range values {
					attempts = append(attempts, value)
				}
			}
		case []any:
			if len(values) > 0 {
				attempts = values
			}
		}
	}
	switchCount := 0
	for _, rawAttempt := range attempts {
		if item, ok := rawAttempt.(map[string]any); ok {
			if switched, ok := item["switched_account"].(bool); ok && switched {
				switchCount++
			}
		}
	}
	if len(attempts) == 1 {
		if only, ok := attempts[0].(map[string]any); ok {
			monitor, hasMonitor := only["monitor"].(map[string]any)
			if hasMonitor && len(monitor) > 0 {
				if _, exists := recordMeta["monitor"]; !exists {
					recordMeta["monitor"] = monitor
				}
			}
			mergeTiming := func(raw any) {
				switch values := raw.(type) {
				case map[string]int:
					for key, value := range values {
						if strings.HasSuffix(key, "_ms") && value > timings[key] {
							timings[key] = value
						}
					}
				case map[string]any:
					for key, rawValue := range values {
						if !strings.HasSuffix(key, "_ms") {
							continue
						}
						if value := toInt(rawValue, 0); value > timings[key] {
							timings[key] = value
						}
					}
				}
			}
			mergeTiming(only["timings_ms"])
			if hasMonitor {
				mergeTiming(monitor["metrics"])
			}
		}
	}
	imageRequested := len(imageURLs)
	if meta != nil && toInt(meta["image_requested_count"], 0) > 0 {
		imageRequested = toInt(meta["image_requested_count"], imageRequested)
	}
	imageSucceeded := len(imageURLs)
	if meta != nil && toInt(meta["image_succeeded_count"], 0) >= 0 {
		if _, exists := meta["image_succeeded_count"]; exists {
			imageSucceeded = toInt(meta["image_succeeded_count"], imageSucceeded)
		}
	}
	if imageRequested > 0 {
		recordMeta["image_requested_count"] = imageRequested
		recordMeta["image_succeeded_count"] = imageSucceeded
		recordMeta["image_failed_count"] = max(0, imageRequested-imageSucceeded)
	}
	record := map[string]any{"id": fmt.Sprintf("call_%d", time.Now().UnixNano()), "started_at": logBeijingTimestamp(start), "ended_at": logBeijingTimestamp(time.Now()), "duration_ms": duration, "endpoint": endpoint, "model": model, "key_id": keyID, "key_name": keyName, "role": role, "account_email": target.Email, "conversation_id": conversationID, "status_code": statusCode, "outcome": outcome, "public_error": publicError, "business": business, "summary": logSummaryText(business, outcome), "request_text": requestPreview, "request_text_full": requestFull, "request_text_truncated": requestTruncated, "response_text": responseStored, "image_urls": imageURLs, "attempts": attempts, "attempt_count": len(attempts), "switch_count": switchCount, "timings_ms": timings, "metrics": timings, "image_requested_count": imageRequested, "image_succeeded_count": imageSucceeded, "image_failed_count": max(0, imageRequested-imageSucceeded)}
	for key, value := range recordMeta {
		record[key] = value
	}
	_ = store.RecordCall(record)
}

var logBeijingTime = time.FixedZone("Asia/Shanghai", 8*60*60)

func logBeijingTimestamp(value time.Time) string {
	return value.In(logBeijingTime).Format(time.RFC3339Nano)
}
func logSummaryText(business, outcome string) string {
	prefix := map[string]string{
		"image_generation": "文生图", "image_edit": "图生图", "image_chat": "对话生图",
		"chat": "对话", "responses": "响应", "messages": "Messages", "search": "搜索", "file": "文件",
	}[business]
	if prefix == "" {
		prefix = "调用"
	}
	suffix := map[string]string{"success": "调用完成", "failed": "调用失败", "partial_success": "部分完成", "rate_limited": "触发限流", "text_review": "返回文本", "client_canceled": "调用已取消"}[outcome]
	if suffix == "" {
		suffix = "调用完成"
	}
	return prefix + suffix
}
func chatGPTImageResponse(prompt string, results []chatgpt.ImageResult) upstreamResponse {
	return upstreamResponse{Status: http.StatusOK, Images: results, ImagePrompt: prompt}
}

func (h *Handler) forwardChatGPTImageEdit(ctx context.Context, target upstreamTarget, body io.Reader, contentType string, readyCallbacks ...func()) (upstreamResponse, error) {
	fields := map[string]string{}
	images := []imageEditInput{}
	defer func() { cleanupImageEditInputs(images) }()
	mediaType, params, _ := mime.ParseMediaType(contentType)
	if mediaType == "multipart/form-data" && strings.TrimSpace(params["boundary"]) != "" {
		reader := multipart.NewReader(body, params["boundary"])
		var err error
		images, _, err = collectChatGPTImageEditSources(ctx, target, reader, fields)
		if err != nil {
			return upstreamResponse{}, err
		}
	} else {
		encodedBody, err := io.ReadAll(io.LimitReader(body, (224<<20)+1))
		if err != nil {
			return upstreamResponse{}, err
		}
		if len(encodedBody) > 224<<20 {
			return upstreamResponse{}, invalidImageInputError("图片编辑请求超过大小限制")
		}
		var payload map[string]any
		if err := json.Unmarshal(encodedBody, &payload); err != nil {
			return upstreamResponse{}, invalidImageInputError("invalid JSON body")
		}
		for _, key := range []string{"prompt", "model", "size", "quality", "output_format", "n"} {
			if value := firstValue(payload[key], ""); value != "" {
				fields[key] = value
			}
		}
		for _, key := range []string{"images", "image", "image_url"} {
			if value, ok := payload[key]; ok {
				items, parseErr := parseImageSourceValue(ctx, target, value, "image.png")
				if parseErr != nil {
					return upstreamResponse{}, parseErr
				}
				images = append(images, items...)
			}
		}
		masks := []imageEditInput{}
		defer cleanupImageEditInputs(masks)
		if value, ok := payload["mask"]; ok {
			items, parseErr := parseImageSourceValue(ctx, target, value, "mask.png")
			if parseErr != nil {
				return upstreamResponse{}, parseErr
			}
			masks = append(masks, items...)
		}
		if err := validateImageInputList(images); err != nil {
			return upstreamResponse{}, err
		}
		if err := validateImageInputList(masks); err != nil {
			return upstreamResponse{}, err
		}
		if len(images) == 0 {
			return upstreamResponse{}, invalidImageInputError("image file or image_url is required")
		}
		images, err = compositeImageEditInputs(images, masks)
		if err != nil {
			return upstreamResponse{}, err
		}
	}
	if len(images) == 0 {
		return upstreamResponse{}, invalidImageInputError("image file or image_url is required")
	}
	prompt := strings.TrimSpace(fields["prompt"])
	if prompt == "" {
		return upstreamResponse{}, invalidImageInputError("prompt is required")
	}
	model := strings.TrimSpace(fields["model"])
	if model == "" {
		model = "gpt-image-2"
	}
	outputFormat := strings.TrimSpace(fields["output_format"])
	if outputFormat == "" {
		outputFormat = "png"
	}
	size := strings.TrimSpace(fields["size"])
	quality := strings.TrimSpace(fields["quality"])
	n := 1
	if parsed, err := strconv.Atoi(strings.TrimSpace(fields["n"])); err == nil && parsed >= 1 {
		n = parsed
	}
	references := make([]chatgpt.UploadedFile, 0, len(images))
	inputImageTokens := 0
	for _, image := range images {
		data, readErr := image.readBytes()
		if readErr != nil {
			return upstreamResponse{}, invalidImageInputError("图片输入读取失败")
		}
		inputImageTokens += imageInputDataTokens(data)
		uploaded, err := target.ChatGPT.UploadImage(ctx, data, image.filename)
		if err != nil {
			return upstreamResponse{}, err
		}
		references = append(references, uploaded)
	}
	prompt = chatgpt.BuildImagePrompt(prompt, size, quality, outputFormat)
	results := make([]chatgpt.ImageResult, 0, n)
	for i := 0; i < n; i++ {
		generated, err := target.ChatGPT.GenerateImage(ctx, prompt, model, references, readyCallbacks...)
		if err != nil {
			return upstreamResponse{}, err
		}
		results = append(results, generated...)
	}
	response := chatGPTImageResponse(prompt, results)
	response.Meta = map[string]any{"input_image_tokens": inputImageTokens}
	return response, nil
}

func (h *Handler) resetProxyClearance() {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store != nil {
		store.ResetProxyClearance()
	}
}

func (h *Handler) resetProxySessionForStatus(statusCode int) {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store != nil && store.ShouldResetProxySession(statusCode) {
		store.ResetProxyClearance()
	}
}

func statusCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	text := err.Error()
	index := strings.Index(text, "HTTP ")
	if index < 0 {
		return 0
	}
	rest := text[index+len("HTTP "):]
	if len(rest) < 3 {
		return 0
	}
	code := 0
	for _, ch := range rest[:3] {
		if ch < '0' || ch > '9' {
			return 0
		}
		code = code*10 + int(ch-'0')
	}
	return code
}

func extractChatGPTAttachmentRefs(content any) []map[string]any {
	refs := []map[string]any{}
	list, ok := content.([]any)
	if !ok {
		return refs
	}
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		kind := fmt.Sprint(item["type"])
		if kind == "attachment" || kind == "file" {
			refs = append(refs, item)
		}
	}
	return refs
}

func uploadChatGPTAttachment(ctx context.Context, store *admin.Store, target upstreamTarget, ref map[string]any) (chatgpt.UploadedDocument, error) {
	if store == nil || target.ChatGPT == nil {
		return chatgpt.UploadedDocument{}, fmt.Errorf("附件存储不可用")
	}
	id := chatGPTMessageText(ref["id"])
	if id == "" {
		id = chatGPTMessageText(ref["file_id"])
	}
	if !strings.HasPrefix(id, "att_") {
		return chatgpt.UploadedDocument{}, fmt.Errorf("仅支持本地上传的附件")
	}
	data, err := os.ReadFile(filepath.Join(store.DataDirectory(), "attachments", id+".bin"))
	if err != nil {
		return chatgpt.UploadedDocument{}, err
	}
	name := chatGPTMessageText(ref["name"])
	mimeType := chatGPTMessageText(ref["mime"])
	if name == "" {
		name = id + ".bin"
	}
	return target.ChatGPT.UploadDocument(ctx, data, name, mimeType)
}
