package chatgpt

import (
	"context"
	"errors"
	"strings"
)

// CollectConversation 执行一次对话并收集最终 assistant 文本。
func (c *Client) CollectConversation(ctx context.Context, messages []Message, model, thinkingEffort string) (string, string, error) {
	response, err := c.StreamConversation(ctx, messages, model, thinkingEffort)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	finalText, conversationID := "", ""
	err = ParseSSE(response.Body, func(event ConversationEvent) error {
		if event.ConversationID != "" {
			conversationID = event.ConversationID
		}
		if event.Error != "" {
			return errors.New(strings.TrimSpace(event.Error))
		}
		if event.Role == "assistant" && event.Text != "" {
			finalText = event.Text
		}
		return nil
	})
	if err != nil {
		return "", conversationID, err
	}
	if strings.TrimSpace(finalText) == "" {
		return "", conversationID, errors.New("ChatGPT 后端未返回助手文本")
	}
	return finalText, conversationID, nil
}
