package modelapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"chatgptapi/internal/chatgpt"
)

const (
	maxImageInputs        = 10
	maxImageInputBytes    = 10 << 20
	maxTotalImageBytes    = 100 << 20
	maxImageReferenceSize = 10 << 20
)

var (
	imageReferenceFields = map[string]bool{
		"image": true, "image[]": true, "images": true, "images[]": true, "image_url": true, "image_url[]": true,
	}
	maskReferenceFields = map[string]bool{"mask": true, "mask[]": true}
)

type imageEditInput struct {
	data     []byte
	path     string
	size     int64
	filename string
	mimeType string
}

func newImageEditInput(data []byte, filename, mimeType string) (imageEditInput, error) {
	if strings.TrimSpace(filename) == "" {
		filename = "image.png"
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "image/png"
	}
	item := imageEditInput{filename: filename, mimeType: mimeType, size: int64(len(data))}
	temporary, err := os.CreateTemp("", "chatgpt2api-image-input-*")
	if err != nil {
		return imageEditInput{}, err
	}
	path := temporary.Name()
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		_ = os.Remove(path)
		return imageEditInput{}, err
	}
	if err := temporary.Close(); err != nil {
		_ = os.Remove(path)
		return imageEditInput{}, err
	}
	item.path = path
	item.data = nil
	return item, nil
}

func (item imageEditInput) readBytes() ([]byte, error) {
	if item.path != "" {
		return os.ReadFile(item.path)
	}
	return item.data, nil
}

func (item imageEditInput) byteSize() int {
	if item.path != "" {
		return int(item.size)
	}
	if item.size > 0 && len(item.data) == 0 {
		return int(item.size)
	}
	return len(item.data)
}

func (item *imageEditInput) cleanup() {
	if item == nil {
		return
	}
	if item.path != "" {
		_ = os.Remove(item.path)
		item.path = ""
	}
	item.data = nil
}

func spoolImageEditInput(item imageEditInput) (imageEditInput, error) {
	if item.path != "" {
		if item.size == 0 {
			item.size = int64(len(item.data))
		}
		return item, nil
	}
	return newImageEditInput(item.data, item.filename, item.mimeType)
}

func cleanupImageEditInputs(items []imageEditInput) {
	for index := range items {
		items[index].cleanup()
	}
}

func decodeBase64ImageInput(encoded, filename, mimeType string) (imageEditInput, error) {
	encoded = strings.TrimSpace(encoded)
	if len(encoded) > ((maxImageReferenceSize+2)/3)*4+4 {
		return imageEditInput{}, invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return imageEditInput{}, invalidImageInputError("invalid base64 image data")
	}
	if len(data) > maxImageReferenceSize {
		return imageEditInput{}, invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
	}
	if strings.TrimSpace(filename) == "" {
		filename = "image.png"
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "image/png"
	}
	return imageEditInput{data: data, filename: filename, mimeType: mimeType}, nil
}

func decodeDataImageURL(value string) (imageEditInput, error) {
	header, payload, found := strings.Cut(value, ",")
	if !found {
		return imageEditInput{}, invalidImageInputError("invalid data image URL")
	}
	mimeType := strings.TrimPrefix(strings.Split(header, ";")[0], "data:")
	if mimeType == "" {
		mimeType = "image/png"
	}
	if !strings.HasPrefix(strings.ToLower(mimeType), "image/") {
		return imageEditInput{}, invalidImageInputError("image_url must point to an image")
	}
	var data []byte
	var err error
	if strings.Contains(strings.ToLower(header), ";base64") {
		if len(payload) > ((maxImageReferenceSize+2)/3)*4+4 {
			return imageEditInput{}, invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
		}
		data, err = base64.StdEncoding.DecodeString(payload)
	} else {
		if len(payload) > maxImageReferenceSize*3 {
			return imageEditInput{}, invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
		}
		var decoded string
		decoded, err = url.PathUnescape(payload)
		data = []byte(decoded)
	}
	if err != nil || len(data) == 0 {
		return imageEditInput{}, invalidImageInputError("invalid data image URL")
	}
	if len(data) > maxImageReferenceSize {
		return imageEditInput{}, invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
	}
	return imageEditInput{data: data, filename: "image_url.png", mimeType: mimeType}, nil
}

func isPublicImageHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	addresses, err := net.LookupIP(host)
	if err != nil || len(addresses) == 0 {
		return false
	}
	for _, ip := range addresses {
		if !isPublicImageIP(ip) {
			return false
		}
	}
	return true
}

func isPublicImageIP(ip net.IP) bool {
	return ip != nil && ip.IsGlobalUnicast() && !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast()
}

// pinPublicImageHost 在直连图片下载中将 DNS 解析和实际拨号合并为一次受校验的 IP 连接，降低 DNS 重绑定风险。
func pinPublicImageHost(transport *http.Transport) {
	if transport == nil || transport.Proxy != nil {
		return
	}
	dial := transport.DialContext
	if dial == nil {
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		dial = dialer.DialContext
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addresses := make([]net.IPAddr, 0, 1)
		if parsedIP := net.ParseIP(host); parsedIP != nil {
			addresses = append(addresses, net.IPAddr{IP: parsedIP})
		} else {
			addresses, err = net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
		}
		if len(addresses) == 0 {
			return nil, fmt.Errorf("图片地址没有可用 IP")
		}
		for _, resolved := range addresses {
			if !isPublicImageIP(resolved.IP) {
				return nil, fmt.Errorf("图片地址解析到非公网 IP")
			}
		}
		var lastErr error
		for _, resolved := range addresses {
			connection, dialErr := dial(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
			if dialErr == nil {
				return connection, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

func validateImageReferenceURL(link string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return nil, invalidImageInputError("image_url must be a public HTTP(S) URL")
	}
	if parsed.User != nil || parsed.Fragment != "" {
		return nil, invalidImageInputError("image_url must be a public HTTP(S) URL")
	}
	if !isPublicImageHost(parsed.Hostname()) {
		return nil, invalidImageInputError("image_url must point to a public image")
	}
	return parsed, nil
}

func downloadImageEditURL(ctx context.Context, target upstreamTarget, link string) (imageEditInput, error) {
	parsed, err := validateImageReferenceURL(link)
	if err != nil {
		return imageEditInput{}, err
	}
	client := target.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	} else {
		copied := *client
		client = &copied
	}
	transport, ok := client.Transport.(*http.Transport)
	if client.Transport == nil {
		transport, ok = http.DefaultTransport.(*http.Transport)
	}
	if ok {
		pinnedTransport := transport.Clone()
		pinPublicImageHost(pinnedTransport)
		client.Transport = pinnedTransport
		defer pinnedTransport.CloseIdleConnections()
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return http.ErrUseLastResponse
		}
		if _, err := validateImageReferenceURL(req.URL.String()); err != nil {
			return err
		}
		return nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return imageEditInput{}, err
	}
	response, err := client.Do(request)
	if err != nil {
		return imageEditInput{}, invalidImageInputError("下载远程图片失败")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return imageEditInput{}, invalidImageInputError(fmt.Sprintf("下载远程图片失败：HTTP %d", response.StatusCode))
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]))
	if contentType != "" && contentType != "application/octet-stream" && !strings.HasPrefix(contentType, "image/") {
		return imageEditInput{}, invalidImageInputError("image_url must point to an image")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxImageReferenceSize+1))
	if err != nil || len(data) == 0 {
		return imageEditInput{}, invalidImageInputError("图片内容为空")
	}
	if len(data) > maxImageReferenceSize {
		return imageEditInput{}, invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
	}
	filename := path.Base(parsed.Path)
	if filename == "" || filename == "." || filename == "/" {
		filename = "image_url.png"
	}
	return imageEditInput{data: data, filename: filename, mimeType: contentType}, nil
}

