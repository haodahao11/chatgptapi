package chatgpt

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
)

// ConversationEvent 表示 ChatGPT 对话 SSE 中的一次消息事件。
type ConversationEvent struct {
	ConversationID string
	MessageID      string
	Role           string
	ContentType    string
	Text           string
	Status         string
	EndTurn        bool
	Recipient      string
	Error          string
	Raw            map[string]any
}

// ParseSSE 逐行解析 ChatGPT 对话 SSE 流，兼容完整消息和 JSON patch 事件。
func ParseSSE(reader io.Reader, onEvent func(event ConversationEvent) error) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	currentText := ""
	currentRole := ""
	currentContentType := ""
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			if data == "[DONE]" {
				break
			}
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			continue
		}
		if err := onEvent(parseConversationEvent(payload, &currentText, &currentRole, &currentContentType)); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// parseConversationEvent 兼容完整 message 事件和新版 JSON patch 事件。
func parseConversationEvent(payload map[string]any, currentText, currentRole, currentContentType *string) ConversationEvent {
	event := ConversationEvent{Raw: payload, ConversationID: textOf(payload["conversation_id"])}
	if errorValue, ok := payload["error"]; ok && errorValue != nil {
		event.Error = textOf(errorValue)
	}
	parseMessage := func(candidate map[string]any) {
		message, ok := candidate["message"].(map[string]any)
		if !ok {
			return
		}
		event.MessageID = firstText(event.MessageID, textOf(message["id"]))
		if author, ok := message["author"].(map[string]any); ok {
			event.Role = firstText(event.Role, textOf(author["role"]))
		}
		if event.Role != "" {
			*currentRole = event.Role
		}
		event.Status = firstText(event.Status, textOf(message["status"]))
		event.Recipient = firstText(event.Recipient, textOf(message["recipient"]))
		if endTurn, ok := message["end_turn"].(bool); ok {
			event.EndTurn = endTurn
		}
		if messageError := textOf(message["error"]); messageError != "" && event.Error == "" {
			event.Error = messageError
		}
		if content, ok := message["content"].(map[string]any); ok {
			event.ContentType = firstText(event.ContentType, textOf(content["content_type"]))
			if event.ContentType != "" {
				*currentContentType = event.ContentType
			}
		}
		if text := conversationMessageText(message["content"]); text != "" {
			event.Text = text
		}
	}
	parseMessage(payload)
	if event.Role == "" {
		event.Role = *currentRole
	}
	if nested, ok := payload["v"].(map[string]any); ok {
		if event.ConversationID == "" {
			event.ConversationID = textOf(nested["conversation_id"])
		}
		parseMessage(nested)
		if event.Error == "" {
			event.Error = textOf(nested["error"])
		}
	}
	if event.Role == "" {
		if value, ok := conversationPatchValue(payload, "/message/author/role"); ok {
			event.Role = textOf(value)
			*currentRole = event.Role
		}
	}
	if event.ContentType == "" {
		if value, ok := conversationPatchValue(payload, "/message/content/content_type"); ok {
			event.ContentType = textOf(value)
			*currentContentType = event.ContentType
		} else if value, ok := conversationPatchValue(payload, "/message/content"); ok {
			if content, ok := value.(map[string]any); ok && textOf(content["content_type"]) != "" {
				event.ContentType = textOf(content["content_type"])
				*currentContentType = event.ContentType
			}
		}
	}
	if event.ContentType == "" {
		event.ContentType = *currentContentType
	}
	if event.Status == "" {
		for _, suffix := range []string{"/message/status", "/message/metadata/status"} {
			if value, ok := conversationPatchValue(payload, suffix); ok {
				event.Status = textOf(value)
				break
			}
		}
	}
	if !event.EndTurn {
		if value, ok := conversationPatchValue(payload, "/message/end_turn"); ok {
			event.EndTurn, _ = value.(bool)
		}
	}
	if event.Text != "" {
		*currentText = event.Text
	} else {
		*currentText = applyConversationPatch(payload, *currentText)
		event.Text = *currentText
	}
	return event
}

func conversationPatchValue(value any, suffixes ...string) (any, bool) {
	switch current := value.(type) {
	case map[string]any:
		path := strings.ToLower(strings.TrimSpace(textOf(current["p"])))
		if path != "" {
			for _, suffix := range suffixes {
				if strings.HasSuffix(path, strings.ToLower(suffix)) {
					return current["v"], true
				}
			}
		}
		if nested, ok := current["v"]; ok {
			if found, ok := conversationPatchValue(nested, suffixes...); ok {
				return found, true
			}
		}
	case []any:
		for _, item := range current {
			if found, ok := conversationPatchValue(item, suffixes...); ok {
				return found, true
			}
		}
	}
	return nil, false
}

func conversationMessageText(value any) string {
	content, ok := value.(map[string]any)
	if !ok {
		return textOf(value)
	}
	if parts, ok := content["parts"].([]any); ok {
		var builder strings.Builder
		for _, part := range parts {
			if text, ok := part.(string); ok {
				builder.WriteString(text)
			}
		}
		if builder.Len() > 0 {
			return builder.String()
		}
	}
	return textOf(content["text"])
}

func applyConversationPatch(payload map[string]any, current string) string {
	path := textOf(payload["p"])
	if path == "/message/content/parts/0" || path == "/message/content/text" {
		return applyConversationPatchOperation(payload, current)
	}
	if value, ok := payload["v"].(string); ok && payload["p"] == nil && payload["o"] == nil {
		return current + value
	}
	if operations, ok := payload["v"].([]any); ok {
		for _, raw := range operations {
			if operation, ok := raw.(map[string]any); ok {
				current = applyConversationPatch(operation, current)
			}
		}
	}
	return current
}

func applyConversationPatchOperation(operation map[string]any, current string) string {
	value := textOf(operation["v"])
	switch textOf(operation["o"]) {
	case "append":
		return current + value
	case "replace":
		return value
	default:
		return current
	}
}

func firstText(current, candidate string) string {
	if current != "" {
		return current
	}
	return candidate
}
