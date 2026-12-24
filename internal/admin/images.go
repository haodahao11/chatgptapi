package admin

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"chatgptapi/internal/logging"
)

func (s *Store) imagesDirectory() string { return filepath.Join(s.dataDirectory, "images") }

var (
	svgTagPattern     = regexp.MustCompile(`(?is)<svg\b[^>]*>`)
	svgWidthPattern   = regexp.MustCompile(`(?i)\bwidth\s*=\s*["']\s*([0-9]+(?:\.[0-9]+)?)`)
	svgHeightPattern  = regexp.MustCompile(`(?i)\bheight\s*=\s*["']\s*([0-9]+(?:\.[0-9]+)?)`)
	svgViewBoxPattern = regexp.MustCompile(`(?i)\bviewBox\s*=\s*["']\s*[0-9.-]+\s+[0-9.-]+\s+([0-9]+(?:\.[0-9]+)?)\s+([0-9]+(?:\.[0-9]+)?)`)
)

func looksLikeSVGData(data []byte) bool {
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	limit := min(len(trimmed), 1024)
	head := strings.ToLower(string(trimmed[:limit]))
	return strings.HasPrefix(head, "<svg") || (strings.HasPrefix(head, "<?xml") && strings.Contains(head, "<svg"))
}

func ImageExtensionFromBytes(data []byte) string {
	if looksLikeSVGData(data) {
		return "svg"
	}
	contentType := http.DetectContentType(data)
	switch {
	case strings.Contains(contentType, "jpeg"):
		return "jpeg"
	case strings.Contains(contentType, "webp"):
		return "webp"
	case strings.Contains(contentType, "gif"):
		return "gif"
	default:
		return "png"
	}
}

func safeAssetPath(root, relative string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(strings.TrimLeft(relative, "/")))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || filepath.IsAbs(cleaned) {
		return "", errors.New("图片路径无效")
	}
	full := filepath.Join(root, cleaned)
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("图片路径无效")
	}
	return full, nil
}

func imageDimensions(data []byte) (int, any) {
	if looksLikeSVGData(data) {
		limit := min(len(data), 8192)
		text := string(data[:limit])
		tag := svgTagPattern.FindString(text)
		if tag != "" {
			widthMatch := svgWidthPattern.FindStringSubmatch(tag)
			heightMatch := svgHeightPattern.FindStringSubmatch(tag)
			if len(widthMatch) > 1 && len(heightMatch) > 1 {
				width, errW := strconv.ParseFloat(widthMatch[1], 64)
				height, errH := strconv.ParseFloat(heightMatch[1], 64)
				if errW == nil && errH == nil && width > 0 && height > 0 {
					return int(width), int(height)
				}
			}
			if viewBox := svgViewBoxPattern.FindStringSubmatch(tag); len(viewBox) > 2 {
				width, errW := strconv.ParseFloat(viewBox[1], 64)
				height, errH := strconv.ParseFloat(viewBox[2], 64)
				if errW == nil && errH == nil && width > 0 && height > 0 {
					return int(width), int(height)
				}
			}
		}
		return 0, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, nil
	}
	return cfg.Width, cfg.Height
}