func parseImageSourceValue(ctx context.Context, target upstreamTarget, value any, defaultName string) ([]imageEditInput, error) {
	switch current := value.(type) {
	case nil:
		return nil, nil
	case string:
		text := strings.TrimSpace(current)
		if text == "" {
			return nil, nil
		}
		if strings.HasPrefix(text, "[") || strings.HasPrefix(text, "{") {
			var decoded any
			if json.Unmarshal([]byte(text), &decoded) == nil {
				return parseImageSourceValue(ctx, target, decoded, defaultName)
			}
		}
		if strings.HasPrefix(strings.ToLower(text), "data:") {
			item, err := decodeDataImageURL(text)
			if err != nil {
				return nil, err
			}
			item, err = spoolImageEditInput(item)
			if err != nil {
				return nil, err
			}
			return []imageEditInput{item}, nil
		}
		if strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") {
			item, err := downloadImageEditURL(ctx, target, text)
			if err != nil {
				return nil, err
			}
			item, err = spoolImageEditInput(item)
			if err != nil {
				return nil, err
			}
			return []imageEditInput{item}, nil
		}
		item, err := decodeBase64ImageInput(text, defaultName, "image/png")
		if err != nil {
			return nil, err
		}
		item, err = spoolImageEditInput(item)
		if err != nil {
			return nil, err
		}
		return []imageEditInput{item}, nil
	case []any:
		result := []imageEditInput{}
		for _, raw := range current {
			items, err := parseImageSourceValue(ctx, target, raw, defaultName)
			if err != nil {
				cleanupImageEditInputs(result)
				return nil, err
			}
			result = append(result, items...)
		}
		return result, nil
	case map[string]any:
		if fileID := strings.TrimSpace(fmt.Sprint(current["file_id"])); fileID != "" && fileID != "<nil>" {
			return nil, invalidImageInputError("file_id image references are not supported; use image_url instead")
		}
		if inline := firstValue(current["b64_json"], firstValue(current["base64"], "")); inline != "" {
			filename := firstValue(current["filename"], firstValue(current["file_name"], defaultName))
			mimeType := firstValue(current["mime_type"], firstValue(current["mimeType"], "image/png"))
			item, err := decodeBase64ImageInput(inline, filename, mimeType)
			if err != nil {
				return nil, err
			}
			item, err = spoolImageEditInput(item)
			if err != nil {
				return nil, err
			}
			return []imageEditInput{item}, nil
		}
		if source, ok := current["source"].(map[string]any); ok && strings.EqualFold(fmt.Sprint(source["type"]), "base64") {
			encoded := firstValue(source["data"], "")
			if encoded != "" {
				mimeType := firstValue(source["media_type"], firstValue(source["mime_type"], "image/png"))
				item, err := decodeBase64ImageInput(encoded, defaultName, mimeType)
				if err != nil {
					return nil, err
				}
				item, err = spoolImageEditInput(item)
				if err != nil {
					return nil, err
				}
				return []imageEditInput{item}, nil
			}
		}
		if value, ok := current["image_url"]; ok {
			if object, ok := value.(map[string]any); ok {
				return parseImageSourceValue(ctx, target, object["url"], defaultName)
			}
			return parseImageSourceValue(ctx, target, value, defaultName)
		}
		if value, ok := current["url"]; ok {
			return parseImageSourceValue(ctx, target, value, defaultName)
		}
		return nil, invalidImageInputError("image reference must include image_url")
	default:
		return nil, invalidImageInputError("invalid image reference")
	}
}

func validateImageInputList(items []imageEditInput) error {
	if len(items) > maxImageInputs {
		return invalidImageInputError(fmt.Sprintf("at most %d image inputs are supported", maxImageInputs))
	}
	total := 0
	for _, item := range items {
		size := item.byteSize()
		if size == 0 {
			return invalidImageInputError("image file is empty")
		}
		if size > maxImageInputBytes {
			return invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
		}
		total += size
		if total > maxTotalImageBytes {
			return invalidImageInputError("combined image inputs exceed 100MB limit")
		}
	}
	return nil
}

func compositeImageEditInputs(images, masks []imageEditInput) ([]imageEditInput, error) {
	if len(masks) == 0 {
		return images, nil
	}
	for index := range images {
		maskIndex := index
		if maskIndex >= len(masks) {
			maskIndex = len(masks) - 1
		}
		imageData, err := images[index].readBytes()
		if err != nil {
			return nil, invalidImageInputError("图片输入读取失败")
		}
		maskData, err := masks[maskIndex].readBytes()
		if err != nil {
			return nil, invalidImageInputError("mask 读取失败")
		}
		data, err := chatgpt.CompositeMaskPNG(imageData, maskData)
		if err != nil {
			return nil, invalidImageInputError(err.Error())
		}
		filename := strings.TrimSuffix(images[index].filename, path.Ext(images[index].filename)) + ".png"
		images[index].cleanup()
		replacement, err := newImageEditInput(data, filename, "image/png")
		if err != nil {
			return nil, err
		}
		images[index] = replacement
	}
	return images, nil
}

