package admin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"chatgptapi/internal/logging"
)

func (s *Store) PushGenBoxImage(path string) (map[string]any, error) {
	effective, _, _, _ := s.settingsSnapshot()
	settings, _ := effective["genbox_push"].(map[string]any)
	if settings == nil || settings["enabled"] != true {
		return nil, fmt.Errorf("GenBox 尚未配置，请先在设置中启用")
	}
	base := strings.TrimRight(textValue(settings["base_url"]), "/")
	sourceID := textValue(settings["source_id"])
	pushKey := textValue(settings["push_key"])
	if base == "" || sourceID == "" || pushKey == "" {
		return nil, fmt.Errorf("GenBox 缺少 base_url、source_id 或 push_key")
	}
	asset, exists := s.imageAssetMetadata(path)
	if !exists || asset == nil {
		return nil, fmt.Errorf("图片不存在")
	}
	full, err := safeAssetPath(s.imagesDirectory(), path)
	if err != nil {
		return nil, err
	}
	imageFile, err := os.Open(full)
	if err != nil {
		return nil, err
	}
	defer imageFile.Close()
	fileInfo, err := imageFile.Stat()
	if err != nil {
		return nil, err
	}
	imageSize := fileInfo.Size()
	imageHash := sha256.New()
	if _, err := io.Copy(imageHash, imageFile); err != nil {
		return nil, err
	}
	digest := hex.EncodeToString(imageHash.Sum(nil))
	if _, err := imageFile.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	timeout := time.Duration(toInt(settings["timeout_secs"], 20)) * time.Second
	client := s.HTTPClientDefault(timeout, true)
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }
	headers := map[string]string{"X-GenBox-Source": sourceID, "X-GenBox-Key": pushKey}
	probeRequest, _ := http.NewRequest(http.MethodGet, base+"/api/sync/push/status", nil)
	for k, v := range headers {
		probeRequest.Header.Set(k, v)
	}
	probeResponse, err := client.Do(probeRequest)
	if err != nil {
		return nil, fmt.Errorf("GenBox 请求失败：%w", err)
	}
	defer probeResponse.Body.Close()
	if probeResponse.StatusCode < 200 || probeResponse.StatusCode >= 300 {
		return nil, fmt.Errorf("GenBox 返回 HTTP %d", probeResponse.StatusCode)
	}
	var probe map[string]any
	if err := json.NewDecoder(io.LimitReader(probeResponse.Body, 1<<20)).Decode(&probe); err != nil {
		return nil, fmt.Errorf("GenBox 探针响应无效")
	}
	if probe["ok"] != true || textValue(probe["contract_version"]) != "v1" || textValue(probe["source_id"]) != sourceID || int64(toInt(probe["max_image_bytes"], 0)) < imageSize {
		return nil, fmt.Errorf("GenBox 连接验证未通过或图片超过大小限制")
	}
	var prefix bytes.Buffer
	writer := multipart.NewWriter(&prefix)
	fields := map[string]string{"remote_path": path, "source_sha256": digest}
	for _, key := range []string{"prompt", "created_at", "date", "model"} {
		if value := textValue(asset[key]); value != "" {
			fields[key] = value
		}
	}
	for key, value := range fields {
		if err := writer.WriteField(key, value); err != nil {
			return nil, err
		}
	}
	if _, err := writer.CreateFormFile("image", textValue(asset["filename"])); err != nil {
		return nil, err
	}
	boundary := writer.Boundary()
	var suffix bytes.Buffer
	suffixWriter := multipart.NewWriter(&suffix)
	if err := suffixWriter.SetBoundary(boundary); err != nil {
		return nil, err
	}
	if err := suffixWriter.Close(); err != nil {
		return nil, err
	}
	body := io.MultiReader(bytes.NewReader(prefix.Bytes()), imageFile, bytes.NewReader(suffix.Bytes()))
	pushRequest, err := http.NewRequest(http.MethodPost, base+"/api/sync/push", body)
	if err != nil {
		return nil, err
	}
	pushRequest.ContentLength = int64(prefix.Len()) + imageSize + int64(suffix.Len())
	pushRequest.Header.Set("Content-Type", writer.FormDataContentType())
	for k, v := range headers {
		pushRequest.Header.Set(k, v)
	}
	pushResponse, err := client.Do(pushRequest)
	if err != nil {
		return nil, fmt.Errorf("GenBox 请求失败：%w", err)
	}
	defer pushResponse.Body.Close()
	if pushResponse.StatusCode < 200 || pushResponse.StatusCode >= 300 {
		return nil, fmt.Errorf("GenBox 未接受图片：HTTP %d", pushResponse.StatusCode)
	}
	var receipt map[string]any
	if err := json.NewDecoder(io.LimitReader(pushResponse.Body, 1<<20)).Decode(&receipt); err != nil {
		return nil, fmt.Errorf("GenBox 返回数据无效")
	}
	status := textValue(receipt["status"])
	if receipt["ok"] != true || textValue(receipt["contract_version"]) != "v1" || textValue(receipt["source_id"]) != sourceID || textValue(receipt["sha256"]) != digest || status != "imported" && status != "already-imported" && status != "duplicate-local" {
		return nil, fmt.Errorf("GenBox 返回数据无效")
	}
	state := map[string]any{"status": status, "label": map[string]string{"imported": "已导入", "already-imported": "已存在", "duplicate-local": "本地重复"}[status], "sha256": digest, "updated_at": time.Now().UTC().Format(time.RFC3339Nano)}
	asset["genbox_push"] = state
	encoded, err := json.Marshal(asset)
	if err != nil {
		return nil, err
	}
	result, err := s.db.Exec(`UPDATE image_assets SET metadata=? WHERE path=?`, string(encoded), path)
	if err != nil {
		return nil, err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if updated != 1 {
		return nil, fmt.Errorf("GenBox 推送状态更新影响行数异常：%d", updated)
	}
	return map[string]any{"path": path, "status": state["status"], "label": state["label"], "sha256": digest, "updated_at": state["updated_at"], "source_retained": true}, nil
}

