package admin

import (
	"context"
	"os"
	"strings"
	"time"

	"chatgptapi/internal/logging"
)

// startBackgroundMaintenance 启动定时清理与账号生命周期巡检。
func (h *Handler) startBackgroundMaintenance(ctx context.Context) {
	go h.retentionCleanupLoop(ctx)
	go h.accountLifecycleLoop(ctx)
	go h.warmUpProxyClearance(ctx)
}

// warmUpProxyClearance 在启用 FlareSolverr 且设置 warm_up_on_start 时预热 clearance。
func (h *Handler) warmUpProxyClearance(ctx context.Context) {
	effective, _, _, _ := h.store.settingsSnapshot()
	runtimeConfig, _ := effective["proxy_runtime"].(map[string]any)
	if runtimeConfig["enabled"] != true {
		return
	}
	clearance, _ := runtimeConfig["clearance"].(map[string]any)
	if clearance == nil || clearance["enabled"] != true || clearance["warm_up_on_start"] != true {
		return
	}
	if strings.ToLower(strings.TrimSpace(textValue(clearance["mode"]))) != "flaresolverr" {
		return
	}
	target := "https://chatgpt.com"
	if base := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_CHATGPT_BASE_URL")); base != "" {
		target = base
	}
	_, _ = h.store.ProxyClearanceForTarget(target)
}

func (h *Handler) retentionCleanupLoop(ctx context.Context) {
	// 启动后先执行一次清理，随后按设置中的间隔周期执行。
	h.cleanupEphemeralState()
	h.runScheduledImageCleanup()
	h.runScheduledLogCleanup(ctx)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	lastImageCleanup := time.Now()
	lastLogCleanup := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.cleanupEphemeralState()
			effective, _, _, _ := h.store.settingsSnapshot()
			imageInterval := toInt(effective["image_cleanup_interval_minutes"], 30)
			logInterval := toInt(effective["log_cleanup_interval_minutes"], 30)
			if imageInterval < 1 {
				imageInterval = 30
			}
			if logInterval < 1 {
				logInterval = 30
			}
			now := time.Now()
			if now.Sub(lastImageCleanup) >= time.Duration(imageInterval)*time.Minute {
				lastImageCleanup = now
				h.runScheduledImageCleanup()
			}
			if now.Sub(lastLogCleanup) >= time.Duration(logInterval)*time.Minute {
				lastLogCleanup = now
				h.runScheduledLogCleanup(ctx)
			}
		}
	}
}

func (h *Handler) runScheduledImageCleanup() {
	effective, _, _, err := h.store.settingsSnapshot()
	if err != nil {
		logging.Errorf("读取图片清理设置失败：%v", err)
		return
	}
	hours := toInt(effective["image_retention_hours"], 24)
	if hours < 1 {
		hours = 24
	}
	if _, _, err := h.store.cleanupExpiredImages(hours); err != nil {
		logging.Errorf("定时清理图片失败：%v", err)
	}
}

func (h *Handler) runScheduledLogCleanup(ctx context.Context) {
	effective, _, _, err := h.store.settingsSnapshot()
	if err != nil {
		logging.Errorf("读取日志清理设置失败：%v", err)
		return
	}
	hours := toInt(effective["log_retention_hours"], 24)
	if hours < 1 {
		hours = 24
	}
	cutoff := time.Now().UTC().Add(-time.Duration(hours) * time.Hour)
	if _, _, err := h.store.cleanupCallRecords(ctx, cutoff, true); err != nil && ctx.Err() == nil {
		logging.Errorf("定时清理日志失败：%v", err)
	}
}

func (h *Handler) accountLifecycleLoop(ctx context.Context) {
	h.cleanupAutoRemoveAccounts()
	h.runAccountLifecycle()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	lastRun := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			effective, _, _, _ := h.store.settingsSnapshot()
			interval := toInt(effective["refresh_account_interval_minute"], 5)
			if interval < 1 {
				interval = 5
			}
			if time.Since(lastRun) < time.Duration(interval)*time.Minute {
				continue
			}
			lastRun = time.Now()
			h.runAccountLifecycle()
			h.cleanupAutoRemoveAccounts()
		}
	}
}

