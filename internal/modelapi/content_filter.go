package modelapi

import (
	"net/http"
	"strings"
)

// checkRequestContent 调用存储层的敏感词与 AI 审核，命中时直接写入错误响应。
func (h *Handler) checkRequestContent(w http.ResponseWriter, text string) bool {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return true
	}
	if filterErr := store.CheckRequestContent(text); filterErr != nil {
		writeError(w, filterErr.Status, filterErr.Message)
		return false
	}
	return true
}

// globalSystemPrompt 读取全局系统提示词。
func (h *Handler) globalSystemPrompt() string {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return ""
	}
	return store.GlobalSystemPrompt()
}

// prependSystemMessage 在 messages 前插入全局系统提示词。
func prependSystemMessage(messages []any, prompt string) []any {
	if prompt == "" {
		return messages
	}
	result := make([]any, 0, len(messages)+1)
	result = append(result, map[string]any{"role": "system", "content": prompt})
	result = append(result, messages...)
	return result
}

// promptWithGlobalSystem 为单段 prompt 拼接全局系统提示词。
func promptWithGlobalSystem(prompt, system string) string {
	if system == "" {
		return prompt
	}
	return system + "\n\n" + prompt
}

// extractContentText 从任意 JSON 值中提取可审核文本。
func extractContentText(value any) string {
	switch current := value.(type) {
	case string:
		return current
	case []any:
		parts := make([]string, 0, len(current))
		for _, item := range current {
			if text := extractContentText(item); strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		parts := []string{}
		for _, key := range []string{"text", "input_text", "content", "input", "instructions", "system", "prompt"} {
			if child, ok := current[key]; ok {
				if text := extractContentText(child); strings.TrimSpace(text) != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}