func (s *Store) saveImageAsset(data []byte, extension string, metadata map[string]any) (map[string]any, error) {
	if len(data) == 0 {
		return nil, errors.New("图片内容为空")
	}
	extension = strings.ToLower(strings.TrimPrefix(extension, "."))
	switch extension {
	case "png", "jpg", "jpeg", "gif", "webp", "svg":
	default:
		extension = "png"
	}
	now := time.Now().UTC()
	effective, _, _, _ := s.settingsSnapshot()
	storage, _ := effective["image_storage"].(map[string]any)
	storageMode := "local"
	if storage != nil && storage["enabled"] == true {
		storageMode = strings.ToLower(strings.TrimSpace(textValue(storage["mode"])))
		if storageMode == "" {
			storageMode = "local"
		}
	}
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	relative := fmt.Sprintf("%s/%s.%s", now.Format("2006/01/02"), hex.EncodeToString(random), extension)
	full, err := safeAssetPath(s.imagesDirectory(), relative)
	if err != nil {
		return nil, err
	}
	// CFBed 模式按 Python 项目行为只保存远端资产；其他模式保留本地文件。
	// 先上传再写索引，避免索引显示成功但远端没有文件。
	remoteURL := ""
	if storageMode == "cfbed" {
		remoteURL, err = s.uploadCFBedWithFailover(storage, relative, data)
		if err != nil {
			return nil, err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			return nil, err
		}
		temporary, err := os.CreateTemp(filepath.Dir(full), ".image-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(temporary.Name())
		if _, err := temporary.Write(data); err != nil {
			temporary.Close()
			return nil, err
		}
		if err := temporary.Sync(); err != nil {
			temporary.Close()
			return nil, err
		}
		if err := temporary.Close(); err != nil {
			return nil, err
		}
		if err := os.Rename(temporary.Name(), full); err != nil {
			return nil, err
		}
	}
	width, height := imageDimensions(data)
	meta := cloneMap(metadata)
	meta["path"] = relative
	meta["filename"] = filepath.Base(relative)
	meta["created_at"] = now.Format(time.RFC3339Nano)
	meta["size_bytes"] = len(data)
	if storageMode == "cfbed" {
		meta["cfbed_url"] = remoteURL
		meta["storage"] = "cfbed"
		meta["local"] = false
	}
	if width > 0 {
		meta["width"] = width
		meta["height"] = height
	}
	if _, ok := meta["tags"]; !ok {
		meta["tags"] = []string{}
	}
	encoded, _ := json.Marshal(meta)
	if _, err := s.db.Exec(`INSERT INTO image_assets(path,created_at,metadata) VALUES(?,?,?)`, relative, now.Format(time.RFC3339Nano), string(encoded)); err != nil {
		os.Remove(full)
		return nil, err
	}
	if storageMode != "cfbed" {
		meta, err = s.autoUploadImageAsset(relative, data, extension, meta)
		if err != nil {
			return meta, err
		}
	}
	return meta, nil
}

func (s *Store) listImageAssets() ([]map[string]any, error) {
	rows, err := s.db.Query(`SELECT metadata FROM image_assets ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []map[string]any{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var meta map[string]any
		if json.Unmarshal([]byte(raw), &meta) != nil {
			continue
		}
		path := textValue(meta["path"])
		full, err := safeAssetPath(s.imagesDirectory(), path)
		if err != nil {
			continue
		}
		stat, err := os.Stat(full)
		if err != nil && textValue(meta["cfbed_url"]) == "" {
			continue
		}
		if err == nil {
			meta["size_bytes"] = stat.Size()
		}
		if _, ok := meta["tags"]; !ok {
			meta["tags"] = []string{}
		}
		result = append(result, meta)
	}
	return result, rows.Err()
}

func (s *Store) imageAssetMetadata(relative string) (map[string]any, bool) {
	var raw string
	if err := s.db.QueryRow(`SELECT metadata FROM image_assets WHERE path=?`, relative).Scan(&raw); err != nil {
		return nil, false
	}
	var meta map[string]any
	if json.Unmarshal([]byte(raw), &meta) != nil {
		return nil, false
	}
	return meta, true
}

func (s *Store) serveRemoteImage(w http.ResponseWriter, r *http.Request, remoteURL string) bool {
	data, contentType, ok := s.loadRemoteImage(remoteURL)
	if !ok {
		return false
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(data)
	return true
}

func (s *Store) loadRemoteImage(remoteURL string) ([]byte, string, bool) {
	current := strings.TrimSpace(remoteURL)
	for redirect := 0; redirect < 4; redirect++ {
		parsed, err := url.Parse(current)
		if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, "", false
		}
		if err := validatePublicHost(parsed.Hostname()); err != nil {
			return nil, "", false
		}
		client := s.cfbedHTTPClient(60 * time.Second)
		response, err := client.Get(parsed.String())
		if err != nil {
			return nil, "", false
		}
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			location := strings.TrimSpace(response.Header.Get("Location"))
			_ = response.Body.Close()
			if location == "" || redirect == 3 {
				return nil, "", false
			}
			target, resolveErr := url.Parse(location)
			if resolveErr != nil {
				return nil, "", false
			}
			target = parsed.ResolveReference(target)
			if target.Hostname() == "" || target.User != nil || target.Fragment != "" || (target.Scheme != "http" && target.Scheme != "https") {
				return nil, "", false
			}
			if parsed.Scheme == "https" && target.Scheme != "https" {
				return nil, "", false
			}
			if validatePublicHost(target.Hostname()) != nil {
				return nil, "", false
			}
			current = target.String()
			continue
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return nil, "", false
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, maxCFBedFileBytes+1))
		if err != nil || len(data) == 0 || len(data) > maxCFBedFileBytes {
			return nil, "", false
		}
		contentType := response.Header.Get("Content-Type")
		if contentType == "" {
			contentType = http.DetectContentType(data)
		}
		return data, contentType, true
	}
	return nil, "", false
}
func (s *Store) loadImageAssetBytes(relative string) ([]byte, string, error) {
	full, err := safeAssetPath(s.imagesDirectory(), relative)
	if err != nil {
		return nil, "", err
	}
	if data, readErr := os.ReadFile(full); readErr == nil {
		return data, imageContentType(filepath.Ext(relative)), nil
	}
	meta, ok := s.imageAssetMetadata(relative)
	if !ok {
		return nil, "", os.ErrNotExist
	}
	data, contentType, ok := s.loadRemoteImage(textValue(meta["cfbed_url"]))
	if !ok {
		return nil, "", errors.New("图片远端读取失败")
	}
	return data, contentType, nil
}

func (s *Store) storageTargetInUse(id string) (bool, error) {
	var inUse int
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM image_assets WHERE json_valid(metadata)=1 AND json_extract(metadata,'$.r2_storage_id')=?) OR EXISTS(SELECT 1 FROM image_assets AS asset, json_each(CASE WHEN json_valid(asset.metadata)=1 THEN json_extract(asset.metadata,'$.r2_uploaded') ELSE '{}' END) AS uploaded WHERE uploaded.key=? AND uploaded.value=1)`, id, id).Scan(&inUse)
	return inUse != 0, err
}

func (s *Store) deleteImageAsset(relative string) error {
	full, err := safeAssetPath(s.imagesDirectory(), relative)
	if err != nil {
		return err
	}
	meta, _ := s.imageAssetMetadata(relative)
	// Python 项目删除资产时会同步清理 WebDAV/R2 副本；CF 图床没有
	// 管理删除接口，保持“仅删除本地记录”的原有语义。
	s.deleteRemoteImageCopies(relative, meta)
	if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM image_assets WHERE path=?`, relative)
	return err
}

func (s *Store) deleteRemoteImageCopies(relative string, meta map[string]any) {
	if len(meta) == 0 {
		return
	}
	effective, _, _, _ := s.settingsSnapshot()
	storage, _ := effective["image_storage"].(map[string]any)
	if storage == nil {
		storage = map[string]any{}
	}
	if remote := strings.TrimSpace(textValue(meta["webdav_url"])); remote != "" {
		response, err := s.webdavRequest(http.MethodDelete, remote, textValue(storage["webdav_username"]), textValue(storage["webdav_password"]), nil, "")
		if err != nil {
			logging.Warningf("WebDAV 图片删除失败 path=%s: %v", relative, err)
		} else {
			response.Body.Close()
			if response.StatusCode >= 300 && response.StatusCode != http.StatusNotFound {
				logging.Warningf("WebDAV 图片删除失败 path=%s: HTTP %d", relative, response.StatusCode)
			}
		}
	}
	uploaded, _ := meta["r2_uploaded"].(map[string]any)
	if len(uploaded) == 0 {
		return
	}
	targets, err := s.listStorageTargets()
	if err != nil {
		logging.Warningf("R2 图片删除读取存储目标失败 path=%s: %v", relative, err)
		return
	}
	for _, target := range targets {
		id := textValue(target["id"])
		if uploaded[id] != true {
			continue
		}
		prefix := strings.Trim(strings.TrimSpace(textValue(target["prefix"])), " /")
		objectKey := relative
		if prefix != "" {
			objectKey = prefix + "/" + relative
		}
		request, signErr := signR2Request(target, http.MethodDelete, objectKey, nil)
		if signErr != nil {
			logging.Warningf("R2 图片删除签名失败 path=%s target=%s: %v", relative, id, signErr)
			continue
		}
		client := s.HTTPClientDefault(time.Duration(toInt(target["upload_timeout_secs"], 60))*time.Second, true)
		response, requestErr := client.Do(request)
		if requestErr != nil {
			logging.Warningf("R2 图片删除失败 path=%s target=%s: %v", relative, id, requestErr)
			continue
		}
		response.Body.Close()
		if response.StatusCode >= 300 && response.StatusCode != http.StatusNotFound {
			logging.Warningf("R2 图片删除失败 path=%s target=%s: HTTP %d", relative, id, response.StatusCode)
		}
	}
}

func galleryRow(meta map[string]any, retentionHours int) map[string]any {
	path := textValue(meta["path"])
	created := textValue(meta["created_at"])
	createdTime, _ := time.Parse(time.RFC3339Nano, created)
	expires := createdTime.Add(time.Duration(retentionHours) * time.Hour)
	remaining := int(time.Until(expires).Seconds())
	if remaining < 0 {
		remaining = 0
	}
	tags := stringSlice(meta["tags"])
	width := meta["width"]
	height := meta["height"]
	storage := "local"
	webdav := textValue(meta["webdav_url"]) != ""
	cfbedURL := textValue(meta["cfbed_url"])
	if cfbedURL != "" {
		storage = "cfbed"
	} else if webdav {
		storage = "both"
	}
	local := storage != "cfbed"
	assetURL := "/images/" + path
	if cfbedURL != "" {
		assetURL = cfbedURL
	}
	return map[string]any{"id": path, "path": path, "filename": textValue(meta["filename"]), "url": assetURL, "thumbnail_url": assetURL, "size_bytes": toInt(meta["size_bytes"], 0), "created_at": created, "date": createdTime.Format("2006-01-02"), "media_type": "image", "expired": time.Now().After(expires), "expires_at": expires.Format(time.RFC3339Nano), "expires_in_seconds": remaining, "tags": tags, "storage": storage, "local": local, "webdav": webdav, "available": true, "width": width, "height": height, "genbox_push": meta["genbox_push"]}
}

func (h *Handler) serveGallery(w http.ResponseWriter, r *http.Request) {
	switch {
	case (strings.HasPrefix(r.URL.Path, "/images/") || strings.HasPrefix(r.URL.Path, "/image-thumbnails/")) && r.Method == http.MethodGet:
		// 图片资源会被 <img> / Markdown 直接请求，浏览器不会自动附带
		// Authorization 请求头。资源路径已经经过 safeAssetPath 校验，
		// 因此本地生成图片按 Python 项目行为提供只读公开资源；图库和下载 API
		// 仍然保持管理鉴权。
		prefix := "/images/"
		if strings.HasPrefix(r.URL.Path, "/image-thumbnails/") {
			prefix = "/image-thumbnails/"
		}
		relative := strings.TrimPrefix(r.URL.Path, prefix)
		full, err := safeAssetPath(h.store.imagesDirectory(), relative)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if _, err := os.Stat(full); err != nil {
			if meta, ok := h.store.imageAssetMetadata(relative); ok && h.store.serveRemoteImage(w, r, textValue(meta["cfbed_url"])) {
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "图片不存在"})
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		if strings.EqualFold(filepath.Ext(full), ".svg") {
			w.Header().Set("Content-Type", "image/svg+xml")
		}
		http.ServeFile(w, r, full)
		return
	}
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/images/download/") && r.Method == http.MethodGet:
		relative := strings.TrimPrefix(r.URL.Path, "/api/images/download/")
		data, contentType, err := h.store.loadImageAssetBytes(relative)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "图片不存在"})
			return
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filepath.Base(relative)))
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(data)
		return
	case r.URL.Path == "/api/images" && r.Method == http.MethodGet:
		effective, _, _, _ := h.store.settingsSnapshot()
		retention := toInt(effective["image_retention_hours"], 24)
		if retention < 1 {
			retention = 1
		}
		assets, err := h.store.listImageAssets()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		q := r.URL.Query()
		tag := q.Get("tag")
		search := strings.ToLower(strings.TrimSpace(q.Get("search")))
		startDate, endDate := q.Get("start_date"), q.Get("end_date")
		tagSet := map[string]bool{}
		allTags := []string{}
		for _, meta := range assets {
			for _, t := range stringSlice(meta["tags"]) {
				if !tagSet[t] {
					tagSet[t] = true
					allTags = append(allTags, t)
				}
			}
		}
		sort.Strings(allTags)
		filtered := make([]map[string]any, 0, len(assets))
		totalSize := int64(0)
		for _, meta := range assets {
			row := galleryRow(meta, retention)
			if tag != "" && tag != "all" {
				matched := false
				for _, t := range stringSlice(meta["tags"]) {
					if t == tag {
						matched = true
					}
				}
				if !matched {
					continue
				}
			}
			if search != "" && !strings.Contains(strings.ToLower(textValue(row["filename"])+" "+textValue(meta["prompt"])), search) {
				continue
			}
			date := textValue(row["date"])
			if startDate != "" && date < startDate || endDate != "" && date > endDate {
				continue
			}
			totalSize += int64(toInt(row["size_bytes"], 0))
			filtered = append(filtered, row)
		}
		page, _ := strconv.Atoi(q.Get("page"))
		if page < 1 {
			page = 1
		}
		pageSize, _ := strconv.Atoi(q.Get("page_size"))
		if pageSize < 1 || pageSize > 500 {
			pageSize = 24
		}
		total := len(filtered)
		pageCount := max(1, (total+pageSize-1)/pageSize)
		if page > pageCount {
			page = pageCount
		}
		start := (page - 1) * pageSize
		end := min(start+pageSize, total)
		items := filtered[start:end]
		writeJSON(w, http.StatusOK, map[string]any{"schema_version": 1, "generated_at": time.Now().UTC().Format(time.RFC3339Nano), "items": items, "total": total, "total_size_bytes": totalSize, "retention_hours": retention, "capabilities": map[string]any{"genbox_push": effective["genbox_push"].(map[string]any)["enabled"] == true}, "facets": map[string]any{"media_types": map[string]int{"all": total, "image": total}, "tags": allTags}, "media_type": "all", "page": page, "page_size": pageSize, "page_count": pageCount, "has_more": end < total})
		return
	case r.URL.Path == "/api/images/tags" && r.Method == http.MethodPost:
		var input struct {
			Path string   `json:"path"`
			Tags []string `json:"tags"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		if strings.TrimSpace(input.Path) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "图片路径不能为空"})
			return
		}
		assets, err := h.store.listImageAssets()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		found := false
		tags := []string{}
		seen := map[string]bool{}
		for _, tag := range input.Tags {
			tag = strings.TrimSpace(tag)
			if tag != "" && !seen[tag] {
				seen[tag] = true
				tags = append(tags, tag)
			}
		}
		for _, meta := range assets {
			if meta["path"] == input.Path {
				found = true
				meta["tags"] = tags
				encoded, _ := json.Marshal(meta)
				_, err = h.store.db.Exec(`UPDATE image_assets SET metadata=? WHERE path=?`, string(encoded), input.Path)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				break
			}
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "图片不存在"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tags": tags})
		return
	case r.URL.Path == "/api/images/delete" && r.Method == http.MethodPost:
		var input struct {
			Paths []string `json:"paths"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		removed := 0
		for _, path := range input.Paths {
			if h.store.deleteImageAsset(path) == nil {
				removed++
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
		return
	case r.URL.Path == "/api/images/download" && r.Method == http.MethodPost:
		var input struct {
			Paths []string `json:"paths"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="chatgpt2api-images.zip"`)
		archive := zip.NewWriter(w)
		for _, relative := range input.Paths {
			data, _, err := h.store.loadImageAssetBytes(relative)
			if err != nil {
				continue
			}
			entryName := filepath.ToSlash(filepath.Clean(filepath.FromSlash(relative)))
			entry, createErr := archive.Create(entryName)
			if createErr == nil {
				_, _ = entry.Write(data)
			}
		}
		_ = archive.Close()
		return
	case r.URL.Path == "/api/images/retention-cleanup" && r.Method == http.MethodPost:
		effective, _, _, _ := h.store.settingsSnapshot()
		hours := toInt(effective["image_retention_hours"], 24)
		removed, size, err := h.store.cleanupExpiredImages(hours)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"removed": removed, "removed_size_bytes": size, "retention_hours": hours, "message": fmt.Sprintf("已清理 %d 张过期图片", removed)})
		return
	case r.URL.Path == "/api/images/storage" && r.Method == http.MethodGet:
		stats, err := h.store.imageStorageStats()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, stats)
		return
	case r.URL.Path == "/api/images/storage/compress" && r.Method == http.MethodPost:
		compressed, saved, err := h.store.compressImages()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"compressed": compressed, "saved_bytes": saved, "saved_mb": saved / (1024 * 1024), "message": fmt.Sprintf("已压缩 %d 张图片，节省 %d 字节", compressed, saved)})
		return
	case r.URL.Path == "/api/images/storage/cleanup-to-target" && r.Method == http.MethodPost:
		target, _ := strconv.ParseInt(r.URL.Query().Get("target_free_mb"), 10, 64)
		dry := r.URL.Query().Get("dry_run") == "true"
		result, err := h.store.cleanupImagesToTarget(target, dry)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	case r.URL.Path == "/api/images/genbox-push" && r.Method == http.MethodPost:
		var input struct {
			Path string `json:"path"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		result, err := h.store.PushGenBoxImage(input.Path)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
	}
}

