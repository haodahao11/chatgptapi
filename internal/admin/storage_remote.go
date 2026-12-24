package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxCFBedFileBytes     = 100*1024*1024 - 64*1024
	maxCFBedResponseBytes = 64 * 1024
)

var cfbedReservedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001:db8::/32"),
}

var cfbedNextEndpoint atomic.Uint64

func normalizeCFBedURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" || strings.ContainsAny(raw, "\\\r\n\t ") {
		return nil, errors.New("CF 图床地址必须是无认证信息及查询参数的公网 HTTP(S) 地址")
	}
	parsed.Path = strings.TrimSuffix(strings.TrimRight(parsed.Path, "/"), "/upload")
	parsed.RawPath = ""
	return parsed, nil
}

// 使用校验后的地址建立实际连接，避免 DNS 二次解析或环境代理绕过地址限制。
func cfbedDirectHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, errors.New("CF 图床连接地址无效")
			}
			addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(addresses) == 0 {
				return nil, errors.New("CF 图床域名解析失败")
			}
			for _, address := range addresses {
				if !isPublicIP(address.IP) {
					return nil, errors.New("CF 图床地址不能指向内网或保留地址")
				}
			}
			for _, address := range addresses {
				connection, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(address.IP.String(), port))
				if dialErr == nil {
					return connection, nil
				}
				if ctx.Err() != nil {
					break
				}
			}
			return nil, errors.New("CF 图床连接失败")
		},
	}
	return &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// cfbedHTTPClient 与 Python CFBedClient 保持一致：始终关闭环境代理并直连，
// 不继承系统代理、配置代理或代理组，避免 CF 图床请求被错误转发。
func (s *Store) cfbedHTTPClient(timeout time.Duration) *http.Client {
	return cfbedDirectHTTPClient(timeout)
}

func (h *Handler) storageSettings() (string, map[string]any) {
	effective, _, _, _ := h.store.settingsSnapshot()
	storage, _ := effective["image_storage"].(map[string]any)
	if storage == nil {
		storage = map[string]any{"mode": "local"}
	}
	mode := strings.ToLower(textValue(storage["mode"]))
	if mode == "" {
		mode = "local"
	}
	return mode, storage
}

func webdavURL(base, root, relative string) string {
	base = strings.TrimRight(base, "/")
	parts := []string{strings.Trim(root, "/")}
	if relative != "" {
		parts = append(parts, strings.TrimLeft(filepath.ToSlash(relative), "/"))
	}
	segments := []string{}
	for _, part := range strings.Split(strings.Join(parts, "/"), "/") {
		if part != "" {
			segments = append(segments, url.PathEscape(part))
		}
	}
	if len(segments) == 0 {
		return base + "/"
	}
	return base + "/" + strings.Join(segments, "/")
}

