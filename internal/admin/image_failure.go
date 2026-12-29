package admin

import (
	"strings"
)

type imageFailurePolicy struct {
	Scope         string
	Capability    string
	Retryable     bool
	StatusCode    int
	ErrorType     string
	VerifyAccount bool
	SwitchAccount bool
}

func imagePolicy(code string) imageFailurePolicy {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "conversation_not_ready":
		return imageFailurePolicy{Scope: "transient", Capability: "image_generation", Retryable: true, StatusCode: 409, ErrorType: "server_error", SwitchAccount: true}
	case "internal_error":
		return imageFailurePolicy{Scope: "internal", StatusCode: 500, ErrorType: "server_error", SwitchAccount: true}
	case "upstream_unavailable", "upstream_connection_failed":
		return imageFailurePolicy{Scope: "transient", Retryable: true, StatusCode: 502, ErrorType: "server_error", VerifyAccount: true, SwitchAccount: true}
	case "upstream_timeout", "upstream_connection_timeout":
		return imageFailurePolicy{Scope: "transient", Retryable: true, StatusCode: 504, ErrorType: "server_error", VerifyAccount: true, SwitchAccount: true}
	case "rate_limited", "upstream_rate_limited":
		return imageFailurePolicy{Scope: "transient", Capability: "image_generation", StatusCode: 429, ErrorType: "rate_limit_error", VerifyAccount: true, SwitchAccount: true}
	case "upstream_forbidden":
		// 403 可能是上游临时拒绝或账号出口问题，按 Python 的 upstream_unavailable 处理，
		// 记录为账号级待核验错误，但对外不暴露内部判断。
		return imageFailurePolicy{Scope: "transient", Capability: "image_generation", Retryable: true, StatusCode: 502, ErrorType: "server_error", VerifyAccount: true, SwitchAccount: true}
	case "image_poll_timeout", "image_stream_timeout", "image_stream_interrupted":
		return imageFailurePolicy{Scope: "transient", Capability: "image_generation", StatusCode: 502, ErrorType: "server_error", VerifyAccount: true, SwitchAccount: true}
	case "image_tool_error":
		return imageFailurePolicy{Scope: "account", Capability: "image_generation", StatusCode: 502, ErrorType: "server_error", VerifyAccount: true, SwitchAccount: true}
	case "image_quota_exhausted", "insufficient_quota":
		return imageFailurePolicy{Scope: "account", Capability: "image_generation", StatusCode: 429, ErrorType: "insufficient_quota", VerifyAccount: true, SwitchAccount: true}
	case "file_upload_throttled":
		return imageFailurePolicy{Scope: "account", Capability: "file_upload", Retryable: true, StatusCode: 429, ErrorType: "rate_limit_error", VerifyAccount: true, SwitchAccount: true}
	case "auth_invalid":
		return imageFailurePolicy{Scope: "account", Capability: "auth", StatusCode: 401, ErrorType: "authentication_error", VerifyAccount: true, SwitchAccount: true}
	case "content_policy_violation", "invalid_image_input", "upstream_text_reply", "unsupported_model":
		return imageFailurePolicy{Scope: "request", StatusCode: 400, ErrorType: "invalid_request_error"}
	case "no_image_generated":
		return imageFailurePolicy{Scope: "request", StatusCode: 502, ErrorType: "server_error", SwitchAccount: true}
	case "image_download_failed", "image_output_format_mismatch":
		return imageFailurePolicy{Scope: "delivery", StatusCode: 502, ErrorType: "server_error", SwitchAccount: true}
	case "task_interrupted":
		return imageFailurePolicy{Scope: "request", StatusCode: 503, ErrorType: "server_error"}
	case "no_available_account":
		return imageFailurePolicy{Scope: "transient", StatusCode: 503, ErrorType: "server_error", SwitchAccount: true}
	default:
		return imageFailurePolicy{Scope: "transient", StatusCode: 502, ErrorType: "server_error", VerifyAccount: true, SwitchAccount: true}
	}
}