func readMultipartImageInput(part *multipart.Part, filename, mimeType string) (imageEditInput, error) {
	var file *os.File
	var tempPath string
	total := 0
	cleanup := func() {
		if file != nil {
			_ = file.Close()
			file = nil
		}
		if tempPath != "" {
			_ = os.Remove(tempPath)
			tempPath = ""
		}
	}
	chunk := make([]byte, 64*1024)
	for {
		count, err := part.Read(chunk)
		if count > 0 {
			total += count
			if total > maxImageInputBytes {
				cleanup()
				return imageEditInput{}, invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
			}
			if file == nil {
				temporary, createErr := os.CreateTemp("", "chatgpt2api-image-input-*")
				if createErr != nil {
					cleanup()
					return imageEditInput{}, createErr
				}
				file = temporary
				tempPath = temporary.Name()
			}
			if file != nil {
				if _, writeErr := file.Write(chunk[:count]); writeErr != nil {
					cleanup()
					return imageEditInput{}, writeErr
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			cleanup()
			return imageEditInput{}, invalidImageInputError("图片附件读取失败")
		}
	}
	if total == 0 {
		cleanup()
		return imageEditInput{}, invalidImageInputError("image file is empty")
	}
	if file != nil {
		if err := file.Close(); err != nil {
			cleanup()
			return imageEditInput{}, err
		}
		file = nil
		return imageEditInput{path: tempPath, size: int64(total), filename: filename, mimeType: mimeType}, nil
	}
	return imageEditInput{}, invalidImageInputError("image file is empty")
}

func parseImageFieldValue(ctx context.Context, target upstreamTarget, value string, defaultName string) ([]imageEditInput, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if strings.HasPrefix(value, "[") || strings.HasPrefix(value, "{") {
		var decoded any
		if err := json.Unmarshal([]byte(value), &decoded); err == nil {
			return parseImageSourceValue(ctx, target, decoded, defaultName)
		}
	}
	return parseImageSourceValue(ctx, target, value, defaultName)
}

// collectChatGPTImageEditSources 读取 multipart 字段和文件，按 Python 限制校验并准备 mask 合成。
func collectChatGPTImageEditSources(ctx context.Context, target upstreamTarget, reader *multipart.Reader, fields map[string]string) ([]imageEditInput, []imageEditInput, error) {
	images := []imageEditInput{}
	masks := []imageEditInput{}
	succeeded := false
	defer func() {
		if !succeeded {
			cleanupImageEditInputs(images)
			cleanupImageEditInputs(masks)
		}
	}()
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, invalidImageInputError("multipart 请求无效")
		}
		field := part.FormName()
		if part.FileName() == "" {
			data, _ := io.ReadAll(io.LimitReader(part, 2<<20))
			value := strings.TrimSpace(string(data))
			if imageReferenceFields[field] {
				items, parseErr := parseImageFieldValue(ctx, target, value, "image.png")
				if parseErr != nil {
					_ = part.Close()
					return nil, nil, parseErr
				}
				images = append(images, items...)
			} else if maskReferenceFields[field] {
				items, parseErr := parseImageFieldValue(ctx, target, value, "mask.png")
				if parseErr != nil {
					_ = part.Close()
					return nil, nil, parseErr
				}
				masks = append(masks, items...)
			} else {
				fields[field] = value
			}
			_ = part.Close()
			continue
		}
		switch {
		case imageReferenceFields[field]:
			if len(images) >= maxImageInputs {
				_ = part.Close()
				return nil, nil, invalidImageInputError(fmt.Sprintf("at most %d image inputs are supported", maxImageInputs))
			}
			name := part.FileName()
			mimeType := part.Header.Get("Content-Type")
			item, readErr := readMultipartImageInput(part, name, mimeType)
			_ = part.Close()
			if readErr != nil {
				return nil, nil, readErr
			}
			images = append(images, item)
		case maskReferenceFields[field]:
			if len(masks) >= maxImageInputs {
				_ = part.Close()
				return nil, nil, invalidImageInputError(fmt.Sprintf("at most %d mask inputs are supported", maxImageInputs))
			}
			name := part.FileName()
			mimeType := part.Header.Get("Content-Type")
			item, readErr := readMultipartImageInput(part, name, mimeType)
			_ = part.Close()
			if readErr != nil {
				return nil, nil, readErr
			}
			masks = append(masks, item)
		default:
			_ = part.Close()
		}
	}
	if err := validateImageInputList(images); err != nil {
		return nil, nil, err
	}
	if err := validateImageInputList(masks); err != nil {
		return nil, nil, err
	}
	if len(images) == 0 {
		return nil, nil, invalidImageInputError("image file or image_url is required")
	}
	composited, err := compositeImageEditInputs(images, masks)
	if err != nil {
		return nil, nil, err
	}
	cleanupImageEditInputs(masks)
	succeeded = true
	return composited, nil, nil
}