func (s *Store) webdavRequest(method, address, username, password string, body []byte, contentType string) (*http.Response, error) {
	request, err := http.NewRequest(method, address, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if username != "" || password != "" {
		request.SetBasicAuth(username, password)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	client := s.HTTPClientDefault(30*time.Second, true)
	return client.Do(request)
}

func (s *Store) ensureWebDAVDirectories(base, root, relative, username, password string) error {
	if root == "" {
		return nil
	}
	current := ""
	for _, segment := range strings.Split(strings.Trim(root, "/"), "/") {
		if segment == "" {
			continue
		}
		current += "/" + segment
		response, err := s.webdavRequest("MKCOL", strings.TrimRight(base, "/")+current, username, password, nil, "")
		if err != nil {
			return err
		}
		response.Body.Close()
		if response.StatusCode >= 400 && response.StatusCode != http.StatusMethodNotAllowed {
			return fmt.Errorf("WebDAV MKCOL 返回 HTTP %d", response.StatusCode)
		}
	}
	directory := path.Dir(strings.TrimLeft(filepath.ToSlash(relative), "/"))
	if directory == "." || directory == "" {
		return nil
	}
	current = ""
	for _, segment := range strings.Split(strings.Join([]string{strings.Trim(root, "/"), directory}, "/"), "/") {
		if segment == "" {
			continue
		}
		current += "/" + url.PathEscape(segment)
		response, err := s.webdavRequest("MKCOL", strings.TrimRight(base, "/")+current, username, password, nil, "")
		if err != nil {
			return err
		}
		response.Body.Close()
		if response.StatusCode >= 400 && response.StatusCode != http.StatusMethodNotAllowed {
			return fmt.Errorf("WebDAV MKCOL 返回 HTTP %d", response.StatusCode)
		}
	}
	return nil
}

func (s *Store) putWebDAV(settings map[string]any, relative string, data []byte, contentType string) (string, error) {
	base := strings.TrimRight(textValue(settings["webdav_url"]), "/")
	if base == "" {
		return "", errors.New("WebDAV URL 不能为空")
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("WebDAV URL 无效")
	}
	username, password := textValue(settings["webdav_username"]), textValue(settings["webdav_password"])
	root := strings.Trim(textValue(settings["webdav_root_path"]), "/")
	if err := s.ensureWebDAVDirectories(base, root, relative, username, password); err != nil {
		return "", err
	}
	target := webdavURL(base, root, relative)
	response, err := s.webdavRequest(http.MethodPut, target, username, password, data, contentType)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("WebDAV PUT 返回 HTTP %d", response.StatusCode)
	}
	return target, nil
}

func (h *Handler) testWebDAV(settings map[string]any) map[string]any {
	target, err := h.store.putWebDAV(settings, ".chatgpt2api_webdav_test.txt", []byte("chatgpt2api webdav test\n"), "text/plain")
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	response, err := h.store.webdavRequest(http.MethodDelete, target, textValue(settings["webdav_username"]), textValue(settings["webdav_password"]), nil, "")
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode != http.StatusNotFound {
		return map[string]any{"ok": false, "status": response.StatusCode, "error": fmt.Sprintf("WebDAV DELETE 返回 HTTP %d", response.StatusCode)}
	}
	return map[string]any{"ok": true, "status": 200, "error": nil}
}

func (h *Handler) syncWebDAV(settings map[string]any) (int, int, int) {
	assets, _ := h.store.listImageAssets()
	uploaded, skipped, failed := 0, 0, 0
	for _, asset := range assets {
		if textValue(asset["webdav_url"]) != "" {
			skipped++
			continue
		}
		relative := textValue(asset["path"])
		full, err := safeAssetPath(h.store.imagesDirectory(), relative)
		if err != nil {
			failed++
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			failed++
			continue
		}
		contentType := "application/octet-stream"
		switch strings.ToLower(filepath.Ext(relative)) {
		case ".png":
			contentType = "image/png"
		case ".jpg", ".jpeg":
			contentType = "image/jpeg"
		case ".webp":
			contentType = "image/webp"
		case ".gif":
			contentType = "image/gif"
		}
		target, err := h.store.putWebDAV(settings, relative, data, contentType)
		if err != nil {
			failed++
			continue
		}
		asset["webdav_url"] = target
		encoded, _ := json.Marshal(asset)
		if _, err := h.store.db.Exec(`UPDATE image_assets SET metadata=? WHERE path=?`, string(encoded), relative); err != nil {
			failed++
			continue
		}
		uploaded++
	}
	return uploaded, skipped, failed
}

func cfbedEndpoint(settings map[string]any) (string, string, error) {
	valid, err := cfbedEndpoints(settings)
	if err != nil {
		return "", "", err
	}
	index := cfbedNextEndpoint.Add(1) - 1
	selected := valid[index%uint64(len(valid))]
	return selected[0], selected[1], nil
}

func cfbedEndpoints(settings map[string]any) ([][2]string, error) {
	raw, _ := settings["cfbed_endpoints"].([]any)
	if len(raw) == 0 {
		if typed, ok := settings["cfbed_endpoints"].([]map[string]any); ok {
			raw = make([]any, 0, len(typed))
			for _, item := range typed {
				raw = append(raw, item)
			}
		}
	}
	valid := make([][2]string, 0, len(raw))
	var firstErr error
	for _, entry := range raw {
		endpoint, _ := entry.(map[string]any)
		if endpoint == nil {
			continue
		}
		apiURL := strings.TrimRight(textValue(endpoint["api_url"]), "/")
		password := textValue(endpoint["password"])
		if apiURL == "" || password == "" {
			continue
		}
		parsed, err := normalizeCFBedURL(apiURL)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := validatePublicHost(parsed.Hostname()); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		valid = append(valid, [2]string{strings.TrimRight(parsed.String(), "/"), password})
	}
	if len(valid) > 0 {
		return valid, nil
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, errors.New("CF 图床尚未配置，请在设置中填写 API 地址和认证码")
}

func validatePublicHost(host string) error {
	lower := strings.ToLower(host)
	if lower == "localhost" {
		return errors.New("CF 图床地址不能指向本机")
	}
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return errors.New("CF 图床地址不能指向内网或保留地址")
		}
		return nil
	}
	addresses, err := net.LookupIP(host)
	if err != nil || len(addresses) == 0 {
		return errors.New("CF 图床域名解析失败")
	}
	for _, ip := range addresses {
		if !isPublicIP(ip) {
			return errors.New("CF 图床地址不能指向内网或保留地址")
		}
	}
	return nil
}
func isPublicIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return false
	}
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	address = address.Unmap()
	for _, reserved := range cfbedReservedNetworks {
		if reserved.Contains(address) {
			return false
		}
	}
	return true
}

