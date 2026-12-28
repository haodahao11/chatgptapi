package modelapi

import (
	"errors"
	"net/http"
	"strings"

	"chatgptapi/internal/chatgpt"
)

// conversationAccountFailure 判断是否属于切换账号可恢复的认证或额度错误。
// 普通请求参数错误不匹配这些特征，仍由调用方直接返回。
func conversationAccountFailure(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	status := statusCodeFromError(err)
	message := strings.ToLower(err.Error())
	var statusErr *chatgpt.HTTPStatusError
	if errors.As(err, &statusErr) {
		status = statusErr.StatusCode
		message += " " + strings.ToLower(statusErr.Body)
	}
	if status == http.StatusUnauthorized || status == http.StatusTooManyRequests {
		return status, true
	}
	for _, marker := range []string{
		"token_revoked", "token_invalid", "token_invalidated", "invalid_access_token",
		"invalidated oauth token", "authentication_error", "账号认证失败",
	} {
		if strings.Contains(message, marker) {
			return http.StatusUnauthorized, true
		}
	}
	for _, marker := range []string{
		"insufficient_quota", "quota_exhausted", "quota exhausted", "usage_limit_reached",
		"usage limit reached", "rate_limit_exceeded", "file_upload_throttled", "file_upload_quota", "file_upload_limit",
		"file upload quota", "file upload limit", "file upload limit reached", "upload quota exceeded",
		"upload limit reached", "upload_quota_exceeded", "upload_limit_reached", "conversation_limit_reached",
		"exceeded your current quota", "quota has been exceeded",
		"you've reached your usage limit", "you have reached your usage limit", "you've reached your limit",
		"monthly upload limit",
		"对话额度已用完", "对话额度不足", "文件上传额度已用完", "文件上传额度不足",
	} {
		if strings.Contains(message, marker) {
			return http.StatusTooManyRequests, true
		}
	}
	return status, false
}

func retryConversationAccountFailure(err error) bool {
	_, retry := conversationAccountFailure(err)
	return retry
}