func validateImageSourceShape(value any) ([]int, error) {
	switch current := value.(type) {
	case nil:
		return nil, nil
	case string:
		text := strings.TrimSpace(current)
		if text == "" {
			return nil, nil
		}
		if strings.HasPrefix(text, "[") || strings.HasPrefix(text, "{") {
			var decoded any
			if json.Unmarshal([]byte(text), &decoded) == nil {
				return validateImageSourceShape(decoded)
			}
		}
		if strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") {
			if _, err := validateImageReferenceURL(text); err != nil {
				return nil, err
			}
			return []int{0}, nil
		}
		if strings.HasPrefix(strings.ToLower(text), "data:") {
			item, err := decodeDataImageURL(text)
			if err != nil {
				return nil, err
			}
			return []int{len(item.data)}, nil
		}
		item, err := decodeBase64ImageInput(text, "image.png", "image/png")
		if err != nil {
			return nil, err
		}
		return []int{len(item.data)}, nil
	case []any:
		sizes := []int{}
		for _, raw := range current {
			items, err := validateImageSourceShape(raw)
			if err != nil {
				return nil, err
			}
			sizes = append(sizes, items...)
		}
		return sizes, nil
	case map[string]any:
		if fileID := strings.TrimSpace(fmt.Sprint(current["file_id"])); fileID != "" && fileID != "<nil>" {
			return nil, invalidImageInputError("file_id image references are not supported; use image_url instead")
		}
		if inline := firstValue(current["b64_json"], firstValue(current["base64"], "")); inline != "" {
			item, err := decodeBase64ImageInput(inline, "image.png", firstValue(current["mime_type"], "image/png"))
			if err != nil {
				return nil, err
			}
			return []int{len(item.data)}, nil
		}
		if source, ok := current["source"].(map[string]any); ok && strings.EqualFold(fmt.Sprint(source["type"]), "base64") {
			encoded := firstValue(source["data"], "")
			if encoded != "" {
				item, err := decodeBase64ImageInput(encoded, "image.png", firstValue(source["media_type"], firstValue(source["mime_type"], "image/png")))
				if err != nil {
					return nil, err
				}
				return []int{len(item.data)}, nil
			}
		}
		if value, ok := current["image_url"]; ok {
			if object, ok := value.(map[string]any); ok {
				return validateImageSourceShape(object["url"])
			}
			return validateImageSourceShape(value)
		}
		if value, ok := current["url"]; ok {
			return validateImageSourceShape(value)
		}
		return nil, invalidImageInputError("image reference must include image_url")
	default:
		return nil, invalidImageInputError("invalid image reference")
	}
}

func validateImageSizes(sizes []int, kind string) error {
	if len(sizes) > maxImageInputs {
		return invalidImageInputError(fmt.Sprintf("at most %d %s inputs are supported", maxImageInputs, kind))
	}
	total := 0
	for _, size := range sizes {
		if size > maxImageInputBytes {
		return invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
		}
		total += size
		if total > maxTotalImageBytes {
			return invalidImageInputError(fmt.Sprintf("combined %s inputs exceed 100MB limit", kind))
		}
	}
	return nil
}

func parseFormBool(value string) (bool, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "true", "1", "yes", "y", "on":
		return true, nil
	case "false", "0", "no", "n", "off":
		return false, nil
	default:
		return false, invalidImageInputError("stream must be a boolean")
	}
}