func (s *Store) uploadCFBed(base, password, relative string, data []byte) (string, error) {
	if len(data) == 0 || len(data) > maxCFBedFileBytes {
		return "", errors.New("CF 图床上传文件为空或超过单次上传大小限制（约 100 MB）")
	}
	if strings.TrimSpace(password) == "" {
		return "", errors.New("请填写 CF 图床上传认证码")
	}
	baseURL, err := normalizeCFBedURL(base)
	if err != nil {
		return "", err
	}
	// 仅缓冲 multipart 头尾，图片二进制通过 Reader 直接发送，不复制整张图片。
	var envelope bytes.Buffer
	writer := multipart.NewWriter(&envelope)
	filename := path.Base(relative)
	fileType := mime.TypeByExtension(strings.ToLower(path.Ext(filename)))
	if fileType == "" {
		fileType = http.DetectContentType(data)
	}
	header := make(textproto.MIMEHeader)
	escapedFilename := strings.NewReplacer("\\", "\\\\", `"`, `\"`).Replace(filename)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, escapedFilename))
	header.Set("Content-Type", fileType)
	_, err = writer.CreatePart(header)
	if err != nil {
		return "", err
	}
	headerLength := envelope.Len()
	if err := writer.Close(); err != nil {
		return "", err
	}
	directory := path.Dir(relative)
	if directory == "." {
		directory = ""
	}
	query := url.Values{"authCode": {password}, "returnFormat": {"full"}, "serverCompress": {"false"}, "uploadFolder": {strings.TrimRight("chatgpt2api/"+directory, "/")}}
	uploadURL := *baseURL
	uploadURL.Path += "/upload"
	uploadURL.RawQuery = query.Encode()
	requestBody := io.MultiReader(bytes.NewReader(envelope.Bytes()[:headerLength]), bytes.NewReader(data), bytes.NewReader(envelope.Bytes()[headerLength:]))
	request, err := http.NewRequest(http.MethodPost, uploadURL.String(), requestBody)
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "chatgpt2api-go/1.0")
	request.ContentLength = int64(envelope.Len()) + int64(len(data))
	response, err := s.cfbedHTTPClient(60 * time.Second).Do(request)
	if err != nil {
		// url.Error 包含 authCode，禁止将底层错误原样返回给面板和日志。
		return "", errors.New("CF 图床请求失败，请检查网络、地址及上传限制")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return "", errors.New("CF 图床拒绝上传，请检查上传认证码及访问限制")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// 与 Python CFBedClient 一致，不把上游正文或带认证参数的 URL 带入日志。
		return "", fmt.Errorf("CF 图床上传失败：HTTP %d，请检查格式和渠道限制", response.StatusCode)
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxCFBedResponseBytes+1))
	if err != nil {
		return "", err
	}
	if len(payload) > maxCFBedResponseBytes {
		return "", errors.New("CF 图床响应超过大小限制")
	}
	var raw any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return "", errors.New("CF 图床未返回有效的文件地址")
	}
	item := raw
	if list, ok := raw.([]any); ok && len(list) == 1 {
		item = list[0]
	}
	object, _ := item.(map[string]any)
	link := textValue(object["src"])
	if link == "" {
		return "", errors.New("CF 图床未返回有效文件地址")
	}
	parsed, err := url.Parse(link)
	if err != nil {
		return "", err
	}
	if !parsed.IsAbs() {
		remoteBase := *baseURL
		remoteBase.Path += "/"
		parsed = remoteBase.ResolveReference(parsed)
	}
	if parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", errors.New("CF 图床返回地址无效")
	}
	if err := validatePublicHost(parsed.Hostname()); err != nil {
		return "", err
	}
	return parsed.String(), nil
}

// testCFBedURL 测试指定的 CF 图床节点，供设置页面逐节点测试使用。
// 该接口只验证节点可达性，不需要上传文件，也不需要认证码。
func (h *Handler) testCFBedURL(raw string) map[string]any {
	baseURL, err := normalizeCFBedURL(raw)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	request, err := http.NewRequest(http.MethodHead, baseURL.String(), nil)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": "CF 图床地址无效"}
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "chatgpt2api-go/1.0")
	response, err := h.store.cfbedHTTPClient(10 * time.Second).Do(request)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": "CF 图床请求失败，请检查网络及地址配置"}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return map[string]any{"ok": false, "status": response.StatusCode, "error": fmt.Sprintf("CF 图床连接测试返回 HTTP %d", response.StatusCode)}
	}
	return map[string]any{"ok": true, "status": response.StatusCode, "error": nil}
}
