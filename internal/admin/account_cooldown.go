package admin

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// RecordImageAccountResult 记录一次图片上游尝试，供账号轮询、管理面板和监控共用。
// 仅对明确的账号级错误改变账号状态；普通上游 5xx 不会把账号永久标记为异常。
func (s *Store) RecordImageAccountResult(accountID string, success bool, statusCode int, detail string, failureCode ...string) {
	code := ""
	if len(failureCode) > 0 {
		code = strings.ToLower(strings.TrimSpace(failureCode[0]))
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return
	}
	account, err := s.GetUpstreamAccount(accountID)
	if err != nil {
		return
	}
	now := time.Now().Unix()
	account.Data["last_used_at"] = now
	if success {
		account.Data["success"] = accountInt(account.Data, "success", 0) + 1
		account.Data["last_error"] = ""
		if accountText(account.Data, "status") != "禁用" && accountText(account.Data, "status") != "异常" {
			account.Data["status"] = "正常"
			account.Data["status_reason_code"] = ""
			account.Data["status_reason"] = ""
			account.Data["cooldown_until"] = nil
			account.Data["restore_at"] = nil
		}
	} else {
		account.Data["fail"] = accountInt(account.Data, "fail", 0) + 1
		account.Data["last_error"] = truncateText(detail, 500)
		account.Data["last_error_at"] = now
		// Python 项目只把明确的 401 认证失效归为账号异常；403 可能是
		// Cloudflare/出口策略拒绝，不能直接停用账号，否则会破坏账号轮询。
		policy := imagePolicy(code)
		if code == "auth_invalid" || statusCode == 401 {
			account.Data["status"] = "异常"
			account.Data["status_reason_code"] = "auth_invalid"
			account.Data["status_reason"] = "账号认证失败"
		} else if code == "image_quota_exhausted" || code == "rate_limited" || code == "file_upload_throttled" {
			seconds := parseCooldownSeconds(detail, 60)
			account.Data["status"] = "限流"
			account.Data["cooldown_until"] = now + int64(seconds)
			account.Data["restore_at"] = now + int64(seconds)
			account.Data["cooldown_reason"] = code
			account.Data["status_reason_code"] = code
			account.Data["last_remote_check_event"] = "image_rate_limited"
			if code == "image_quota_exhausted" {
				account.Data["quota"] = 0
				account.Data["image_quota_unknown"] = false
				account.Data["status_reason"] = "图片额度已用尽"
			} else {
				account.Data["status_reason"] = "上游限流"
			}
		} else if policy.VerifyAccount {
			// 未确认账号失效的临时错误只进入远程核验，不把账号永久改为异常。
			if accountText(account.Data, "status") == "正常" {
				account.Data["last_remote_check_result"] = "pending"
				account.Data["pending_auth_scope"] = "image"
			}
		}
	}
	_ = s.updateUpstreamAccount(account.ManagementID, account.AccessToken, account.RefreshToken, account.Data)
}

var (
	retryAfterRe   = regexp.MustCompile(`(?i)retry[-_ ]?after["']?\s*[:=]\s*"?(\d+)`)
	relativeWaitRe = regexp.MustCompile(`(?i)(?:try again|retry|reset[s]?|恢复|重试)\s*(?:in|after)?\s*(\d+)\s*(second|minute|hour|sec|min|s|m|h)`)
)

// parseCooldownSeconds 从上游错误文本中解析冷却时间（秒），无法解析时返回默认值。
func parseCooldownSeconds(message string, fallback int) int {
	if fallback <= 0 {
		fallback = 60
	}
	lower := strings.ToLower(message)
	if match := retryAfterRe.FindStringSubmatch(lower); len(match) >= 2 {
		if value, err := strconv.Atoi(match[1]); err == nil && value > 0 {
			return clampCooldown(value)
		}
	}
	if match := relativeWaitRe.FindStringSubmatch(lower); len(match) >= 3 {
		value, _ := strconv.Atoi(match[1])
		unit := match[2]
		switch {
		case strings.HasPrefix(unit, "h") || strings.HasPrefix(unit, "hour"):
			value *= 3600
		case strings.HasPrefix(unit, "m") || strings.HasPrefix(unit, "min"):
			value *= 60
		}
		if value > 0 {
			return clampCooldown(value)
		}
	}
	if strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests") || strings.Contains(lower, "限流") || strings.Contains(lower, "quota") {
		return clampCooldown(fallback)
	}
	return 0
}