// EnqueueGenBoxAutoPush 将自动推送放入有界队列，行为与 Python BoundedTaskRunner 对齐。
func (s *Store) EnqueueGenBoxAutoPush(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	s.genboxPushMu.Lock()
	if s.genboxPushClosed {
		s.genboxPushMu.Unlock()
		return false
	}
	if _, loaded := s.genboxPushPending.LoadOrStore(path, struct{}{}); loaded {
		s.genboxPushMu.Unlock()
		return true
	}
	if s.genboxPushQueue == nil {
		workers := positiveEnvInt("CHATGPT2API_GENBOX_PUSH_CONCURRENCY", 8)
		if workers > 64 {
			workers = 64
		}
		queueSize := positiveEnvInt("CHATGPT2API_GENBOX_PUSH_QUEUE_SIZE", 64)
		if queueSize > 1024 {
			queueSize = 1024
		}
		s.genboxPushQueue = make(chan string, queueSize)
		s.genboxPushStop = make(chan struct{})
		s.genboxPushWorkers.Add(workers)
		for index := 0; index < workers; index++ {
			go s.runGenBoxPushWorker(s.genboxPushQueue, s.genboxPushStop)
		}
	}
	select {
	case s.genboxPushQueue <- path:
		s.genboxPushMu.Unlock()
		return true
	default:
		s.genboxPushPending.Delete(path)
		s.genboxPushMu.Unlock()
		logging.Warningf("GenBox 自动推送队列已满，已跳过 path=%s", path)
		return false
	}
}

func (s *Store) runGenBoxPushWorker(queue <-chan string, stop <-chan struct{}) {
	defer s.genboxPushWorkers.Done()
	for path := range queue {
		select {
		case <-stop:
			return
		default:
		}
		func() {
			defer s.genboxPushPending.Delete(path)
			if asset, ok := s.imageAssetMetadata(path); ok {
				if state, ok := asset["genbox_push"].(map[string]any); ok {
					switch textValue(state["status"]) {
					case "imported", "already-imported", "duplicate-local":
						return
					}
				}
			}
			if _, err := s.PushGenBoxImage(path); err != nil {
				logging.Warningf("GenBox 自动推送失败 path=%s: %v", path, err)
			}
		}()
	}
}

func (s *Store) shutdownGenBoxPushWorkers() {
	s.genboxPushMu.Lock()
	if s.genboxPushClosed {
		s.genboxPushMu.Unlock()
		return
	}
	s.genboxPushClosed = true
	queue, stop := s.genboxPushQueue, s.genboxPushStop
	s.genboxPushQueue, s.genboxPushStop = nil, nil
	if stop != nil {
		close(stop)
	}
	if queue != nil {
		close(queue)
	}
	s.genboxPushMu.Unlock()
	if queue != nil {
		s.genboxPushWorkers.Wait()
	}
}

// autoPushGenBoxImage 在 Studio 生成图片后按设置异步推送到 GenBox。
func (h *Handler) autoPushGenBoxImage(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	effective, _, _, _ := h.store.settingsSnapshot()
	settings, _ := effective["genbox_push"].(map[string]any)
	if settings == nil || settings["enabled"] != true || settings["auto_push_after_studio"] != true {
		return
	}
	if textValue(settings["base_url"]) == "" || textValue(settings["source_id"]) == "" || textValue(settings["push_key"]) == "" {
		return
	}
	h.store.EnqueueGenBoxAutoPush(path)
}
