package chatgpt

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// UploadedFile 表示已上传到 ChatGPT 后端的图片引用。
type UploadedFile struct {
	FileID   string
	FileName string
	FileSize int
	MimeType string
	Width    int
	Height   int
}

func detectImageMime(data []byte) string {
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg"
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return "image/gif"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return "image/png"
}

func extensionForImageMime(mimeType string) string {
	switch strings.ToLower(mimeType) {
	case "image/jpeg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	default:
		return "png"
	}
}

// UploadImage 上传一张图片并返回 file-service 引用。
func (c *Client) UploadImage(ctx context.Context, data []byte, fileName string) (UploadedFile, error) {
	c.imageStage("image_uploading")
	if len(data) == 0 {
		return UploadedFile{}, errors.New("图片内容为空")
	}
	mimeType := detectImageMime(data)
	width, height := 0, 0
	if config, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		width, height = config.Width, config.Height
	}
	if strings.TrimSpace(fileName) == "" {
		fileName = "image." + extensionForImageMime(mimeType)
	}
	path := "/backend-api/files"
	payload, err := c.doJSON(ctx, http.MethodPost, path, map[string]any{
		"file_name": fileName, "file_size": len(data), "use_case": "multimodal", "width": width, "height": height,
	}, map[string]string{"Accept": "application/json"}, 60*time.Second)
	if err != nil {
		return UploadedFile{}, err
	}
	fileID := textOf(payload["file_id"])
	uploadURL := textOf(payload["upload_url"])
	if fileID == "" || uploadURL == "" {
		return UploadedFile{}, errors.New("上传响应缺少 file_id 或 upload_url")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(data))
	if err != nil {
		return UploadedFile{}, err
	}
	request.Header.Set("Content-Type", mimeType)
	request.Header.Set("x-ms-blob-type", "BlockBlob")
	request.Header.Set("x-ms-version", "2020-04-08")
	request.Header.Set("Origin", c.BaseURL)
	request.Header.Set("Referer", c.BaseURL+"/")
	request.Header.Set("User-Agent", c.UserAgent)
	request.Header.Set("Accept", "application/json, text/plain, */*")
	client := *c.HTTPClient
	client.Timeout = 120 * time.Second
	response, err := client.Do(request)
	if err != nil {
		return UploadedFile{}, err
	}
	response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return UploadedFile{}, errors.New("图片上传失败：HTTP " + response.Status)
	}
	confirmPath := "/backend-api/files/" + url.PathEscape(fileID) + "/uploaded"
	if _, err := c.doJSON(ctx, http.MethodPost, confirmPath, map[string]any{}, map[string]string{"Accept": "application/json"}, 60*time.Second); err != nil {
		return UploadedFile{}, err
	}
	return UploadedFile{FileID: fileID, FileName: fileName, FileSize: len(data), MimeType: mimeType, Width: width, Height: height}, nil
}