func measureMultipartImagePart(part *multipart.Part) (int, error) {
	written, err := io.Copy(io.Discard, io.LimitReader(part, maxImageInputBytes+1))
	if err != nil {
		return 0, invalidImageInputError("图片附件读取失败")
	}
	if written == 0 {
		return 0, invalidImageInputError("image file is empty")
	}
	if written > maxImageInputBytes {
		return 0, invalidImageInputError("参考图过大，请压缩在 10MB 以内再使用")
	}
	return int(written), nil
}

func validateMultipartImageEditFile(bodyFile, contentType string) error {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" || strings.TrimSpace(params["boundary"]) == "" {
		return invalidImageInputError("multipart 请求无效")
	}
	file, err := os.Open(bodyFile)
	if err != nil {
		return err
	}
	defer file.Close()
	reader := multipart.NewReader(file, params["boundary"])
	imageSizes := []int{}
	maskSizes := []int{}
	for {
		part, nextErr := reader.NextPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return invalidImageInputError("multipart 请求无效")
		}
		field := part.FormName()
		if part.FileName() == "" {
			if imageReferenceFields[field] || maskReferenceFields[field] {
				data, _ := io.ReadAll(io.LimitReader(part, 2<<20))
				sizes, parseErr := validateImageSourceShape(strings.TrimSpace(string(data)))
				if parseErr != nil {
					_ = part.Close()
					return parseErr
				}
				if imageReferenceFields[field] {
					imageSizes = append(imageSizes, sizes...)
				} else {
					maskSizes = append(maskSizes, sizes...)
				}
			}
			_ = part.Close()
			continue
		}
		switch {
		case imageReferenceFields[field]:
			size, measureErr := measureMultipartImagePart(part)
			_ = part.Close()
			if measureErr != nil {
				return measureErr
			}
			imageSizes = append(imageSizes, size)
		case maskReferenceFields[field]:
			size, measureErr := measureMultipartImagePart(part)
			_ = part.Close()
			if measureErr != nil {
				return measureErr
			}
			maskSizes = append(maskSizes, size)
		default:
			_ = part.Close()
		}
	}
	if err := validateImageSizes(imageSizes, "image"); err != nil {
		return err
	}
	if err := validateImageSizes(maskSizes, "mask"); err != nil {
		return err
	}
	if len(imageSizes) == 0 {
		return invalidImageInputError("image file or image_url is required")
	}
	return nil
}

func writeMultipartImagePart(writer *multipart.Writer, field, filename, mimeType string, data []byte) error {
	filename = strings.TrimSpace(filename)
	if filename == "" {
		filename = "image.png"
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = http.DetectContentType(data)
	}
	filename = strings.NewReplacer("\\", "\\\\", `"`, `\"`).Replace(filename)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, field, filename))
	header.Set("Content-Type", mimeType)
	part, err := writer.CreatePart(header)
	if err != nil {
		return err
	}
	_, err = part.Write(data)
	return err
}

