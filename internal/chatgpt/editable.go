package chatgpt

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	EditableFileModel          = "gpt-5-5-thinking"
	EditableFileThinkingEffort = "extended"
)

// EditableFileResult 表示一次可编辑文件任务的产出。
type EditableFileResult struct {
	ConversationID string
	Text           string
	PrimaryName    string
	PrimaryData    []byte
	ArchiveName    string
	ArchiveData    []byte
}

func (c *Client) prepareEditableConversation(ctx context.Context, prompt string, uploaded []UploadedFile) (string, error) {
	path := "/backend-api/f/conversation/prepare"
	payload := map[string]any{
		"action":                "next",
		"fork_from_shared_post": false,
		"parent_message_id":     "client-created-root",
		"model":                 EditableFileModel,
		"client_prepare_state":  "success",
		"timezone_offset_min":   -480,
		"timezone":              "Asia/Shanghai",
		"conversation_mode":     map[string]any{"kind": "primary_assistant"},
		"system_hints":          []any{},
		"partial_query": map[string]any{
			"id":      randomUUID(),
			"author":  map[string]any{"role": "user"},
			"content": map[string]any{"content_type": "text", "parts": []any{prompt}},
		},
		"supports_buffering":     true,
		"supported_encodings":    []string{"v1"},
		"client_contextual_info": map[string]any{"app_name": "chatgpt.com"},
		"thinking_effort":        EditableFileThinkingEffort,
	}
	if len(uploaded) > 0 {
		mimeTypes := []string{}
		for _, item := range uploaded {
			mimeTypes = append(mimeTypes, item.MimeType)
		}
		payload["attachment_mime_types"] = mimeTypes
	}
	result, err := c.doJSON(ctx, http.MethodPost, path, payload, map[string]string{
		"Accept": "application/json", "Content-Type": "application/json", "X-Conduit-Token": "no-token",
	}, 60*time.Second)
	if err != nil {
		return "", err
	}
	conduit := textOf(result["conduit_token"])
	if conduit == "" {
		return "", errors.New("missing conduit_token")
	}
	return conduit, nil
}

func (c *Client) runEditableConversation(ctx context.Context, prompt string, uploaded []UploadedFile, conduitToken string, requirements Requirements) (string, string, []string, []string, []string, error) {
	parts := []any{}
	attachments := []any{}
	for _, item := range uploaded {
		parts = append(parts, map[string]any{
			"content_type": "image_asset_pointer", "asset_pointer": "sediment://" + item.FileID,
			"size_bytes": item.FileSize, "width": item.Width, "height": item.Height,
		})
		attachments = append(attachments, map[string]any{
			"id": item.FileID, "size": item.FileSize, "name": item.FileName, "mime_type": item.MimeType,
			"width": item.Width, "height": item.Height, "source": "library", "is_big_paste": false,
		})
	}
	message := map[string]any{"id": randomUUID(), "author": map[string]any{"role": "user"}, "create_time": float64(time.Now().UnixNano()) / 1e9}
	if len(uploaded) > 0 {
		parts = append(parts, prompt)
		message["content"] = map[string]any{"content_type": "multimodal_text", "parts": parts}
		message["metadata"] = map[string]any{
			"attachments": attachments, "developer_mode_connector_ids": []any{}, "selected_sources": []any{},
			"selected_github_repos": []any{}, "selected_all_github_repos": false,
			"serialization_metadata": map[string]any{"custom_symbol_offsets": []any{}},
		}
	} else {
		message["content"] = map[string]any{"content_type": "text", "parts": []any{prompt}}
	}
	payload := map[string]any{
		"action": "next", "messages": []any{message}, "parent_message_id": "client-created-root",
		"model": EditableFileModel, "client_prepare_state": "sent", "timezone_offset_min": -480,
		"timezone": "Asia/Shanghai", "conversation_mode": map[string]any{"kind": "primary_assistant"},
		"enable_message_followups": true, "system_hints": []any{}, "supports_buffering": true,
		"supported_encodings": []string{"v1"},
		"client_contextual_info": map[string]any{
			"is_dark_mode": false, "time_since_loaded": 401, "page_height": 1138, "page_width": 803,
			"pixel_ratio": 2, "screen_height": 1440, "screen_width": 2560, "app_name": "chatgpt.com",
		},
		"paragen_cot_summary_display_override": "allow", "force_parallel_switch": "auto",
		"thinking_effort": EditableFileThinkingEffort,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", "", nil, nil, nil, err
	}
	path := "/backend-api/f/conversation"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, strings.NewReader(string(encoded)))
	if err != nil {
		return "", "", nil, nil, nil, err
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
	client := *c.HTTPClient
	client.Timeout = 5 * time.Minute
	response, err := client.Do(request)
	if err != nil {
		return "", "", nil, nil, nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return "", "", nil, nil, nil, fmt.Errorf("ChatGPT 可编辑文件接口返回 HTTP %d: %s", response.StatusCode, truncate(string(body), 300))
	}
	conversationID, text := "", ""
	fileIDs, sedimentIDs, links := []string{}, []string{}, []string{}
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
		if json.Unmarshal([]byte(data), &payload) != nil {
			continue
		}
		if value := textOf(payload["conversation_id"]); value != "" {
			conversationID = value
		}
		collectAssetIDs(payload, &fileIDs, &sedimentIDs)
		collectEditableArtifacts(payload, &fileIDs, &sedimentIDs, &links)
		if message, ok := payload["message"].(map[string]any); ok {
			if content, ok := message["content"].(map[string]any); ok {
				if parts, ok := content["parts"].([]any); ok {
					builder := strings.Builder{}
					for _, part := range parts {
						if value, ok := part.(string); ok {
							builder.WriteString(value)
						}
					}
					if builder.Len() > 0 {
						text = builder.String()
					}
				}
			}
		}
	}
	if conversationID != "" && len(fileIDs) == 0 && len(sedimentIDs) == 0 && len(links) == 0 {
		if ids, sediments, err := c.conversationImageIDs(ctx, conversationID); err == nil {
			fileIDs, sedimentIDs = ids, sediments
		}
	}
	return conversationID, text, fileIDs, sedimentIDs, links, nil
}

