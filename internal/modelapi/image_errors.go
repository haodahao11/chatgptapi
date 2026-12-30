package modelapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"chatgptapi/internal/admin"
	"chatgptapi/internal/chatgpt"
)

func invalidImageInputError(message string) error {
	return &chatgpt.ImageGenerationError{Code: "invalid_image_input", Message: message}
}

func imageProtocolError(err error) (status int, errorType, code, message string) {
	if err == nil {
		return http.StatusBadGateway, "server_error", "upstream_error", "上游请求失败"
	}
	if errors.Is(err, context.Canceled) || strings.Contains(strings.ToLower(err.Error()), "context canceled") {
		return 499, "client_error", "client_canceled", "客户端取消"
	}
	var generationErr *chatgpt.ImageGenerationError
	if errors.As(err, &generationErr) {
		code = strings.TrimSpace(generationErr.Code)
		message = strings.TrimSpace(generationErr.Message)
		switch code {
		case "image_quota_exhausted", "insufficient_quota":
			if message == "" {
				message = "No image generation quota is currently available."
			}
			return http.StatusTooManyRequests, "insufficient_quota", "image_quota_exhausted", message
		case "upstream_rate_limited":
			return http.StatusTooManyRequests, "rate_limit_error", "upstream_rate_limited", "图片生成触发上游限流，请稍后重试。"
		case "content_policy_violation", "invalid_image_input", "upstream_text_reply", "unsupported_model":
			if message == "" {
				message = code
			}
			return http.StatusBadRequest, "invalid_request_error", code, message
		case "auth_invalid":
			return http.StatusUnauthorized, "authentication_error", "auth_invalid", "账号认证失败"
		case "image_tool_error", "image_download_failed", "image_output_format_mismatch":
			if message == "" {
				message = "The image generation tool encountered an error. Please try again."
			}
			return http.StatusBadGateway, "server_error", code, message
		default:
			if message == "" {
				message = err.Error()
			}
			return http.StatusBadGateway, "server_error", code, message
		}
	}
	var pollTimeout *chatgpt.ImagePollTimeoutError
	if errors.As(err, &pollTimeout) {
		return http.StatusBadGateway, "server_error", "image_poll_timeout", "Image generation timed out. Please try again."
	}
	var statusErr *chatgpt.HTTPStatusError
	if errors.As(err, &statusErr) {
		switch statusErr.StatusCode {
		case http.StatusUnauthorized:
			return http.StatusUnauthorized, "authentication_error", "auth_invalid", "账号认证失败"
		case http.StatusTooManyRequests:
			return http.StatusTooManyRequests, "rate_limit_error", "upstream_rate_limited", "图片生成触发上游限流，请稍后重试。"
		case http.StatusForbidden:
			return http.StatusForbidden, "server_error", "upstream_forbidden", "上游拒绝访问"
		default:
			return http.StatusBadGateway, "server_error", "upstream_unavailable", err.Error()
		}
	}
	if strings.Contains(err.Error(), "未配置可用") {
		return http.StatusServiceUnavailable, "server_error", "no_available_account", "没有可用的上游账号"
	}
	if strings.Contains(err.Error(), "图片存储失败") || strings.Contains(strings.ToLower(err.Error()), "storage failed") {
		return http.StatusBadGateway, "server_error", "image_download_failed", err.Error()
	}
	return http.StatusBadGateway, "server_error", "upstream_error", err.Error()
}

func textProtocolError(err error) (status int, errorType, code, message string) {
	if err == nil {
		return http.StatusBadGateway, "server_error", "upstream_error", "上游请求失败"
	}
	if errors.Is(err, context.Canceled) || strings.Contains(strings.ToLower(err.Error()), "context canceled") {
		return 499, "client_error", "client_canceled", "客户端取消"
	}
	if accountStatus, retry := conversationAccountFailure(err); retry {
		if accountStatus == http.StatusUnauthorized {
			return accountStatus, "authentication_error", "auth_invalid", "账号认证失败"
		}
		return http.StatusTooManyRequests, "rate_limit_error", "account_quota_exhausted", "账号对话或文件上传额度已用尽"
	}
	var generationErr *chatgpt.ImageGenerationError
	if errors.As(err, &generationErr) {
		return imageProtocolError(err)
	}
	var statusErr *chatgpt.HTTPStatusError
	if errors.As(err, &statusErr) {
		switch statusErr.StatusCode {
		case http.StatusBadRequest:
			if accountStatus, retry := conversationAccountFailure(err); retry {
				if accountStatus == http.StatusUnauthorized {
					return accountStatus, "authentication_error", "auth_invalid", "账号认证失败"
				}
				return http.StatusTooManyRequests, "rate_limit_error", "account_quota_exhausted", "账号对话或文件上传额度已用尽"
			}
			if admin.IsContentPolicyViolation("", statusErr.Body) {
				return http.StatusBadRequest, "invalid_request_error", "content_policy_violation", statusErr.Error()
			}
			return http.StatusBadRequest, "invalid_request_error", "invalid_request", statusErr.Error()
		case http.StatusUnauthorized:
			return http.StatusUnauthorized, "authentication_error", "auth_invalid", "账号认证失败"
		case http.StatusForbidden:
			return http.StatusForbidden, "server_error", "upstream_forbidden", "上游拒绝访问"
		case http.StatusTooManyRequests:
			return http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "上游服务限流，请稍后重试"
		default:
			if statusErr.StatusCode >= 500 {
				return http.StatusBadGateway, "server_error", "upstream_unavailable", statusErr.Error()
			}
			return http.StatusBadGateway, "server_error", "upstream_error", statusErr.Error()
		}
	}
	lower := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(lower, "deadline exceeded"):
		return http.StatusGatewayTimeout, "server_error", "upstream_timeout", "上游请求超时"
	case strings.Contains(lower, "未配置"):
		return http.StatusServiceUnavailable, "server_error", "no_available_account", "未配置可用的上游账号"
	case strings.Contains(lower, "messages or prompt") || strings.Contains(lower, "prompt is required") || strings.Contains(lower, "请求缺少") || strings.Contains(lower, "不是有效 json") || strings.Contains(lower, "请求体过大"):
		return http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error()
	default:
		return http.StatusBadGateway, "server_error", "upstream_error", err.Error()
	}
}