func (h *Handler) runAccountLifecycle() {
	now := time.Now().Unix()
	_ = h.store.ForEachUpstreamAccount(context.Background(), func(account UpstreamAccount) error {
		status := accountText(account.Data, "status")
		if status == "禁用" {
			return nil
		}
		// 待验证账号恢复。
		if accountText(account.Data, "last_remote_check_result") == "pending" && accountText(account.Data, "pending_auth_scope") == "image" {
			_ = h.syncAccount(&account)
			return nil
		}
		// 临期 Access Token 自动续期，避免批量失效。
		_, expiresAt := accountTokenTimestamps(account.AccessToken)
		lastRefresh := accountNumericTimestamp(account.Data, "last_token_refresh_at")
		refreshInvalid := accountNumericTimestamp(account.Data, "refresh_token_invalid_at") > 0
		if (status == "" || status == "正常" || status == "限流") && accountText(account.Data, "last_remote_check_result") != "pending" &&
			!refreshInvalid && expiresAt > 0 && expiresAt-now <= 86400 && account.RefreshToken != "" && now-lastRefresh >= 600 {
			_ = h.refreshAccountToken(&account)
		}
		// 限流账号定时同步，恢复后自动转回正常状态。
		if status == "限流" {
			// 已知图片额度归零时保留上游给出的恢复时间，到期后再远程核验，
			// 避免在恢复窗口内按巡检周期重复请求上游。
			if restoreAt := accountNumericTimestamp(account.Data, "restore_at"); restoreAt > now {
				return nil
			}
			_ = h.syncAccount(&account)
		}
		return nil
	})
}

func accountNumericTimestamp(data map[string]any, key string) int64 {
	return timestampSeconds(data[key])
}

func timestampSeconds(value any) int64 {
	switch value := value.(type) {
	case float64:
		return timestampMillisecondsToSeconds(int64(value))
	case int64:
		return timestampMillisecondsToSeconds(value)
	case int:
		return timestampMillisecondsToSeconds(int64(value))
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
			if parsed, err := time.Parse(layout, strings.TrimSpace(value)); err == nil {
				return parsed.Unix()
			}
		}
	default:
		return 0
	}
	return 0
}

func timestampMillisecondsToSeconds(value int64) int64 {
	if value > 10_000_000_000 {
		return value / 1000
	}
	return value
}

// cleanupAutoRemoveAccounts 按设置自动移除异常/限流账号。
func (h *Handler) cleanupAutoRemoveAccounts() {
	effective, _, _, _ := h.store.settingsSnapshot()
	removeInvalid := effective["auto_remove_invalid_accounts"] == true
	removeRate := effective["auto_remove_rate_limited_accounts"] == true
	if !removeInvalid && !removeRate {
		return
	}
	removeIDs := make([]string, 0)
	err := h.store.ForEachUpstreamAccount(context.Background(), func(account UpstreamAccount) error {
		status := accountText(account.Data, "status")
		if status == "异常" && removeInvalid || status == "限流" && removeRate && !isTimedImageRateLimit(account.Data) {
			removeIDs = append(removeIDs, account.ManagementID)
		}
		return nil
	})
	if err != nil {
		return
	}
	for start := 0; start < len(removeIDs); start += upstreamAccountBatchSize {
		end := min(start+upstreamAccountBatchSize, len(removeIDs))
		_, _ = h.store.DeleteUpstreamAccountBatch(removeIDs[start:end])
	}
}

// cleanupEphemeralState 清理已经超过原有过期时限的 OAuth 会话和账号操作进度。
func (h *Handler) cleanupEphemeralState() {
	now := time.Now()
	h.oauthMu.Lock()
	for id, session := range h.oauth {
		if now.Sub(session.CreatedAt) > 10*time.Minute {
			delete(h.oauth, id)
		}
	}
	h.oauthMu.Unlock()

	h.progressMu.Lock()
	for id, createdAt := range h.progressAt {
		if now.Sub(createdAt) >= 10*time.Minute {
			delete(h.progressAt, id)
			delete(h.progress, id)
		}
	}
	h.progressMu.Unlock()
}