func (c *Client) downloadArtifact(ctx context.Context, conversationID, link string) ([]byte, string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, "", err
	}
	request.Header = c.headers("/", map[string]string{"Accept": "*/*"})
	client := *c.HTTPClient
	client.Timeout = 120 * time.Second
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		return nil
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, "", fmt.Errorf("下载可编辑文件失败：HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (256<<20)+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > 256<<20 {
		return nil, "", errors.New("可编辑文件超过 256MB 限制")
	}
	name := ""
	if disposition := response.Header.Get("Content-Disposition"); disposition != "" {
		if index := strings.Index(disposition, "filename="); index >= 0 {
			name = strings.Trim(strings.TrimSpace(disposition[index+len("filename="):]), `"'`)
			if semicolon := strings.Index(name, ";"); semicolon >= 0 {
				name = name[:semicolon]
			}
		}
	}
	if name == "" {
		if parsed, err := url.Parse(link); err == nil {
			name = parsed.Path
			if slash := strings.LastIndex(name, "/"); slash >= 0 {
				name = name[slash+1:]
			}
		}
	}
	return data, name, nil
}

// RunEditableFile 执行可编辑文件（PPT/PSD）生成并下载结果。
func (c *Client) RunEditableFile(ctx context.Context, prompt, kind string, base64Images []string) (EditableFileResult, error) {
	if c.AccessToken == "" {
		return EditableFileResult{}, errors.New("access_token is required for editable file export")
	}
	if err := c.Bootstrap(ctx); err != nil {
		return EditableFileResult{}, err
	}
	requirements, err := c.GetChatRequirements(ctx)
	if err != nil {
		return EditableFileResult{}, err
	}
	uploaded := []UploadedFile{}
	for index, encoded := range base64Images {
		payload := strings.TrimSpace(encoded)
		if comma := strings.Index(payload, ","); strings.HasPrefix(payload, "data:") && comma > 0 {
			payload = payload[comma+1:]
		}
		data, err := base64.StdEncoding.DecodeString(payload)
		if err != nil || len(data) == 0 {
			continue
		}
		file, err := c.UploadImage(ctx, data, fmt.Sprintf("image_%d.png", index+1))
		if err != nil {
			return EditableFileResult{}, err
		}
		uploaded = append(uploaded, file)
	}
	conduit, err := c.prepareEditableConversation(ctx, prompt, uploaded)
	if err != nil {
		return EditableFileResult{}, err
	}
	conversationID, text, fileIDs, sedimentIDs, links, err := c.runEditableConversation(ctx, prompt, uploaded, conduit, requirements)
	if err != nil {
		return EditableFileResult{}, err
	}
	result := EditableFileResult{ConversationID: conversationID, Text: text}
	primarySuffix := ".pptx"
	if kind == "psd" {
		primarySuffix = ".psd"
	}
	seen := map[string]bool{}
	downloadCandidates := func() {
		for _, link := range links {
			if link == "" || seen["link:"+link] {
				continue
			}
			seen["link:"+link] = true
			if data, name, err := c.downloadArtifact(ctx, conversationID, link); err == nil && len(data) > 0 {
				assignEditableArtifact(&result, kind, primarySuffix, name, data)
			}
		}
		for _, fileID := range fileIDs {
			if fileID == "" || seen["file:"+fileID] {
				continue
			}
			seen["file:"+fileID] = true
			if link, err := c.fileDownloadURL(ctx, fileID); err == nil && link != "" {
				if data, name, err := c.downloadArtifact(ctx, conversationID, link); err == nil && len(data) > 0 {
					assignEditableArtifact(&result, kind, primarySuffix, name, data)
				}
			}
		}
		for _, sedimentID := range sedimentIDs {
			if sedimentID == "" || conversationID == "" || seen["sediment:"+sedimentID] {
				continue
			}
			seen["sediment:"+sedimentID] = true
			if link, err := c.attachmentDownloadURL(ctx, conversationID, sedimentID); err == nil && link != "" {
				if data, name, err := c.downloadArtifact(ctx, conversationID, link); err == nil && len(data) > 0 {
					assignEditableArtifact(&result, kind, primarySuffix, name, data)
				}
			}
		}
	}
	downloadCandidates()
	// 轮询会话详情，等待异步 artifact 产出。
	deadline := time.Now().Add(60 * time.Second)
	for conversationID != "" && (len(result.PrimaryData) == 0 || len(result.ArchiveData) == 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)
		detail, err := c.doJSON(ctx, http.MethodGet, "/backend-api/conversation/"+url.PathEscape(conversationID), nil, map[string]string{
			"Accept":  "application/json",
			"Referer": c.BaseURL + "/c/" + conversationID,
		}, 60*time.Second)
		if err != nil {
			continue
		}
		collectEditableArtifacts(detail, &fileIDs, &sedimentIDs, &links)
		downloadCandidates()
	}
	if len(result.PrimaryData) == 0 && len(result.ArchiveData) == 0 {
		return result, errors.New("ChatGPT 后端未返回可下载的可编辑文件")
	}
	return result, nil
}

