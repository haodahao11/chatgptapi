package admin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const defaultReviewPrompt = "判断用户请求是否允许。只回答 ALLOW 或 REJECT。"

// ContentFilterError 表示请求被本地敏感词或 AI 审核拒绝。
type ContentFilterError struct {
	Status  int
	Message string
}

func (e *ContentFilterError) Error() string { return e.Message }

var base64DataURI = regexp.MustCompile(`data:[\w/.+;-]+;base64,[A-Za-z0-9+/=]+`)

// GlobalSystemPrompt 返回设置中的全局系统提示词。
func (s *Store) GlobalSystemPrompt() string {
	effective, _, _, _ := s.settingsSnapshot()
	return strings.TrimSpace(textValue(effective["global_system_prompt"]))
}

// CheckRequestContent 执行与 Python 版一致的内容过滤：先匹配本地敏感词，再按配置调用 AI 审核。
func (s *Store) CheckRequestContent(text string) *ContentFilterError {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	effective, _, _, _ := s.settingsSnapshot()
	for _, word := range stringSlice(effective["sensitive_words"]) {
		if word != "" && strings.Contains(text, word) {
			return &ContentFilterError{Status: http.StatusBadRequest, Message: "检测到敏感词，拒绝本次任务"}
		}
	}
	review, _ := effective["ai_review"].(map[string]any)
	if review == nil || review["enabled"] != true {
		return nil
	}
	baseURL := strings.TrimRight(strings.TrimSpace(textValue(review["base_url"])), "/")
	apiKey := strings.TrimSpace(textValue(review["api_key"]))
	model := strings.TrimSpace(textValue(review["model"]))
	if baseURL == "" || apiKey == "" || model == "" {
		return &ContentFilterError{Status: http.StatusBadRequest, Message: "ai review config is incomplete"}
	}
	failOpen := true
	switch value := review["fail_open"].(type) {
	case bool:
		failOpen = value
	case string:
		lower := strings.ToLower(strings.TrimSpace(value))
		failOpen = lower == "1" || lower == "true" || lower == "yes" || lower == "on"
	}
	reviewText := base64DataURI.ReplaceAllString(text, "[image]")
	const maxReviewTextLength = 100000
	if len(reviewText) > maxReviewTextLength {
		const marker = "\n…[truncated]…\n"
		half := (maxReviewTextLength - len(marker)) / 2
		reviewText = reviewText[:half] + marker + reviewText[len(reviewText)-half:]
	}
	prompt := strings.TrimSpace(textValue(review["prompt"]))
	if prompt == "" {
		prompt = defaultReviewPrompt
	}
	content := prompt + "\n\n用户请求:\n" + reviewText + "\n\n只回答 ALLOW 或 REJECT。"
	body, _ := json.Marshal(map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": content}}, "temperature": 0})
	request, err := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return reviewFailure(failOpen)
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", "application/json")
	response, err := s.HTTPClientDefault(60*time.Second, true).Do(request)
	if err != nil {
		return reviewFailure(failOpen)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return reviewFailure(failOpen)
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return reviewFailure(failOpen)
	}
	decision := extractReviewDecision(result)
	if decision == "" {
		return reviewFailure(failOpen)
	}
	if isAllowDecision(decision) {
		return nil
	}
	if isRejectDecision(decision) {
		return &ContentFilterError{Status: http.StatusBadRequest, Message: "AI 审核未通过，拒绝本次任务"}
	}
	return reviewFailure(failOpen)
}

func reviewFailure(failOpen bool) *ContentFilterError {
	if failOpen {
		return nil
	}
	return &ContentFilterError{Status: http.StatusServiceUnavailable, Message: "AI 审核服务暂时不可用，请稍后重试"}
}

func extractReviewDecision(payload map[string]any) string {
	choices, _ := payload["choices"].([]any)
	if len(choices) == 0 {
		return ""
	}
	first, _ := choices[0].(map[string]any)
	message, _ := first["message"].(map[string]any)
	content := textValue(message["content"])
	return strings.ToLower(strings.TrimSpace(content))
}

func isAllowDecision(decision string) bool {
	for _, prefix := range []string{"allow", "pass", "true", "yes", "通过", "允许", "安全"} {
		if strings.HasPrefix(decision, prefix) {
			return true
		}
	}
	return false
}

func isRejectDecision(decision string) bool {
	for _, prefix := range []string{"reject", "deny", "block", "false", "no", "拒绝", "不允许", "违规", "禁止"} {
		if strings.HasPrefix(decision, prefix) {
			return true
		}
	}
	return false
}