// UploadImageFile 从磁盘文件流式上传图片，避免图生图重试时把整张参考图重新读入内存。
// 文件由调用方负责创建和清理，本方法只在请求期间持有文件句柄。
func (c *Client) UploadImageFile(ctx context.Context, filePath, fileName, mimeHint string) (UploadedFile, error) {
	c.imageStage("image_uploading")
	file, err := os.Open(filePath)
	if err != nil {
		return UploadedFile{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() <= 0 {
		if err == nil {
			err = errors.New("图片内容为空")
		}
		return UploadedFile{}, err
	}
	if info.Size() > int64(10<<20) {
		return UploadedFile{}, errors.New("参考图过大，请压缩在 10MB 以内再使用")
	}
	header := make([]byte, 512)
	read, readErr := file.Read(header)
	if readErr != nil && readErr != io.EOF {
		return UploadedFile{}, readErr
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return UploadedFile{}, err
	}
	mimeType := strings.TrimSpace(mimeHint)
	if mimeType == "" || !strings.HasPrefix(strings.ToLower(mimeType), "image/") {
		mimeType = detectImageMime(header[:read])
	}
	width, height := 0, 0
	if config, _, err := image.DecodeConfig(file); err == nil {
		width, height = config.Width, config.Height
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return UploadedFile{}, err
	}
	if strings.TrimSpace(fileName) == "" {
		fileName = "image." + extensionForImageMime(mimeType)
	}
	return c.uploadImageStream(ctx, file, info.Size(), fileName, mimeType, width, height)
}

func (c *Client) uploadImageStream(ctx context.Context, body io.Reader, size int64, fileName, mimeType string, width, height int) (UploadedFile, error) {
	path := "/backend-api/files"
	payload, err := c.doJSON(ctx, http.MethodPost, path, map[string]any{
		"file_name": fileName, "file_size": size, "use_case": "multimodal", "width": width, "height": height,
	}, map[string]string{"Accept": "application/json"}, 60*time.Second)
	if err != nil {
		return UploadedFile{}, err
	}
	fileID := textOf(payload["file_id"])
	uploadURL := textOf(payload["upload_url"])
	if fileID == "" || uploadURL == "" {
		return UploadedFile{}, errors.New("上传响应缺少 file_id 或 upload_url")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, body)
	if err != nil {
		return UploadedFile{}, err
	}
	request.ContentLength = size
	request.Header.Set("Content-Type", mimeType)
	request.Header.Set("x-ms-blob-type", "BlockBlob")
	request.Header.Set("x-ms-version", "2020-04-08")
	request.Header.Set("Origin", c.BaseURL)
	request.Header.Set("Referer", c.BaseURL+"/")
	request.Header.Set("User-Agent", c.UserAgent)
	request.Header.Set("Accept", "application/json, text/plain, */*")
	client := *c.HTTPClient
	client.Timeout = 120 * time.Second
	response, err := client.Do(request)
	if err != nil {
		return UploadedFile{}, err
	}
	response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return UploadedFile{}, errors.New("图片上传失败：HTTP " + response.Status)
	}
	confirmPath := "/backend-api/files/" + url.PathEscape(fileID) + "/uploaded"
	if _, err := c.doJSON(ctx, http.MethodPost, confirmPath, map[string]any{}, map[string]string{"Accept": "application/json"}, 60*time.Second); err != nil {
		return UploadedFile{}, err
	}
	return UploadedFile{FileID: fileID, FileName: fileName, FileSize: int(size), MimeType: mimeType, Width: width, Height: height}, nil
}

// UploadedDocument 表示已上传到 ChatGPT 后端的文档附件。
type UploadedDocument struct {
	FileID        string
	LibraryFileID string
	FileName      string
	FileSize      int
	MimeType      string
}

func findLibraryFileID(value any) string {
	switch current := value.(type) {
	case map[string]any:
		for _, key := range []string{"metadata_object_id", "library_file_id"} {
			if found, ok := current[key].(string); ok && strings.HasPrefix(found, "libfile_") {
				return found
			}
		}
		for _, item := range current {
			if found := findLibraryFileID(item); found != "" {
				return found
			}
		}
	case []any:
		for _, item := range current {
			if found := findLibraryFileID(item); found != "" {
				return found
			}
		}
	}
	return ""
}

// UploadDocument 上传一个文档附件并返回 file-service/library 引用。
func (c *Client) UploadDocument(ctx context.Context, data []byte, fileName, mimeType string) (UploadedDocument, error) {
	if c.AccessToken == "" {
		return UploadedDocument{}, errors.New("authenticated upstream account required for document attachment")
	}
	if len(data) == 0 {
		return UploadedDocument{}, errors.New("attachment payload is empty")
	}
	if strings.TrimSpace(fileName) == "" {
		fileName = "document.txt"
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "application/octet-stream"
	}
	preparePath := "/backend-api/f/conversation/prepare"
	preparePayload := map[string]any{
		"attachment_mime_types": []string{mimeType}, "client_prepare_state": "sent", "action": "next",
		"model": "auto", "parent_message_id": "client-created-root", "timezone": "Asia/Shanghai",
		"timezone_offset_min": -480, "is_do_not_remember": false,
		"local_function_names": []string{"local.continue_in_work"}, "client_prepare_dispatch": "immediate",
		"client_prepare_source": "file_picker",
	}
	prepareResult, err := c.doJSON(ctx, http.MethodPost, preparePath, preparePayload, map[string]string{"Accept": "application/json"}, 60*time.Second)
	if err != nil {
		return UploadedDocument{}, err
	}
	conduitToken := textOf(prepareResult["conduit_token"])
	extra := map[string]string{"Accept": "application/json"}
	if conduitToken != "" {
		extra["X-Conduit-Token"] = conduitToken
	}
	fileResult, err := c.doJSON(ctx, http.MethodPost, "/backend-api/files", map[string]any{
		"entry_surface": "chat_composer", "file_name": fileName, "file_size": len(data),
		"client_resolved_mime_type": mimeType, "mime_resolution_source": "filename_extension",
		"mime_type": mimeType, "reset_rate_limits": false, "supports_direct_azure_multipart": true,
		"timezone_offset_min": -480, "use_case": "my_files", "store_in_library": true,
		"library_persistence_mode": "opportunistic",
	}, extra, 60*time.Second)
	if err != nil {
		return UploadedDocument{}, err
	}
	fileID := textOf(fileResult["file_id"])
	uploadURL := textOf(fileResult["upload_url"])
	if fileID == "" || uploadURL == "" {
		return UploadedDocument{}, errors.New("attachment upload ticket missing file_id/upload_url")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(data))
	if err != nil {
		return UploadedDocument{}, err
	}
	request.Header.Set("Content-Type", mimeType)
	request.Header.Set("x-ms-blob-type", "BlockBlob")
	request.Header.Set("x-ms-blob-content-type", mimeType)
	request.Header.Set("x-ms-version", "2020-04-08")
	request.Header.Set("Origin", c.BaseURL)
	request.Header.Set("Referer", c.BaseURL+"/")
	request.Header.Set("User-Agent", c.UserAgent)
	request.Header.Set("Accept", "application/json, text/plain, */*")
	client := *c.HTTPClient
	client.Timeout = 120 * time.Second
	response, err := client.Do(request)
	if err != nil {
		return UploadedDocument{}, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		response.Body.Close()
		return UploadedDocument{}, errors.New("附件上传失败：HTTP " + response.Status + ": " + truncate(string(body), 1200))
	}
	response.Body.Close()
	streamExtra := map[string]string{"Accept": "text/event-stream"}
	if conduitToken != "" {
		streamExtra["X-Conduit-Token"] = conduitToken
	}
	streamBody, _ := json.Marshal(map[string]any{
		"entry_surface": "chat_composer", "file_id": fileID, "file_name": fileName,
		"index_for_retrieval": true, "library_persistence_mode": "opportunistic",
		"metadata":  map[string]any{"store_in_library": true, "is_project_thread": false},
		"mime_type": mimeType, "use_case": "my_files",
	})
	streamRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/backend-api/files/process_upload_stream", bytes.NewReader(streamBody))
	if err != nil {
		return UploadedDocument{}, err
	}
	streamRequest.Header = c.headers("/backend-api/files/process_upload_stream", streamExtra)
	streamRequest.Header.Set("Content-Type", "application/json")
	streamClient := *c.HTTPClient
	streamClient.Timeout = 180 * time.Second
	streamResponse, err := streamClient.Do(streamRequest)
	if err != nil {
		return UploadedDocument{}, err
	}
	defer streamResponse.Body.Close()
	if streamResponse.StatusCode < 200 || streamResponse.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(streamResponse.Body, 4<<10))
		return UploadedDocument{}, errors.New("附件摄取失败：HTTP " + streamResponse.Status + ": " + truncate(string(body), 1200))
	}
	libraryFileID := ""
	scanner := bufio.NewScanner(streamResponse.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var event map[string]any
		if json.Unmarshal([]byte(payload), &event) != nil {
			continue
		}
		if libraryFileID == "" {
			libraryFileID = findLibraryFileID(event)
		}
		if strings.Contains(payload, "file.processing.completed") {
			break
		}
	}
	return UploadedDocument{FileID: fileID, LibraryFileID: libraryFileID, FileName: fileName, FileSize: len(data), MimeType: mimeType}, nil
}