func buildOpenAICompatibleImageEditMultipart(ctx context.Context, target upstreamTarget, body []byte) ([]byte, string, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, "", invalidImageInputError("invalid JSON body")
	}
	prompt := strings.TrimSpace(chatGPTMessageText(payload["prompt"]))
	if prompt == "" {
		return nil, "", invalidImageInputError("prompt is required")
	}
	model := strings.TrimSpace(chatGPTMessageText(payload["model"]))
	if model == "" {
		model = "gpt-image-2"
	}
	images := []imageEditInput{}
	defer func() { cleanupImageEditInputs(images) }()
	for _, key := range []string{"images", "image", "image_url"} {
		if value, ok := payload[key]; ok {
			items, err := parseImageSourceValue(ctx, target, value, "image.png")
			if err != nil {
				return nil, "", err
			}
			images = append(images, items...)
		}
	}
	masks := []imageEditInput{}
	defer cleanupImageEditInputs(masks)
	if value, ok := payload["mask"]; ok {
		items, err := parseImageSourceValue(ctx, target, value, "mask.png")
		if err != nil {
			return nil, "", err
		}
		masks = append(masks, items...)
	}
	if err := validateImageInputList(images); err != nil {
		return nil, "", err
	}
	if err := validateImageInputList(masks); err != nil {
		return nil, "", err
	}
	if len(images) == 0 {
		return nil, "", invalidImageInputError("image file or image_url is required")
	}
	images, err := compositeImageEditInputs(images, masks)
	if err != nil {
		return nil, "", err
	}
	if err := validateImageInputList(images); err != nil {
		return nil, "", err
	}
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	if err := writer.WriteField("prompt", prompt); err != nil {
		return nil, "", err
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, "", err
	}
	if value := strings.TrimSpace(firstValue(payload["n"], "")); value != "" {
		if err := writer.WriteField("n", value); err != nil {
			return nil, "", err
		}
	}
	for _, key := range []string{"size", "quality", "response_format", "output_format", "stream", "frame_count", "frame_duration_ms"} {
		if value := strings.TrimSpace(firstValue(payload[key], "")); value != "" {
			if err := writer.WriteField(key, value); err != nil {
				return nil, "", err
			}
		}
	}
	fieldName := "image"
	if len(images) > 1 {
		fieldName = "image[]"
	}
	for _, image := range images {
		data, readErr := image.readBytes()
		if readErr != nil {
			return nil, "", invalidImageInputError("图片输入读取失败")
		}
		if err := writeMultipartImagePart(writer, fieldName, image.filename, image.mimeType, data); err != nil {
			return nil, "", err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return buffer.Bytes(), writer.FormDataContentType(), nil
}

const imageBase64JSONError = "JSON 图生图不支持 Base64 或内嵌图片数据，请改用 multipart/form-data 上传图片文件，或在 image_url 中提供公开 HTTPS 图片链接"
const imageURLHTTPSRequiredError = "image_url 只接受公开 HTTPS 图片链接；Base64 或 data:image 不支持，请改用 multipart/form-data 上传图片文件"

func validateImageEditJSONPayload(payload map[string]any) error {
	for _, key := range []string{"image", "images", "mask", "base64", "b64_json", "base64_images", "image_base64"} {
		if value, ok := payload[key]; ok && value != nil {
			return invalidImageInputError(imageBase64JSONError)
		}
	}
	_, err := imageEditHTTPSURLs(payload)
	return err
}

func imageEditHTTPSURLs(payload map[string]any) ([]string, error) {
	value, ok := payload["image_url"]
	if !ok || value == nil {
		return nil, invalidImageInputError("请在 image_url 中提供公开 HTTPS 图片链接，或改用 multipart/form-data 上传图片文件")
	}
	urls := []string{}
	var collect func(any) error
	collect = func(current any) error {
		switch item := current.(type) {
		case string:
			link := strings.TrimSpace(item)
			parsed, err := validateImageReferenceURL(link)
			if err != nil || parsed.Scheme != "https" {
				return invalidImageInputError(imageURLHTTPSRequiredError)
			}
			urls = append(urls, link)
			if len(urls) > maxImageInputs {
				return invalidImageInputError(fmt.Sprintf("最多支持 %d 张参考图", maxImageInputs))
			}
			return nil
		case []any:
			for _, child := range item {
				if err := collect(child); err != nil {
					return err
				}
			}
			return nil
		case map[string]any:
			urlValue, exists := item["url"]
			if !exists {
				return invalidImageInputError(imageBase64JSONError)
			}
			return collect(urlValue)
		default:
			return invalidImageInputError(imageBase64JSONError)
		}
	}
	if err := collect(value); err != nil {
		return nil, err
	}
	if len(urls) == 0 {
		return nil, invalidImageInputError("请在 image_url 中提供公开 HTTPS 图片链接，或改用 multipart/form-data 上传图片文件")
	}
	return urls, nil
}

func appendImageURLsToPrompt(prompt string, urls []string) string {
	if len(urls) == 0 {
		return strings.TrimSpace(prompt)
	}
	return strings.TrimSpace(prompt) + "\n\n参考图片 URL：\n" + strings.Join(urls, "\n")
}

func imageEditJSONHasEmbeddedImage(body []byte) bool {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return true
	}
	for _, key := range []string{"image", "images", "image_url", "mask"} {
		if raw, ok := payload[key]; ok && len(bytes.TrimSpace(raw)) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return true
		}
	}
	return false
}
