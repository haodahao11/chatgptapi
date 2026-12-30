package admin

import (
	"database/sql"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// RecordImageAccountResult 记录一次图片上游尝试，供账号轮询、管理面板和监控共用。
// 仅对明确的账号级错误改变账号状态；普通上游 5xx 不会把账号永久标记为异常。
func (s *Store) RecordImageAccountResult(accountID string, success bool, statusCode int, detail string, failureCode ...string) {
	if success {
		_ = s.RecordImageAccountResultWithQuota(accountID, true, statusCode, detail, 0, nil, failureCode...)
		return
	}
	_ = s.recordImageAccountFailure(accountID, statusCode, detail, failureCode...)
}

func (s *Store) recordImageAccountFailure(accountID string, statusCode int, detail string, failureCode ...string) error {
	code := ""
	if len(failureCode) > 0 {
		code = strings.ToLower(strings.TrimSpace(failureCode[0]))
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil
	}
	if code == "account_quota_exhausted" || code == "insufficient_quota" || code == "quota_exhausted" {
		code = "image_quota_exhausted"
	} else if code == "upstream_rate_limited" || code == "429" {
		code = "rate_limited"
	}
	rateLimited := statusCode == 429 || isRateLimitedOutcomeCode(code)
	if statusCode == 429 && code != "image_quota_exhausted" {
		code = "rate_limited"
	}
	countFailure := shouldCountImageAccountFailure(statusCode, code, detail) || rateLimited || code == "image_quota_exhausted"
	if !countFailure && !rateLimited {
		return nil
	}
	nowTime := time.Now()
	now := nowTime.Unix()
	dataExpr := `json_set(data,
  '$.last_used_at', ?,
  '$.last_error', ?,
  '$.last_error_at', ?)`
	args := []any{now, truncateText(detail, 500), now}
	if countFailure {
		dataExpr = `json_set(` + dataExpr + `,
  '$.fail', CAST(COALESCE(json_extract(data,'$.fail'),0) AS INTEGER)+1)`
	}
	// Python 项目只把明确的 401 认证失效归为账号异常；403 可能是
	// Cloudflare/出口策略拒绝，不能直接停用账号，否则会破坏账号轮询。
	policy := imagePolicy(code)
	if code == "auth_invalid" || statusCode == 401 {
		dataExpr = `json_set(` + dataExpr + `,
	  '$.status', '异常', '$.status_reason_code', 'auth_invalid', '$.status_reason', '账号认证失败')`
	} else if code == "image_quota_exhausted" || code == "rate_limited" || code == "file_upload_throttled" {
		seconds := parseCooldownSeconds(detail, 60)
		if code == "image_quota_exhausted" && seconds <= 0 {
			seconds = 60
		}
		resetAt := now + int64(seconds)
		if code == "image_quota_exhausted" {
			if upstreamReset, ok := parseQuotaResetTime(detail, nowTime); ok {
				resetAt = upstreamReset.Unix()
			}
		}
		statusReason := "上游限流"
		quotaExpr := `json_extract(data,'$.quota')`
		unknownExpr := `json_extract(data,'$.image_quota_unknown')`
		syncRequiredExpr := ""
		if code == "image_quota_exhausted" {
			quotaExpr = `0`
			unknownExpr = `0`
			statusReason = "图片额度已用尽"
			syncRequiredExpr = `, '$.image_quota_sync_required', json('true')`
		}
		lastCheckEvent := "image_rate_limited"
		if code == "image_quota_exhausted" {
			lastCheckEvent = "image_quota_exhausted"
		}
		dataExpr = `json_set(` + dataExpr + `,
  '$.status', '限流', '$.cooldown_until', ?, '$.restore_at', ?,
	  '$.cooldown_reason', ?, '$.status_reason_code', ?, '$.last_remote_check_event', '` + lastCheckEvent + `',
	  '$.status_reason', ?, '$.quota', ` + quotaExpr + `, '$.image_quota_unknown', ` + unknownExpr + syncRequiredExpr + `)`
		args = append(args, resetAt, resetAt, code, code, statusReason)
	} else if policy.VerifyAccount {
		// 未确认账号失效的临时错误只进入远程核验，不把账号永久改为异常。
		dataExpr = `json_set(` + dataExpr + `,
  '$.last_remote_check_result', CASE WHEN COALESCE(json_extract(data,'$.status'),'')='正常' THEN 'pending' ELSE json_extract(data,'$.last_remote_check_result') END,
  '$.pending_auth_scope', CASE WHEN COALESCE(json_extract(data,'$.status'),'')='正常' THEN 'image' ELSE json_extract(data,'$.pending_auth_scope') END)`
	}
	args = append(args, nowTime.UTC().Format(time.RFC3339Nano), accountID)
	result, err := s.db.Exec(`UPDATE upstream_accounts SET data=`+dataExpr+`,updated_at=? WHERE management_id=?`, args...)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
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
// MarkAccountImageQuotaSyncRequired 标记图片额度需要同步，保留账号当前状态用于对话链路。
func (s *Store) MarkAccountImageQuotaSyncRequired(accountID string) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return
	}
	_, _ = s.db.Exec(`UPDATE upstream_accounts SET data=json_set(data,'$.image_quota_sync_required',json('true')),updated_at=? WHERE management_id=?`, time.Now().UTC().Format(time.RFC3339Nano), accountID)
}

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
	account.Data["image_quota_sync_required"] = true
	_ = s.updateUpstreamAccount(account.ManagementID, account.AccessToken, account.RefreshToken, account.Data)
}

// AccountCooldownUntil 返回账号冷却截止时间（unix 秒），未设置返回 0。
var (
	quotaResetTimeRe = regexp.MustCompile(`(今天|明天|后天)?\s*(\d{1,2})[:：](\d{2})`)
	quotaResetDateTimeRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]\d{2}:?\d{2})?`)
	quotaResetEpochRe = regexp.MustCompile(`(?i)(?:reset(?:_at|s_at)?|restore(?:_at|s_at)?|恢复时间|重置时间)[^0-9]{0,16}(\d{10,13})\b`)
)

func parseQuotaResetTime(message string, now time.Time) (time.Time, bool) {
	for _, value := range quotaResetDateTimeRe.FindAllString(message, -1) {
		layouts := []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999Z0700", "2006-01-02T15:04Z07:00", "2006-01-02T15:04Z0700"}
		for _, layout := range layouts {
			if target, err := time.Parse(layout, value); err == nil && target.After(now) {
				return target, true
			}
		}
		for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
			if target, err := time.ParseInLocation(layout, value, beijingTime); err == nil && target.After(now) {
				return target, true
			}
		}
	}
	if match := quotaResetEpochRe.FindStringSubmatch(message); len(match) == 2 {
		if epoch, err := strconv.ParseInt(match[1], 10, 64); err == nil {
			if epoch >= 1_000_000_000_000 {
				epoch /= 1000
			}
			target := time.Unix(epoch, 0)
			if target.After(now) {
				return target, true
			}
		}
	}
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
	account.Data["last_remote_check_event"] = "image_quota_exhausted"
	account.Data["quota"] = 0
	account.Data["image_quota_unknown"] = false
	account.Data["image_quota_sync_required"] = true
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

func isTimedImageRateLimit(data map[string]any) bool {
	return accountText(data, "status") == "限流" &&
		accountText(data, "last_remote_check_event") == "image_rate_limited" &&
		accountNumericTimestamp(data, "restore_at") > 0
}