// shouldCountImageAccountFailure 只统计可归因于实际调用账号的上游故障。
func shouldCountImageAccountFailure(statusCode int, code, detail string) bool {
	code = strings.ToLower(strings.TrimSpace(code))
	lowerDetail := strings.ToLower(strings.TrimSpace(detail))
	if statusCode == 429 || isRateLimitedOutcomeCode(code) {
		return false
	}
	if code == "client_canceled" || code == "no_available_account" || code == "task_interrupted" ||
		code == "queue_full" || code == "image_task_queue_full" || code == "image_save_failed" {
		return false
	}
	if isTextReviewOutcomeCode(code) || IsContentPolicyViolation(code, detail) || IsContentPolicyViolation("", detail) {
		return false
	}
	for _, marker := range []string{
		"上游未返回图片", "上游未返回图片结果", "上游返回文本", "只返回文本", "仅返回文本", "文本回复",
		"模型不支持", "不支持该模型", "图片输入无效", "图片存储失败", "队列满", "队列已满", "暂无可用账号",
		"图片结果保存失败", "图片下载失败", "图床", "image_save_failed", "image storage failed",
		"download image failed", "model not supported", "unsupported model", "invalid image input", "invalid input image",
		"queue full", "no available account",
		"upstream returned text", "upstream only returned text", "no image generated",
	} {
		if strings.Contains(lowerDetail, strings.ToLower(marker)) {
			return false
		}
	}
	policy := imagePolicy(code)
	if policy.Scope == "request" || policy.Scope == "delivery" {
		return false
	}
	if statusCode == 401 || statusCode == 403 || statusCode == 408 || statusCode >= 500 {
		return true
	}
	return statusCode == 0 && policy.VerifyAccount
}

func isImageFailureRetryableForAccount(code string) bool {
	policy := imagePolicy(code)
	return policy.VerifyAccount && !policy.Retryable
}

func imagePolicyDiagnostics(code string) map[string]any {
	policy := imagePolicy(code)
	var capability any
	if policy.Capability != "" {
		capability = policy.Capability
	}
	return map[string]any{
		"failure_scope": policy.Scope, "failure_capability": capability,
		"failure_retryable": policy.Retryable, "failure_account_failure": policy.VerifyAccount,
		"status_code": policy.StatusCode, "error_type": policy.ErrorType,
	}
}

// ImageFailureDiagnostics 返回与 Python ImageFailure.diagnostic_fields 对齐的稳定诊断字段。
// 这些字段只用于管理日志和监控，不直接拼接到对外 API 错误文本中。
func ImageFailureDiagnostics(code string) map[string]any {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return map[string]any{}
	}
	switch code {
	case "conversation_not_ready", "internal_error", "upstream_error", "upstream_unavailable", "upstream_connection_failed", "upstream_timeout", "upstream_connection_timeout", "upstream_forbidden", "rate_limited", "upstream_rate_limited", "image_poll_timeout", "image_stream_timeout", "image_stream_interrupted", "image_tool_error", "image_quota_exhausted", "insufficient_quota", "file_upload_throttled", "file_upload_failed", "auth_invalid", "content_policy_violation", "invalid_image_input", "upstream_text_reply", "unsupported_model", "no_image_generated", "image_download_failed", "image_output_format_mismatch", "task_interrupted", "no_available_account":
		return imagePolicyDiagnostics(code)
	default:
		return map[string]any{}
	}
}