func assignEditableArtifact(result *EditableFileResult, kind, primarySuffix, name string, data []byte) {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, primarySuffix) || (kind == "ppt" && strings.HasSuffix(lower, ".ppt")):
		if len(result.PrimaryData) == 0 {
			result.PrimaryData, result.PrimaryName = data, name
		}
	case strings.HasSuffix(lower, ".zip"):
		if len(result.ArchiveData) == 0 {
			result.ArchiveData, result.ArchiveName = data, name
		}
	}
}

func collectEditableArtifacts(value any, fileIDs, sedimentIDs, links *[]string) {
	switch current := value.(type) {
	case map[string]any:
		if pointer, ok := current["asset_pointer"].(string); ok {
			for _, match := range fileServiceIDRe.FindAllStringSubmatch(pointer, -1) {
				if len(match) > 1 {
					addUnique(fileIDs, match[1])
				}
			}
			for _, match := range realImageFileIDRe.FindAllString(pointer, -1) {
				addUnique(fileIDs, match)
			}
			for _, match := range sedimentIDRe.FindAllStringSubmatch(pointer, -1) {
				if len(match) > 1 {
					addUnique(sedimentIDs, match[1])
				}
			}
		}
		for _, key := range []string{"attachment_id", "file_id"} {
			if id, ok := current[key].(string); ok && id != "" {
				addUnique(fileIDs, id)
			}
		}
		for _, key := range []string{"download_url", "url"} {
			if link, ok := current[key].(string); ok && strings.HasPrefix(link, "http") {
				addUnique(links, link)
			}
		}
		for _, item := range current {
			collectEditableArtifacts(item, fileIDs, sedimentIDs, links)
		}
	case []any:
		for _, item := range current {
			collectEditableArtifacts(item, fileIDs, sedimentIDs, links)
		}
	}
}
