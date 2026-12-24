package chatgpt

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// SearchResult 表示一次 ChatGPT 联网搜索结果。
type SearchResult struct {
	ConversationID     string
	Status             string
	Answer             string
	Sources            []map[string]any
	ImageGroups        []any
	AssistantMessageID string
	CreateTime         float64
}

var (
	searchCitationRe = regexp.MustCompile("\ue200cite\ue202([^\ue201]*)\ue201")
	searchImageRe    = regexp.MustCompile("\ue200image_group\ue202([^\ue201]*)\ue201")
	searchInternalRe = regexp.MustCompile("\ue200[a-zA-Z0-9_]+\ue202[^\ue201]*\ue201")
	searchCitationID = regexp.MustCompile(`search(\d+)`)
	searchURLRe      = regexp.MustCompile(`https?://[^\s"'<>）)\]}]+`)
)

func cleanSearchAnswer(answer string) string {
	answer = searchCitationRe.ReplaceAllStringFunc(answer, func(match string) string {
		parts := searchCitationRe.FindStringSubmatch(match)
		if len(parts) < 2 {
			return ""
		}
		if number := searchCitationID.FindStringSubmatch(parts[1]); len(number) >= 2 {
			value := 0
			for _, ch := range number[1] {
				if ch < '0' || ch > '9' {
					value = 0
					break
				}
				value = value*10 + int(ch-'0')
			}
			if value >= 0 {
				return fmt.Sprintf("[%d]", value+1)
			}
		}
		return ""
	})
	answer = searchImageRe.ReplaceAllString(answer, "")
	answer = searchInternalRe.ReplaceAllString(answer, "")
	lines := strings.Split(answer, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	answer = strings.Join(lines, "\n")
	for strings.Contains(answer, "\n\n\n") {
		answer = strings.ReplaceAll(answer, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(answer)
}

func searchMessageText(message map[string]any) string {
	parts := []string{}
	content, _ := message["content"].(map[string]any)
	if content != nil {
		if text, ok := content["text"].(string); ok {
			parts = append(parts, text)
		}
		if list, ok := content["parts"].([]any); ok {
			for _, raw := range list {
				switch item := raw.(type) {
				case string:
					parts = append(parts, item)
				case map[string]any:
					for _, key := range []string{"text", "summary", "content"} {
						if value, ok := item[key].(string); ok && value != "" {
							parts = append(parts, value)
						}
					}
				}
			}
		}
	}
	cleaned := []string{}
	for _, part := range parts {
		if text := strings.TrimSpace(part); text != "" {
			cleaned = append(cleaned, text)
		}
	}
	return cleanSearchAnswer(strings.Join(cleaned, "\n"))
}

func cleanSearchURL(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimRight(value, ".,);]}\"'")
	if !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
		return ""
	}
	if _, err := url.Parse(value); err != nil {
		return ""
	}
	return value
}

func extractSearchSources(value any) []map[string]any {
	sources := []map[string]any{}
	seen := map[string]bool{}
	var walk func(any)
	walk = func(current any) {
		switch item := current.(type) {
		case map[string]any:
			metadata, _ := item["metadata"].(map[string]any)
			candidate := ""
			for _, key := range []string{"url", "link", "source_url"} {
				if value, ok := item[key].(string); ok && value != "" {
					candidate = value
					break
				}
			}
			if candidate == "" && metadata != nil {
				if value, ok := metadata["url"].(string); ok {
					candidate = value
				}
			}
			if link := cleanSearchURL(candidate); link != "" && !seen[link] {
				seen[link] = true
				title := ""
				for _, key := range []string{"title", "name", "source"} {
					if value, ok := item[key].(string); ok && value != "" {
						title = strings.TrimSpace(value)
						break
					}
				}
				snippet := ""
				for _, key := range []string{"snippet", "text", "description"} {
					if value, ok := item[key].(string); ok && value != "" {
						snippet = strings.TrimSpace(value)
						break
					}
				}
				sourceType := ""
				for _, key := range []string{"type", "source_type"} {
					if value, ok := item[key].(string); ok && value != "" {
						sourceType = strings.TrimSpace(value)
						break
					}
				}
				sources = append(sources, map[string]any{"title": title, "url": link, "snippet": snippet, "source_type": sourceType})
			}
			for _, child := range item {
				walk(child)
			}
		case []any:
			for _, child := range item {
				walk(child)
			}
		}
	}
	walk(value)
	return sources
}

func findSearchValue(value any, key string) string {
	switch item := value.(type) {
	case map[string]any:
		if found, ok := item[key].(string); ok && found != "" {
			return found
		}
		for _, child := range item {
			if found := findSearchValue(child, key); found != "" {
				return found
			}
		}
	case []any:
		for _, child := range item {
			if found := findSearchValue(child, key); found != "" {
				return found
			}
		}
	}
	return ""
}

func extractSearchResult(conversationID string, conversation map[string]any) SearchResult {
	type candidate struct {
		terminal   bool
		createTime float64
		message    map[string]any
		answer     string
	}
	candidates := []candidate{}
	messageList := conversationBranchMessages(conversation)
	if len(messageList) == 0 {
		if mapping, ok := conversation["mapping"].(map[string]any); ok {
			for _, rawNode := range mapping {
				node, _ := rawNode.(map[string]any)
				if message, _ := node["message"].(map[string]any); message != nil {
					messageList = append(messageList, message)
				}
			}
		}
	}
	{
		for _, message := range messageList {
			author, _ := message["author"].(map[string]any)
			if textOf(author["role"]) != "assistant" {
				continue
			}
			content, _ := message["content"].(map[string]any)
			contentType := strings.ToLower(textOf(content["content_type"]))
			recipient := strings.ToLower(textOf(message["recipient"]))
			if contentType == "code" || contentType == "thoughts" || contentType == "reasoning_recap" || (recipient != "" && recipient != "all") {
				continue
			}
			answer := searchMessageText(message)
			if answer == "" {
				continue
			}
			metadata, _ := message["metadata"].(map[string]any)
			finishDetails, _ := metadata["finish_details"].(map[string]any)
			terminal := message["end_turn"] == true || metadata["is_complete"] == true
			switch textOf(finishDetails["type"]) {
			case "finished_successfully", "finished_partial_completion", "stop":
				terminal = true
			}
			createTime := 0.0
			if value, ok := message["create_time"].(float64); ok {
				createTime = value
			}
			candidates = append(candidates, candidate{terminal: terminal, createTime: createTime, message: message, answer: answer})
		}
	}
	best := candidate{}
	for _, item := range candidates {
		if (item.terminal && !best.terminal) || (item.terminal == best.terminal && item.createTime > best.createTime) {
			best = item
		}
	}
	message := best.message
	if message == nil {
		message = map[string]any{}
	}
	metadata, _ := message["metadata"].(map[string]any)
	finishDetails, _ := metadata["finish_details"].(map[string]any)
	status := textOf(finishDetails["type"])
	if status == "" {
		status = textOf(metadata["status"])
	}
	if status == "" {
		status = findSearchValue(message, "status")
	}
	sources := extractSearchSources(message)
	seen := map[string]bool{}
	for _, item := range sources {
		seen[textOf(item["url"])] = true
	}
	for _, link := range searchURLRe.FindAllString(best.answer, -1) {
		if cleaned := cleanSearchURL(link); cleaned != "" && !seen[cleaned] {
			seen[cleaned] = true
			sources = append(sources, map[string]any{"title": "", "url": cleaned, "snippet": "", "source_type": ""})
		}
	}
	createTime := 0.0
	if value, ok := message["create_time"].(float64); ok {
		createTime = value
	}
	return SearchResult{
		ConversationID: conversationID, Status: status, Answer: best.answer, Sources: sources,
		ImageGroups: collectSearchImageGroups(message), AssistantMessageID: textOf(message["id"]), CreateTime: createTime,
	}
}

// Search 执行 ChatGPT 网页搜索（prepare → f/conversation → 轮询 conversation 结果）。
func (c *Client) Search(ctx context.Context, prompt, model string, timeout time.Duration) (SearchResult, error) {
	if c.AccessToken == "" {
		return SearchResult{}, errors.New("access_token is required for search")
	}
	if strings.TrimSpace(model) == "" {
		model = "gpt-5-5"
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	deadline := time.Now().Add(timeout)
	// 1. prepare。
	preparePayload := map[string]any{
		"action": "next", "fork_from_shared_post": false, "parent_message_id": "client-created-root",
		"model": model, "client_prepare_state": "success", "timezone_offset_min": -480,
		"timezone": "Asia/Shanghai", "conversation_mode": map[string]any{"kind": "primary_assistant"},
		"system_hints": []string{"search"},
		"partial_query": map[string]any{
			"id": randomUUID(), "author": map[string]any{"role": "user"},
			"content": map[string]any{"content_type": "text", "parts": []any{prompt}},
		},
		"supports_buffering": true, "supported_encodings": []string{"v1"},
		"client_contextual_info": map[string]any{"app_name": "chatgpt.com"},
	}
	prepareResult, err := c.doJSON(ctx, http.MethodPost, "/backend-api/f/conversation/prepare", preparePayload, map[string]string{
		"Accept": "application/json", "Content-Type": "application/json", "X-Conduit-Token": "no-token",
	}, 60*time.Second)
	if err != nil {
		return SearchResult{}, err
	}
	conduitToken := textOf(prepareResult["conduit_token"])
	if conduitToken == "" {
		return SearchResult{}, errors.New("missing conduit_token")
	}
	if err := c.Bootstrap(ctx); err != nil {
		return SearchResult{}, err
	}
	requirements, err := c.GetChatRequirements(ctx)
	if err != nil {
		return SearchResult{}, err
	}
	// 2. 启动搜索会话。
	payload := map[string]any{
		"action": "next",
		"messages": []any{map[string]any{
			"id": randomUUID(), "author": map[string]any{"role": "user"}, "create_time": float64(time.Now().UnixNano()) / 1e9,
			"content": map[string]any{"content_type": "text", "parts": []any{prompt}},
			"metadata": map[string]any{
				"developer_mode_connector_ids": []any{}, "selected_github_repos": []any{},
				"selected_all_github_repos": false, "system_hints": []string{"search"},
				"serialization_metadata": map[string]any{"custom_symbol_offsets": []any{}},
			},
		}},
		"parent_message_id": "client-created-root", "model": model, "client_prepare_state": "success",
		"timezone_offset_min": -480, "timezone": "Asia/Shanghai",
		"conversation_mode": map[string]any{"kind": "primary_assistant"}, "enable_message_followups": true,
		"system_hints": []any{}, "supports_buffering": true, "supported_encodings": []string{"v1"},
		"force_use_search": true, "client_reported_search_source": "conversation_composer_web_icon",
		"client_contextual_info": map[string]any{
			"is_dark_mode": false, "time_since_loaded": 36, "page_height": 925, "page_width": 886,
			"pixel_ratio": 2, "screen_height": 1440, "screen_width": 2560, "app_name": "chatgpt.com",
		},
		"paragen_cot_summary_display_override": "allow", "force_parallel_switch": "auto",
	}
	encoded, _ := json.Marshal(payload)
	path := "/backend-api/f/conversation"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, strings.NewReader(string(encoded)))
	if err != nil {
		return SearchResult{}, err
	}
	extra := map[string]string{
		"Content-Type": "application/json", "Accept": "text/event-stream",
		"OpenAI-Sentinel-Chat-Requirements-Token": requirements.Token,
		"X-Oai-Turn-Trace-Id":                     randomUUID(),
	}
	if requirements.ProofToken != "" {
		extra["OpenAI-Sentinel-Proof-Token"] = requirements.ProofToken
	}
	if conduitToken != "" {
		extra["X-Conduit-Token"] = conduitToken
	}
	request.Header = c.headers(path, extra)
	streamClient := *c.HTTPClient
	streamClient.Timeout = time.Duration(time.Until(deadline).Seconds()+1) * time.Second
	response, err := streamClient.Do(request)
	if err != nil {
		return SearchResult{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body := make([]byte, 0)
		_ = json.NewDecoder(response.Body).Decode(&body)
		return SearchResult{}, fmt.Errorf("ChatGPT 搜索接口返回 HTTP %d", response.StatusCode)
	}
	conversationID := ""
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(data), &payload) == nil {
			if id := findSearchValue(payload, "conversation_id"); id != "" && conversationID == "" {
				conversationID = id
			}
		}
	}
	if conversationID == "" {
		return SearchResult{}, errors.New("conversation_id not found in stream")
	}
	// 3. 轮询结果。
	lastAnswer := ""
	stableHits := 0
	var lastResult SearchResult
	for time.Now().Before(deadline) {
		detail, err := c.doJSON(ctx, http.MethodGet, "/backend-api/conversation/"+url.PathEscape(conversationID), nil, map[string]string{
			"Accept": "application/json", "Referer": c.BaseURL + "/c/" + conversationID,
		}, 60*time.Second)
		if err == nil {
			lastResult = extractSearchResult(conversationID, detail)
			if lastResult.Answer != "" {
				switch lastResult.Status {
				case "finished_successfully", "finished_partial_completion", "stop":
					return lastResult, nil
				}
				if lastResult.Answer == lastAnswer {
					stableHits++
					if stableHits >= 2 {
						return lastResult, nil
					}
				} else {
					stableHits = 0
					lastAnswer = lastResult.Answer
				}
			}
		}
		time.Sleep(3 * time.Second)
	}
	if lastResult.Answer != "" {
		return lastResult, nil
	}
	return SearchResult{}, errors.New("web search timed out")
}

func normalizeSearchImageGroup(value any) map[string]any {
	payload := map[string]any{}
	switch current := value.(type) {
	case string:
		if json.Unmarshal([]byte(strings.TrimSpace(current)), &payload) != nil {
			return nil
		}
	case map[string]any:
		payload = current
	default:
		return nil
	}
	rawQueries := payload["query"]
	if rawQueries == nil {
		rawQueries = payload["queries"]
	}
	queries := []string{}
	switch current := rawQueries.(type) {
	case string:
		if text := strings.TrimSpace(current); text != "" {
			queries = append(queries, text)
		}
	case []any:
		for _, item := range current {
			if text := strings.TrimSpace(textOf(item)); text != "" {
				queries = append(queries, text)
			}
			if len(queries) >= 6 {
				break
			}
		}
	}
	if len(queries) == 0 {
		return nil
	}
	group := map[string]any{"queries": queries}
	if aspectRatio := strings.TrimSpace(textOf(payload["aspect_ratio"])); aspectRatio != "" {
		group["aspect_ratio"] = aspectRatio
	}
	if count := toPositiveInt(payload["num_per_query"]); count > 0 {
		group["num_per_query"] = count
	}
	return group
}

func toPositiveInt(value any) int {
	switch current := value.(type) {
	case float64:
		if current > 0 {
			return int(current)
		}
	case int:
		if current > 0 {
			return current
		}
	case string:
		result := 0
		for _, ch := range strings.TrimSpace(current) {
			if ch < '0' || ch > '9' {
				return 0
			}
			result = result*10 + int(ch-'0')
		}
		return result
	}
	return 0
}

func collectSearchImageGroups(payload any) []any {
	groups := []any{}
	seen := map[string]bool{}
	add := func(value any) {
		group := normalizeSearchImageGroup(value)
		if group == nil {
			return
		}
		encoded, _ := json.Marshal(group)
		key := string(encoded)
		if seen[key] {
			return
		}
		seen[key] = true
		groups = append(groups, group)
	}
	var walk func(any)
	walk = func(value any) {
		switch current := value.(type) {
		case string:
			for _, match := range searchImageRe.FindAllStringSubmatch(current, -1) {
				if len(match) > 1 {
					add(match[1])
				}
			}
		case []any:
			for _, item := range current {
				walk(item)
			}
		case map[string]any:
			if imageGroup, ok := current["image_group"]; ok {
				switch imageGroup.(type) {
				case map[string]any, string:
					add(imageGroup)
				}
				walk(imageGroup)
			}
			blockType := strings.ToLower(strings.TrimSpace(textOf(current["type"])))
			if blockType == "" {
				blockType = strings.ToLower(strings.TrimSpace(textOf(current["name"])))
			}
			if blockType == "" {
				blockType = strings.ToLower(strings.TrimSpace(textOf(current["block_type"])))
			}
			_, hasQuery := current["query"]
			_, hasAspect := current["aspect_ratio"]
			_, hasNum := current["num_per_query"]
			if blockType == "image_group" || (hasQuery && (hasAspect || hasNum)) {
				add(current)
			}
			for _, child := range current {
				walk(child)
			}
		}
	}
	walk(payload)
	return groups
}

// conversationBranchMessages 沿 current_node 回溯当前分支消息，避免遍历历史分支。
func conversationBranchMessages(conversation map[string]any) []map[string]any {
	mapping, _ := conversation["mapping"].(map[string]any)
	current := textOf(conversation["current_node"])
	if mapping == nil || current == "" {
		return nil
	}
	result := []map[string]any{}
	visited := map[string]bool{}
	for current != "" && !visited[current] {
		visited[current] = true
		node, _ := mapping[current].(map[string]any)
		if node == nil {
			break
		}
		if message, ok := node["message"].(map[string]any); ok && message != nil {
			result = append(result, message)
		}
		current = textOf(node["parent"])
	}
	return result
}
