package admin

import (
	"regexp"
)

var (
	bearerTokenRe = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._\-]+`)
	skKeyRe       = regexp.MustCompile(`sk-[A-Za-z0-9_\-]{8,}`)
	tokenFieldRe  = regexp.MustCompile(`(?i)(access_token|refresh_token|id_token|authorization|api_key|push_key|password)("?\s*[:=]\s*"?)[^"',\s}]+`)
)

// sanitizeDiagnosticText 脱敏诊断文本中的 token/密钥字段，避免写入日志或错误信息。
func sanitizeDiagnosticText(text string) string {
	if text == "" {
		return text
	}
	text = bearerTokenRe.ReplaceAllString(text, "Bearer [REDACTED]")
	text = skKeyRe.ReplaceAllString(text, "sk-[REDACTED]")
	text = tokenFieldRe.ReplaceAllString(text, "${1}${2}[REDACTED]")
	return text
}

// SanitizeDiagnosticText 供其他 Go 模块在写入日志、调用记录或错误响应前复用脱敏规则。
func SanitizeDiagnosticText(text string) string {
	return sanitizeDiagnosticText(text)
}