// classifyImageFailure 把上游错误归类为稳定的失败码，便于账号切换与前端展示。
func classifyImageFailure(errorCode, message string) (string, string) {
	lower := strings.ToLower(message)
	code := strings.ToLower(strings.TrimSpace(errorCode))
	if canonical, ok := map[string]string{
		"auth_invalid": "auth_invalid", "upstream_forbidden": "upstream_forbidden",
		"rate_limited": "rate_limited", "upstream_rate_limited": "rate_limited",
		"quota_exhausted": "image_quota_exhausted", "insufficient_quota": "image_quota_exhausted",
		"image_quota_exhausted": "image_quota_exhausted", "content_policy_violation": "content_policy_violation",
		"upstream_text_reply": "upstream_text_reply", "image_poll_timeout": "image_poll_timeout",
		"image_tool_error": "image_tool_error", "invalid_image_input": "invalid_image_input",
		"image_download_failed": "image_download_failed", "file_upload_throttled": "file_upload_throttled",
		"file_upload_failed": "file_upload_failed", "image_stream_interrupted": "image_stream_interrupted",
		"upstream_unavailable": "upstream_unavailable", "upstream_connection_failed": "upstream_connection_failed",
		"upstream_timeout": "upstream_timeout", "upstream_connection_timeout": "upstream_timeout",
		"image_output_format_mismatch": "image_output_format_mismatch", "no_image_generated": "no_image_generated",
		"empty_image_output": "empty_image_output", "upstream_error": "upstream_error",
	}[code]; ok {
		labels := map[string]string{"auth_invalid": "账号认证失败", "upstream_forbidden": "上游拒绝访问", "rate_limited": "账号限流", "image_quota_exhausted": "图片额度已用尽", "content_policy_violation": "内容策略拒绝", "upstream_text_reply": "上游返回文本回复", "image_poll_timeout": "图片轮询超时", "image_tool_error": "图片工具错误", "invalid_image_input": "图片输入无效", "image_download_failed": "图片下载失败", "file_upload_throttled": "文件上传限流", "file_upload_failed": "文件上传失败", "image_stream_interrupted": "图片流中断", "upstream_unavailable": "上游不可用", "upstream_connection_failed": "上游连接失败", "upstream_timeout": "上游超时", "image_output_format_mismatch": "图片格式不匹配", "no_image_generated": "未生成图片", "empty_image_output": "上游未返回图片", "upstream_error": "上游请求失败"}
		return canonical, labels[canonical]
	}
	switch {
	case strings.Contains(lower, "conversation_not_ready") || strings.Contains(lower, "conversation not ready"):
		return "conversation_not_ready", "会话未就绪"
	case strings.Contains(lower, "invalid_access_token") || strings.Contains(lower, "token_revoked") || strings.Contains(lower, "token_invalid") || strings.Contains(lower, "authentication_error") || code == "http_401":
		return "auth_invalid", "账号认证失败"
	case code == "http_403" || strings.Contains(lower, "forbidden") || strings.Contains(lower, "cloudflare"):
		return "upstream_forbidden", "上游拒绝访问"
	case strings.Contains(lower, "rate_limit") || strings.Contains(lower, "rate limited") || strings.Contains(lower, "too many requests") || strings.Contains(lower, "限流") || code == "http_429":
		return "rate_limited", "账号限流"
	case strings.Contains(lower, "quota_exhausted") || strings.Contains(lower, "quota exhausted") || strings.Contains(lower, "额度"):
		return "image_quota_exhausted", "图片额度已用尽"
	case strings.Contains(lower, "content_policy") || strings.Contains(lower, "policy") || strings.Contains(lower, "moderation") || strings.Contains(lower, "content") || strings.Contains(lower, "违规"):
		return "content_policy_violation", "内容策略拒绝"
	case strings.Contains(lower, "upstream_text_reply") || strings.Contains(lower, "text reply") || strings.Contains(lower, "only text"):
		return "upstream_text_reply", "上游返回文本回复"
	case strings.Contains(lower, "image_download_failed") || (strings.Contains(lower, "download") && strings.Contains(lower, "failed")):
		return "image_download_failed", "图片下载失败"
	case strings.Contains(lower, "image_poll_timeout") || (strings.Contains(lower, "poll") && strings.Contains(lower, "timeout")):
		return "image_poll_timeout", "图片轮询超时"
	case strings.Contains(lower, "invalid_image_input") || strings.Contains(lower, "image input"):
		return "invalid_image_input", "图片输入无效"
	case strings.Contains(lower, "stream_interrupted") || (strings.Contains(lower, "stream") && strings.Contains(lower, "interrupted")):
		return "image_stream_interrupted", "图片流中断"
	case strings.Contains(lower, "upstream_connection_failed") || strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host"):
		return "upstream_connection_failed", "上游连接失败"
	case strings.Contains(lower, "upstream_connection_timeout") || strings.Contains(lower, "i/o timeout"):
		return "upstream_timeout", "上游超时"
	case strings.Contains(lower, "upstream_reset") || strings.Contains(lower, "connection reset"):
		return "upstream_reset", "上游连接重置"
	case strings.Contains(lower, "upstream_rate_limited"):
		return "rate_limited", "账号限流"
	case strings.Contains(lower, "token_invalidated") || strings.Contains(lower, "token_revoked") || strings.Contains(lower, "invalid_access_token"):
		return "auth_invalid", "账号认证失败"
	case strings.Contains(lower, "file_upload_throttled"):
		return "file_upload_throttled", "文件上传限流"
	case strings.Contains(lower, "file_upload") || strings.Contains(lower, "image_upload"):
		return "file_upload_failed", "文件上传失败"
	case strings.Contains(lower, "image_tool_error"):
		return "image_tool_error", "图片工具错误"
	case strings.Contains(lower, "image_output_format_mismatch"):
		return "image_output_format_mismatch", "图片格式不匹配"
	case strings.Contains(lower, "image_quota_exhausted"):
		return "image_quota_exhausted", "图片额度已用尽"
	case strings.Contains(lower, "no_image_generated"):
		return "no_image_generated", "未生成图片"
	case strings.Contains(lower, "empty_image_output") || strings.Contains(lower, "no_image_output"):
		return "empty_image_output", "上游未返回图片"
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return "upstream_timeout", "上游超时"
	case code == "http_500" || code == "http_502" || code == "http_503" || code == "http_504" || strings.Contains(lower, "upstream") || strings.Contains(lower, "connection"):
		return "upstream_unavailable", "上游不可用"
	default:
		return "upstream_error", "上游请求失败"
	}
}
