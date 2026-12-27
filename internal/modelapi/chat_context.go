package modelapi

import (
	"regexp"
	"strings"
	"unicode"
)

var (
	writingBlockPattern     = regexp.MustCompile(`(?is)<WritingBlock\b[^>]*>(.*?)</WritingBlock\s*>`)
	writingBlockOpenPattern = regexp.MustCompile(`(?is)<WritingBlock\b[^>]*>(.*)$`)
	imageComponentPattern   = regexp.MustCompile(`(?is)<(AsyncImageGroup|AsyncImage)\b[^>]*(/>|>.*?</(AsyncImageGroup|AsyncImage\s*)>)`)
	uiWrapperPattern        = regexp.MustCompile(`(?is)</?(grid|grid-item|text)\b[^>]*>`)
	partialComponentPattern = regexp.MustCompile(`(?is)<(AsyncImageGroup|AsyncImage|WritingBlock)\b[^>]*$`)
)

const chatContextPolicy = "上下文使用规则：始终以本轮最新用户消息为主要任务。只有当最新消息明确依赖前文时才使用历史消息；历史内容仅作可能相关的背景参考，不得覆盖或续写当前独立请求。问候和完整的新话题应直接回应本轮内容。"

var chatHistoryReferencePhrases = []string{
	"刚才", "前面", "上面", "上文", "之前", "此前", "上一条", "前一条", "接着", "继续", "沿用", "保持", "按照这个", "按这个", "基于这个", "根据这个", "在此基础", "再优化", "再修改", "再补充", "详细说说", "这样", "那么", "这个", "那个", "这些", "那些", "它的", "其中", "上述", "前述",
	"as above", "based on this", "continue", "keep going", "same as", "the previous", "the above", "this one", "that one", "those", "these", "what about",
}

var chatStandaloneRequestPhrases = []string{
	"什么是", "如何使用", "如何安装", "如何配置", "怎么使用", "怎么安装", "怎么配置", "请问", "请介绍", "请推荐", "推荐一下", "介绍一下", "解释一下", "写一个", "写一份", "生成一个", "生成一张", "翻译以下", "总结以下", "计算一下", "查询一下", "搜索一下", "请帮我写", "请帮我生成", "what is", "who is", "when is", "where is", "how to", "write a", "generate a", "translate the", "summarize the", "explain the", "search for",
}

// shouldUseChatGPTHistory 为明确续聊保留历史，为清晰的新请求隔离历史。
func shouldUseChatGPTHistory(current string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(current))
	if trimmed == "" {
		return true
	}
	if isStandaloneChatGPTGreeting(trimmed) {
		return false
	}
	for _, phrase := range chatHistoryReferencePhrases {
		if strings.Contains(trimmed, phrase) {
			return true
		}
	}
	runeCount := len([]rune(trimmed))
	for _, phrase := range chatStandaloneRequestPhrases {
		if runeCount >= 6 && strings.Contains(trimmed, phrase) {
			return false
		}
	}
	if runeCount < 16 {
		return true
	}
	if runeCount >= 28 && (strings.Contains(trimmed, "请") || strings.Contains(trimmed, "帮我") || strings.Contains(trimmed, "如何") || strings.Contains(trimmed, "怎么") || strings.Contains(trimmed, "?")) {
		return false
	}
	return true
}

func isStandaloneChatGPTGreeting(value string) bool {
	value = strings.TrimFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
	})
	switch value {
	case "你好", "您好", "嗨", "哈喽", "hello", "hi", "hey", "早上好", "上午好", "下午好", "晚上好", "在吗", "在不在":
		return true
	default:
		return false
	}
}

// normalizeChatGPTResponseText 将已识别的上游界面结构转换为可读 Markdown。
func normalizeChatGPTResponseText(value string, final bool) string {
	value = trimIncompleteChatGPTTag(value)
	value = writingBlockPattern.ReplaceAllStringFunc(value, func(block string) string {
		match := writingBlockPattern.FindStringSubmatch(block)
		if len(match) < 2 {
			return block
		}
		return copyableMarkdownBlock(match[1], true)
	})
	if match := writingBlockOpenPattern.FindStringSubmatchIndex(value); len(match) == 4 {
		body := value[match[2]:match[3]]
		value = value[:match[0]] + copyableMarkdownBlock(body, final)
	}
	value = imageComponentPattern.ReplaceAllString(value, "")
	value = uiWrapperPattern.ReplaceAllString(value, "")
	if final {
		value = partialComponentPattern.ReplaceAllString(value, "")
	}
	return value
}

func copyableMarkdownBlock(body string, closed bool) string {
	fence := strings.Repeat("`", 32)
	result := fence + "\n" + body
	if closed {
		if !strings.HasSuffix(body, "\n") {
			result += "\n"
		}
		result += fence
	}
	return result
}

func trimIncompleteChatGPTTag(value string) string {
	open := strings.LastIndex(value, "<")
	if open < 0 || open < strings.LastIndex(value, ">") || open+1 >= len(value) {
		return value
	}
	index := open + 1
	if value[index] == '/' {
		index++
	}
	if index >= len(value) || !isASCIINameStart(value[index]) {
		return value
	}
	name := strings.ToLower(value[index:])
	for _, known := range []string{"writingblock", "asyncimagegroup", "asyncimage", "grid-item", "grid", "text"} {
		if strings.HasPrefix(known, name) {
			return value[:open]
		}
		if strings.HasPrefix(name, known) && (len(name) == len(known) || strings.ContainsRune(" />\t\r\n", rune(name[len(known)]))) {
			return value[:open]
		}
	}
	return value
}

func isASCIINameStart(value byte) bool {
	return value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}
