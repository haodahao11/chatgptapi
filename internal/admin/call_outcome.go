package admin

import (
	"net/http"
	"strings"
)

// NormalizeCallOutcome 对齐 Python call_outcome：官方限制和策略文本不计为失败。
func NormalizeCallOutcome(statusCode int, outcome, errorCode string) string {
	outcome = strings.ToLower(strings.TrimSpace(outcome))
	errorCode = strings.ToLower(strings.TrimSpace(errorCode))
	if outcome == "partial_success" {
		return outcome
	}
	if outcome == "client_canceled" || errorCode == "client_canceled" || statusCode == 499 {
		return "client_canceled"
	}
	if statusCode < http.StatusBadRequest && (outcome == "completed" || outcome == "complete" || outcome == "done") {
		return "success"
	}
	if statusCode == http.StatusTooManyRequests || isRateLimitedOutcomeCode(errorCode) {
		return "rate_limited"
	}
	if statusCode == http.StatusBadRequest || isTextReviewOutcomeCode(errorCode) {
		return "text_review"
	}
	if statusCode >= http.StatusBadRequest {
		return "failed"
	}
	if outcome == "" {
		return "unknown"
	}
	return outcome
}

func isRateLimitedOutcomeCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "429", "file_upload_throttled", "image_quota_exhausted", "insufficient_quota",
		"limited", "quota_exhausted", "rate_limit", "rate_limit_exceeded", "rate_limited",
		"upstream_rate_limited", "限流":
		return true
	default:
		return false
	}
}

func isTextReviewOutcomeCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "content_policy_violation", "moderation_blocked", "safety_blocked",
		"invalid_image_input", "upstream_text_reply", "unsupported_model",
		"unsupported_image_model":
		return true
	default:
		return false
	}
}

// IsContentPolicyViolation 仅识别上游明确的内容安全策略拒绝，避免把普通 400 或网络错误计为违规。
func IsContentPolicyViolation(errorCode, message string) bool {
	code := strings.ToLower(strings.TrimSpace(errorCode))
	switch code {
	case "content_policy_violation", "moderation_blocked", "safety_blocked":
		return true
	}
	text := strings.ToLower(strings.TrimSpace(message))
	if text == "" {
		return false
	}
	markers := []string{"content policy", "safety policy", "moderation", "violates our policy", "违反政策", "内容安全策略", "不符合安全政策"}
	for _, marker := range markers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}
