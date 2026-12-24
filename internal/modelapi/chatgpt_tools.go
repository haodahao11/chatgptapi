package modelapi

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var (
	toolCallBlockRe = regexp.MustCompile(`(?s)<tool_call>(.*?)</tool_call>`)
	toolNameRe      = regexp.MustCompile(`(?s)<tool_name>(.*?)</tool_name>`)
	toolParamsRe    = regexp.MustCompile(`(?s)<parameters>(.*?)</parameters>`)
)

func buildChatGPTToolPrompt(tools any) string {
	list, ok := tools.([]any)
	if !ok || len(list) == 0 {
		return ""
	}
	blocks := []string{}
	for _, raw := range list {
		tool, _ := raw.(map[string]any)
		if tool == nil {
			continue
		}
		name := strings.TrimSpace(fmt.Sprint(tool["name"]))
		if name == "" || name == "<nil>" {
			if function, ok := tool["function"].(map[string]any); ok {
				name = strings.TrimSpace(fmt.Sprint(function["name"]))
			}
		}
		if name == "" || name == "<nil>" {
			continue
		}
		description := strings.TrimSpace(fmt.Sprint(tool["description"]))
		if description == "<nil>" {
			description = ""
		}
		parameters := tool["parameters"]
		if parameters == nil {
			parameters = tool["input_schema"]
		}
		encoded, _ := json.Marshal(parameters)
		blocks = append(blocks, fmt.Sprintf("Tool: %s\nDescription: %s\nParameters: %s", name, description, string(encoded)))
	}
	if len(blocks) == 0 {
		return ""
	}
	return "Available tools:\n" + strings.Join(blocks, "\n") + "\n\nTool use rules:\n- 需要调用工具时，只输出如下 XML，不要输出额外说明：\n<tool_calls><tool_call><tool_name>TOOL_NAME</tool_name><parameters><PARAM><![CDATA[value]]></PARAM></parameters></tool_call></tool_calls>\n- parameters 使用工具 schema 中的字段名。"
}

type parsedToolCall struct {
	Name      string
	Arguments string
}

func parseChatGPTToolCalls(text string) []parsedToolCall {
	results := []parsedToolCall{}
	for _, blockMatch := range toolCallBlockRe.FindAllStringSubmatch(text, -1) {
		if len(blockMatch) < 2 {
			continue
		}
		block := blockMatch[1]
		nameMatch := toolNameRe.FindStringSubmatch(block)
		if len(nameMatch) < 2 {
			continue
		}
		name := strings.TrimSpace(nameMatch[1])
		arguments := "{}"
		if paramsMatch := toolParamsRe.FindStringSubmatch(block); len(paramsMatch) >= 2 {
			raw := strings.TrimSpace(paramsMatch[1])
			raw = strings.TrimPrefix(raw, "<![CDATA[")
			raw = strings.TrimSuffix(raw, "]]>")
			raw = strings.TrimSpace(raw)
			if raw != "" {
				if json.Valid([]byte(raw)) {
					arguments = raw
				} else {
					encoded, _ := json.Marshal(raw)
					arguments = fmt.Sprintf("{\"input\":%s}", encoded)
				}
			}
		}
		results = append(results, parsedToolCall{Name: name, Arguments: arguments})
	}
	return results
}