func writeTextProtocolError(w http.ResponseWriter, err error) (int, string) {
	status, errorType, code, message := textProtocolError(err)
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": publicProtocolErrorMessage(status, code, message, err),
		"type":    errorType,
		"param":   nil,
		"code":    code,
	}})
	return status, message
}

func writeImageProtocolError(w http.ResponseWriter, err error) (int, string) {
	status, errorType, code, message := imageProtocolError(err)
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": publicProtocolErrorMessage(status, code, message, err),
		"type":    errorType,
		"param":   nil,
		"code":    code,
	}})
	return status, message
}

func writeTextProtocolErrorWithMessage(w http.ResponseWriter, err error, message string) (int, string) {
	status, errorType, code, _ := textProtocolError(err)
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": publicProtocolErrorMessage(status, code, message, err),
		"type":    errorType,
		"param":   nil,
		"code":    code,
	}})
	return status, message
}

func writeImageProtocolErrorWithMessage(w http.ResponseWriter, err error, message string) (int, string) {
	status, errorType, code, _ := imageProtocolError(err)
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": publicProtocolErrorMessage(status, code, message, err),
		"type":    errorType,
		"param":   nil,
		"code":    code,
	}})
	return status, message
}

func publicProtocolErrorMessage(status int, code, message string, err error) string {
	code = strings.ToLower(strings.TrimSpace(code))
	detail := strings.ToLower(message)
	if err != nil {
		detail += " " + strings.ToLower(err.Error())
	}
	if code == "image_download_failed" && strings.Contains(detail, "所有 cf 图床 api 地址均上传失败") {
		return "图片返回失败，请重试！"
	}
	switch code {
	case "invalid_image_input":
		return "图片输入无效，请检查图片格式和请求参数。"
	case "unsupported_model", "unsupported_image_model":
		return "不支持该模型！"
	case "content_policy_violation", "moderation_blocked", "safety_blocked":
		return "请求未通过内容审核，请调整内容后重试。"
	case "upstream_text_reply":
		return "上游未返回图片，请调整请求后重试。"
	case "image_quota_exhausted", "insufficient_quota":
		return "当前没有可用的图片额度，请稍后重试。"
	case "account_quota_exhausted":
		return "账号对话或文件上传额度已用尽，请稍后重试。"
	case "upstream_rate_limited", "rate_limited", "rate_limit_error":
		return "请求受限，请稍后重试。"
	case "auth_invalid":
		return "上游账号暂不可用，请稍后重试。"
	case "no_available_account":
		return "暂无可用账号，请稍后重试。"
	case "client_canceled":
		return "请求已取消。"
	}
	switch {
	case status == http.StatusBadRequest:
		return "请求参数无效，请检查请求内容。"
	case status == http.StatusUnauthorized:
		return "认证失败。"
	case status == http.StatusForbidden:
		return "请求未获授权。"
	case status == http.StatusConflict:
		return "请求状态冲突，请刷新后重试。"
	case status == http.StatusTooManyRequests:
		return "请求受限，请稍后重试。"
	case status == http.StatusGatewayTimeout:
		return "请求超时，请稍后重试。"
	case status == http.StatusBadGateway:
		return "上游服务暂不可用，请稍后重试。"
	case status == http.StatusServiceUnavailable:
		return "服务暂不可用，请稍后重试。"
	case status >= http.StatusInternalServerError:
		return "请求处理失败，请稍后重试。"
	default:
		return admin.SanitizeDiagnosticText(strings.TrimSpace(message))
	}
}