func (s *Store) cleanupExpiredImages(hours int) (int, int64, error) {
	assets, err := s.listImageAssets()
	if err != nil {
		return 0, 0, err
	}
	cut := time.Now().UTC().Add(-time.Duration(hours) * time.Hour)
	removed := 0
	var size int64
	for _, meta := range assets {
		created, _ := time.Parse(time.RFC3339Nano, textValue(meta["created_at"]))
		if created.Before(cut) {
			size += int64(toInt(meta["size_bytes"], 0))
			if err := s.deleteImageAsset(textValue(meta["path"])); err != nil {
				return removed, size, err
			}
			removed++
		}
	}
	return removed, size, nil
}

func (s *Store) imageStorageStats() (map[string]any, error) {
	assets, err := s.listImageAssets()
	if err != nil {
		return nil, err
	}
	var imageBytes int64
	for _, meta := range assets {
		imageBytes += int64(toInt(meta["size_bytes"], 0))
	}
	total, free, err := diskSpaceBytes(s.dataDirectory)
	if err != nil {
		return nil, fmt.Errorf("读取磁盘容量失败：%w", err)
	}
	return map[string]any{"disk_total_mb": total / (1024 * 1024), "disk_used_mb": (total - free) / (1024 * 1024), "disk_free_mb": free / (1024 * 1024), "image_count": len(assets), "image_size_mb": imageBytes / (1024 * 1024), "image_size_bytes": imageBytes}, nil
}
func (s *Store) cleanupImagesToTarget(targetFreeMB int64, dryRun bool) (map[string]any, error) {
	const mebibyte = int64(1024 * 1024)
	if targetFreeMB < 1 || targetFreeMB > (1<<63-1)/mebibyte {
		return nil, errors.New("目标剩余空间无效")
	}
	_, freeBytes, err := diskSpaceBytes(s.dataDirectory)
	if err != nil {
		// 无法确认真实空间时禁止清理，不能把读取失败当作磁盘已满。
		return nil, fmt.Errorf("读取磁盘剩余空间失败：%w", err)
	}
	assets, err := s.listImageAssets()
	if err != nil {
		return nil, err
	}
	removed := 0
	var freed int64
	for i := len(assets) - 1; i >= 0 && freeBytes+freed < targetFreeMB*mebibyte; i-- {
		size := int64(toInt(assets[i]["size_bytes"], 0))
		if !dryRun {
			if err := s.deleteImageAsset(textValue(assets[i]["path"])); err != nil {
				return nil, err
			}
		}
		freed += max(int64(0), size)
		removed++
	}
	return map[string]any{"removed": removed, "freed_mb": freed / mebibyte, "target_free_mb": targetFreeMB, "current_free_mb": (freeBytes + freed) / mebibyte, "done": freeBytes+freed >= targetFreeMB*mebibyte, "dry_run": dryRun, "message": fmt.Sprintf("清理 %d 张图片，释放 %d MB", removed, freed/mebibyte)}, nil
}