func clampCooldown(seconds int) int {
	if seconds < 30 {
		return 30
	}
	if seconds > 86400 {
		return 86400
	}
	return seconds
}

// MarkAccountCooldown 把账号标记为冷却中，后续请求在冷却期内跳过该账号。
func (s *Store) MarkAccountCooldown(accountID string, seconds int) {
	if strings.TrimSpace(accountID) == "" || seconds <= 0 {
		return
	}
	account, err := s.GetUpstreamAccount(accountID)
	if err != nil {
		return
	}
	until := time.Now().Unix() + int64(clampCooldown(seconds))
	account.Data["status"] = "限流"
	account.Data["cooldown_until"] = until
	account.Data["restore_at"] = until
	account.Data["cooldown_reason"] = "rate_limited"
	account.Data["status_reason_code"] = "upstream_rate_limited"
	account.Data["status_reason"] = "上游限流"
	account.Data["last_remote_check_event"] = "image_rate_limited"
	_ = s.updateUpstreamAccount(account.ManagementID, account.AccessToken, account.RefreshToken, account.Data)
}

// AccountCooldownUntil 返回账号冷却截止时间（unix 秒），未设置返回 0。
var quotaResetTimeRe = regexp.MustCompile(`(今天|明天|后天)?\s*(\d{1,2})[:：](\d{2})`)

func parseQuotaResetTime(message string, now time.Time) (time.Time, bool) {
	matches := quotaResetTimeRe.FindAllStringSubmatch(message, -1)
	localNow := now.In(beijingTime)
	for _, match := range matches {
		hour, errHour := strconv.Atoi(match[2])
		minute, errMinute := strconv.Atoi(match[3])
		if errHour != nil || errMinute != nil || hour > 23 || minute > 59 {
			continue
		}
		dayOffset := 0
		switch match[1] {
		case "明天":
			dayOffset = 1
		case "后天":
			dayOffset = 2
		}
		target := time.Date(localNow.Year(), localNow.Month(), localNow.Day()+dayOffset, hour, minute, 0, 0, beijingTime)
		if match[1] == "" && !target.After(localNow) {
			target = target.AddDate(0, 0, 1)
		}
		if target.After(now) {
			return target, true
		}
	}
	return time.Time{}, false
}

// MarkAccountQuotaCooldown 按上游明确给出的恢复时间暂停图片账号，避免持续重复命中额度耗尽的账号。
func (s *Store) MarkAccountQuotaCooldown(accountID string, until time.Time, detail string) {
	if strings.TrimSpace(accountID) == "" || !until.After(time.Now()) {
		return
	}
	account, err := s.GetUpstreamAccount(accountID)
	if err != nil {
		return
	}
	now := time.Now()
	account.Data["status"] = "限流"
	account.Data["cooldown_until"] = until.Unix()
	account.Data["cooldown_reason"] = "image_quota_exhausted"
	account.Data["status_reason_code"] = "image_quota_exhausted"
	account.Data["status_reason"] = "图片额度已用尽"
	account.Data["restore_at"] = beijingTimestamp(until)
	account.Data["quota"] = 0
	account.Data["image_quota_unknown"] = false
	account.Data["last_error"] = truncateText(detail, 500)
	account.Data["last_error_at"] = now.Unix()
	_ = s.updateUpstreamAccount(account.ManagementID, account.AccessToken, account.RefreshToken, account.Data)
}

func AccountCooldownUntil(data map[string]any) int64 {
	switch value := data["cooldown_until"].(type) {
	case float64:
		return int64(value)
	case int64:
		return value
	case int:
		return int64(value)
	case string:
		parsed, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return parsed
	}
	return 0
}