func (s *Store) listStorageTargets() ([]map[string]any, error) {
	// 兼容旧版仅存在 system_settings 中的单目标配置；已经有目标时不重复写入。
	var legacyCount int
	if err := s.db.QueryRow(`SELECT COUNT(1) FROM image_storage_targets WHERE id='legacy-default'`).Scan(&legacyCount); err == nil && legacyCount == 0 {
		effective, _, _, _ := s.settingsSnapshot()
		storage, _ := effective["image_storage"].(map[string]any)
		legacy := map[string]any{"account_id": storage["r2_account_id"], "bucket": storage["r2_bucket"], "access_key_id": storage["r2_access_key_id"], "secret_access_key": storage["r2_secret_access_key"], "prefix": storage["r2_prefix"], "public_base_url": storage["public_base_url"]}
		if textValue(legacy["account_id"]) != "" && textValue(legacy["bucket"]) != "" && textValue(legacy["access_key_id"]) != "" && textValue(legacy["secret_access_key"]) != "" {
			prefix := textValue(legacy["prefix"])
			if prefix == "" {
				prefix = "images"
			}
			if _, err := s.db.Exec(`INSERT OR IGNORE INTO image_storage_targets(id,name,enabled,account_id,bucket,access_key_id,secret_access_key,prefix,public_base_url,signed_url_expiry_minutes,upload_timeout_secs,updated_at) VALUES('legacy-default','旧版默认 R2',1,?,?,?,?,?,?,60,60,?)`, legacy["account_id"], legacy["bucket"], legacy["access_key_id"], legacy["secret_access_key"], prefix, legacy["public_base_url"], time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				return nil, err
			}
		}
	}
	rows, err := s.db.Query(`SELECT id,name,enabled,account_id,bucket,access_key_id,secret_access_key,prefix,public_base_url,signed_url_expiry_minutes,upload_timeout_secs FROM image_storage_targets ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []map[string]any{}
	for rows.Next() {
		var id, name, account, bucket, access, secret, prefix, public string
		var enabled, expiry, timeout int
		if err := rows.Scan(&id, &name, &enabled, &account, &bucket, &access, &secret, &prefix, &public, &expiry, &timeout); err != nil {
			return nil, err
		}
		result = append(result, map[string]any{"id": id, "name": name, "enabled": enabled != 0, "account_id": account, "bucket": bucket, "access_key_id": access, "secret_access_key": secret, "prefix": prefix, "public_base_url": public, "signed_url_expiry_minutes": expiry, "upload_timeout_secs": timeout})
	}
	return result, rows.Err()
}

type storageTargetUsage struct {
	bytes  int64
	assets int64
}

func (s *Store) storageTargetUsage() (map[string]storageTargetUsage, error) {
	rows, err := s.db.Query(`SELECT target_id,size_bytes FROM (SELECT path, COALESCE(json_extract(metadata,'$.r2_storage_id'),'') AS target_id, COALESCE(json_extract(metadata,'$.size_bytes'),0) AS size_bytes FROM image_assets WHERE json_valid(metadata)=1 UNION SELECT asset.path, uploaded.key AS target_id, COALESCE(json_extract(asset.metadata,'$.size_bytes'),0) AS size_bytes FROM image_assets AS asset, json_each(CASE WHEN json_valid(asset.metadata)=1 THEN json_extract(asset.metadata,'$.r2_uploaded') ELSE '{}' END) AS uploaded WHERE uploaded.value=1)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	usage := map[string]storageTargetUsage{}
	for rows.Next() {
		var id string
		var size int64
		if err := rows.Scan(&id, &size); err != nil {
			return nil, err
		}
		if id == "" {
			continue
		}
		current := usage[id]
		current.bytes += max(int64(0), size)
		current.assets++
		usage[id] = current
	}
	return usage, rows.Err()
}

func storageTargetView(target map[string]any, usage storageTargetUsage) map[string]any {
	secret := textValue(target["secret_access_key"])
	id := textValue(target["id"])
	return map[string]any{"id": target["id"], "name": target["name"], "enabled": target["enabled"], "account_id": target["account_id"], "bucket": target["bucket"], "access_key_id": target["access_key_id"], "prefix": target["prefix"], "public_base_url": target["public_base_url"], "signed_url_expiry_minutes": target["signed_url_expiry_minutes"], "upload_timeout_secs": target["upload_timeout_secs"], "used_bytes": usage.bytes, "object_count": usage.assets, "reserved_bytes": 0, "capacity_checked_at": nil, "capacity_error": "", "health_status": "unknown", "has_secret_access_key": secret != "", "asset_count": usage.assets, "legacy": id == "legacy-default", "can_delete": id != "legacy-default" && usage.assets == 0}
}

func normalizeStorageTarget(id string, input, current map[string]any) (map[string]any, error) {
	target := cloneMap(current)
	target["id"] = id
	for _, key := range []string{"name", "account_id", "bucket", "access_key_id", "secret_access_key", "prefix"} {
		if value := strings.TrimSpace(textValue(input[key])); value != "" {
			target[key] = value
		}
	}
	if textValue(target["name"]) == "" {
		target["name"] = "R2 图片存储"
	}
	for _, key := range []string{"account_id", "bucket", "access_key_id", "secret_access_key"} {
		if textValue(target[key]) == "" {
			return nil, errors.New("R2 目标必须填写 Account ID、Access Key ID、Secret Access Key 和 Bucket")
		}
	}
	if value, exists := input["enabled"]; exists {
		enabled, ok := value.(bool)
		if !ok {
			return nil, errors.New("R2 启用状态必须是布尔值")
		}
		target["enabled"] = enabled
	} else if _, exists := target["enabled"]; !exists {
		target["enabled"] = true
	}
	prefix := strings.Trim(strings.ReplaceAll(textValue(target["prefix"]), `\`, "/"), "/")
	if prefix == "" {
		prefix = "images"
	}
	for _, part := range strings.Split(prefix, "/") {
		if part == "." || part == ".." {
			return nil, errors.New("R2 对象前缀无效")
		}
	}
	target["prefix"] = prefix
	public := strings.TrimSpace(textValue(target["public_base_url"]))
	if value, exists := input["public_base_url"]; exists {
		public = strings.TrimSpace(textValue(value))
	}
	if public != "" {
		parsed, err := url.Parse(public)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
			return nil, errors.New("R2 公开访问前缀必须是无凭据、查询参数和片段的 HTTP(S) 地址")
		}
	}
	target["public_base_url"] = strings.TrimRight(public, "/")
	for key, maximum := range map[string]int{"signed_url_expiry_minutes": 7 * 24 * 60, "upload_timeout_secs": 300} {
		value := toInt(target[key], 60)
		if raw, exists := input[key]; exists {
			value = toInt(raw, 60)
		}
		target[key] = min(maximum, max(1, value))
	}
	return target, nil
}

func (h *Handler) serveImageStorageTargets(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	if r.URL.Path == "/api/image-storage/r2/targets" && r.Method == http.MethodGet {
		targets, err := h.store.listStorageTargets()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		usage, err := h.store.storageTargetUsage()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		views := make([]map[string]any, 0, len(targets))
		for _, t := range targets {
			views = append(views, storageTargetView(t, usage[textValue(t["id"])]))
		}
		writeJSON(w, http.StatusOK, map[string]any{"targets": views})
		return
	}
	if r.URL.Path == "/api/image-storage/test" && r.Method == http.MethodPost {
		effective, _, _, _ := h.store.settingsSnapshot()
		storage, _ := effective["image_storage"].(map[string]any)
		writeJSON(w, http.StatusOK, map[string]any{"result": h.testWebDAV(storage)})
		return
	}
	if r.URL.Path == "/api/image-storage/cfbed/test" && r.Method == http.MethodPost {
		var input struct {
			APIURL string `json:"api_url"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"result": h.testCFBedURL(input.APIURL)})
		return
	}
	if r.URL.Path == "/api/image-storage/sync" && r.Method == http.MethodPost {
		effective, _, _, _ := h.store.settingsSnapshot()
		storage, _ := effective["image_storage"].(map[string]any)
		mode := "local"
		if storage != nil {
			mode = textValue(storage["mode"])
		}
		uploaded, skipped, failed := 0, 0, 0
		if mode == "r2" {
			uploaded, skipped, failed = h.syncR2Targets()
		} else if mode == "webdav" || mode == "both" {
			uploaded, skipped, failed = h.syncWebDAV(storage)
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "WebDAV 图片存储未启用"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"result": map[string]any{"uploaded": uploaded, "skipped": skipped, "failed": failed}})
		return
	}
	id := ""
	if strings.HasPrefix(r.URL.Path, "/api/image-storage/r2/targets/") {
		id = strings.TrimPrefix(r.URL.Path, "/api/image-storage/r2/targets/")
	}
	if r.URL.Path == "/api/image-storage/r2/targets" && r.Method == http.MethodPost || id != "" && r.Method == http.MethodPatch {
		if id == "" {
			id = newID("r2_")
		}
		var input map[string]any
		if !decodeJSON(w, r, &input) {
			return
		}
		existing := map[string]any{}
		targets, err := h.store.listStorageTargets()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		for _, t := range targets {
			if t["id"] == id {
				existing = t
			}
		}
		if r.Method == http.MethodPatch && len(existing) == 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "R2 图片存储目标不存在"})
			return
		}
		normalized, err := normalizeStorageTarget(id, input, existing)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if len(existing) > 0 {
			inUse, err := h.store.storageTargetInUse(id)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			if inUse {
				for _, key := range []string{"account_id", "bucket", "prefix", "public_base_url"} {
					if textValue(normalized[key]) != textValue(existing[key]) {
						writeJSON(w, http.StatusConflict, map[string]string{"error": "该 R2 目标仍保存有图片，不能更改 Account ID、Bucket、对象前缀或公开访问地址"})
						return
					}
				}
			}
		}
		existing = normalized
		_, err = h.store.db.Exec(`INSERT INTO image_storage_targets(id,name,enabled,account_id,bucket,access_key_id,secret_access_key,prefix,public_base_url,signed_url_expiry_minutes,upload_timeout_secs,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,enabled=excluded.enabled,account_id=excluded.account_id,bucket=excluded.bucket,access_key_id=excluded.access_key_id,secret_access_key=excluded.secret_access_key,prefix=excluded.prefix,public_base_url=excluded.public_base_url,signed_url_expiry_minutes=excluded.signed_url_expiry_minutes,upload_timeout_secs=excluded.upload_timeout_secs,updated_at=excluded.updated_at`, id, existing["name"], existing["enabled"], existing["account_id"], existing["bucket"], existing["access_key_id"], existing["secret_access_key"], existing["prefix"], existing["public_base_url"], existing["signed_url_expiry_minutes"], existing["upload_timeout_secs"], time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			writeStoreError(w, err)
			return
		}
		usage, err := h.store.storageTargetUsage()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		status := http.StatusOK
		if r.URL.Path == "/api/image-storage/r2/targets" && r.Method == http.MethodPost {
			status = http.StatusCreated
		}
		writeJSON(w, status, map[string]any{"target": storageTargetView(existing, usage[id])})
		return
	}
	if id != "" && r.Method == http.MethodDelete {
		if id == "legacy-default" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "旧版默认 R2 目标不能删除"})
			return
		}
		inUse, err := h.store.storageTargetInUse(id)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if inUse {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "该 R2 目标仍保存有图片，不能删除"})
			return
		}
		result, err := h.store.db.Exec(`DELETE FROM image_storage_targets WHERE id=?`, id)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		n, _ := result.RowsAffected()
		if n == 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "R2 图片存储目标不存在"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
		return
	}
	if id != "" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/test") {
		targetID := strings.TrimSuffix(id, "/test")
		targets, _ := h.store.listStorageTargets()
		for _, target := range targets {
			if target["id"] == targetID {
				writeJSON(w, http.StatusOK, map[string]any{"result": h.testR2Target(target)})
				return
			}
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "R2 目标不存在"})
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
}

var _ = sha256.Sum256
var _ io.Reader

func (s *Store) compressImages() (int, int64, error) {
	assets, err := s.listImageAssets()
	if err != nil {
		return 0, 0, err
	}
	compressed := 0
	var saved int64
	for _, meta := range assets {
		path := textValue(meta["path"])
		full, err := safeAssetPath(s.imagesDirectory(), path)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		img, format, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			continue
		}
		var output bytes.Buffer
		switch format {
		case "jpeg":
			if err := jpeg.Encode(&output, img, &jpeg.Options{Quality: 85}); err != nil {
				continue
			}
		case "png":
			encoder := png.Encoder{CompressionLevel: png.BestCompression}
			if err := encoder.Encode(&output, img); err != nil {
				continue
			}
		default:
			continue
		}
		if output.Len() > 0 && output.Len() < len(data) {
			if err := os.WriteFile(full, output.Bytes(), 0600); err != nil {
				return compressed, saved, err
			}
			saved += int64(len(data) - output.Len())
			compressed++
		}
	}
	return compressed, saved, nil
}
