package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"chatgptapi/internal/logging"
)

func imageContentType(extension string) string {
	switch strings.ToLower(strings.TrimPrefix(extension, ".")) {
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "svg":
		return "image/svg+xml"
	default:
		return "application/octet-stream"
	}
}

// autoUploadImageAsset 在保存图片后按 image_storage 设置自动上传远程存储。
func (s *Store) autoUploadImageAsset(relative string, data []byte, extension string, meta map[string]any) (map[string]any, error) {
	effective, _, _, _ := s.settingsSnapshot()
	storage, _ := effective["image_storage"].(map[string]any)
	if storage == nil || storage["enabled"] != true {
		return meta, nil
	}
	mode := strings.ToLower(strings.TrimSpace(textValue(storage["mode"])))
	if mode == "" {
		mode = "local"
	}
	contentType := imageContentType(extension)
	updated := false
	switch mode {
	case "webdav", "both":
		if strings.TrimSpace(textValue(storage["webdav_url"])) != "" {
			if target, err := s.putWebDAV(storage, relative, data, contentType); err == nil && target != "" {
				meta["webdav_url"] = target
				delete(meta, "remote_upload_error")
				updated = true
			} else {
				if err == nil {
					err = fmt.Errorf("WebDAV 未返回远端地址")
				}
				meta["remote_upload_error"] = err.Error()
				updated = true
				logging.Warningf("图片远端上传失败 path=%s mode=%s: %v", relative, mode, err)
			}
		}
	case "cfbed":
		if base, password, err := cfbedEndpoint(storage); err == nil {
			if remote, uploadErr := s.uploadCFBed(base, password, relative, data); uploadErr == nil && remote != "" {
				meta["cfbed_url"] = remote
				delete(meta, "remote_upload_error")
				updated = true
			} else {
				if uploadErr == nil {
					uploadErr = fmt.Errorf("CFBed 未返回远端地址")
				}
				meta["remote_upload_error"] = uploadErr.Error()
				updated = true
				logging.Warningf("图片远端上传失败 path=%s mode=%s: %v", relative, mode, uploadErr)
			}
		} else {
			meta["remote_upload_error"] = err.Error()
			updated = true
			logging.Warningf("图片远端配置无效 path=%s mode=%s: %v", relative, mode, err)
		}
	case "r2":
		if targetID, remoteURL, ok := s.uploadImageToR2(relative, data, contentType); ok {
			meta["r2_uploaded"] = map[string]any{targetID: true}
			if remoteURL != "" {
				meta["r2_url"] = remoteURL
			}
			delete(meta, "remote_upload_error")
			updated = true
		} else {
			meta["remote_upload_error"] = "R2 图片上传失败"
			updated = true
			logging.Warningf("图片远端上传失败 path=%s mode=%s", relative, mode)
		}
	}
	if updated {
		encoded, err := json.Marshal(meta)
		if err != nil {
			return meta, err
		}
		result, err := s.db.Exec(`UPDATE image_assets SET metadata=? WHERE path=?`, string(encoded), relative)
		if err != nil {
			return meta, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return meta, err
		}
		if affected != 1 {
			return meta, fmt.Errorf("图片元数据更新影响行数异常：%d", affected)
		}
	}
	return meta, nil
}

// uploadCFBedWithFailover 按配置顺序轮询所有可用 CF 图床节点；每次请求只保留一份图片字节。
func rawCFBedEndpoints(settings map[string]any) []map[string]any {
	raw, _ := settings["cfbed_endpoints"].([]any)
	if len(raw) == 0 {
		if typed, ok := settings["cfbed_endpoints"].([]map[string]any); ok {
			raw = make([]any, 0, len(typed))
			for _, item := range typed {
				raw = append(raw, item)
			}
		}
	}
	result := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		item, _ := entry.(map[string]any)
		result = append(result, item)
	}
	return result
}
func (s *Store) uploadCFBedWithFailover(settings map[string]any, relative string, data []byte) (string, error) {
	endpoints := rawCFBedEndpoints(settings)
	if len(endpoints) == 0 {
		return "", errors.New("未配置 CF 图床 API 地址")
	}
	start := cfbedNextEndpoint.Add(1) - 1
	errorsSeen := make([]string, 0, len(endpoints))
	for offset := 0; offset < len(endpoints); offset++ {
		endpoint := endpoints[(start+uint64(offset))%uint64(len(endpoints))]
		if endpoint == nil {
			errorsSeen = append(errorsSeen, fmt.Sprintf("第 %d 个 API 配置无效", offset+1))
			continue
		}
		remote, uploadErr := s.uploadCFBed(textValue(endpoint["api_url"]), textValue(endpoint["password"]), relative, data)
		if uploadErr == nil && remote != "" {
			return remote, nil
		}
		if uploadErr != nil {
			errorsSeen = append(errorsSeen, uploadErr.Error())
		}
	}
	if len(errorsSeen) == 0 {
		return "", errors.New("所有 CF 图床 API 地址均上传失败")
	}
	return "", fmt.Errorf("所有 CF 图床 API 地址均上传失败：%s", strings.Join(errorsSeen, "；"))
}

// TryAcquireImageAccountSlot 尝试占用账号的图片并发名额，返回释放函数。
func (s *Store) TryAcquireImageAccountSlot(accountID string, limit int) (func(), bool) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || limit <= 0 {
		return func() {}, true
	}
	value, _ := s.imageAccountSlots.LoadOrStore(accountID, &atomic.Int64{})
	counter := value.(*atomic.Int64)
	if counter.Add(1) > int64(limit) {
		counter.Add(-1)
		return nil, false
	}
	return func() {
		counter.Add(-1)
		s.notifyImageSlotReleased()
	}, true
}

func (s *Store) imageSlotChangeChannel() <-chan struct{} {
	s.imageSlotWaitMu.Lock()
	defer s.imageSlotWaitMu.Unlock()
	if s.imageSlotWaitCh == nil {
		s.imageSlotWaitCh = make(chan struct{})
	}
	return s.imageSlotWaitCh
}

func (s *Store) notifyImageSlotReleased() {
	s.imageSlotWaitMu.Lock()
	if s.imageSlotWaitCh != nil {
		close(s.imageSlotWaitCh)
		s.imageSlotWaitCh = make(chan struct{})
	}
	s.imageSlotWaitMu.Unlock()
}

func (s *Store) waitForImageSlot(ctx context.Context, deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	change := s.imageSlotChangeChannel()
	timer := time.NewTimer(min(remaining, time.Second))
	defer timer.Stop()
	select {
	case <-change:
		return true
	case <-timer.C:
		return time.Now().Before(deadline)
	case <-ctx.Done():
		return false
	}
}

// ImageAccountConcurrency 读取设置中的账号图片并发上限。
func (s *Store) ImageAccountConcurrency() int {
	effective, _, _, _ := s.settingsSnapshot()
	return clampAccountConcurrency(toInt(effective["image_account_concurrency"], 1))
}

func (s *Store) ImageAccountConcurrencyFor(account *UpstreamAccount) int {
	fallback := s.ImageAccountConcurrency()
	if account == nil {
		return fallback
	}
	return effectiveAccountConcurrency(*account, fallback)
}

func (s *Store) imageAccountInflight(accountID string) int {
	value, ok := s.imageAccountSlots.Load(strings.TrimSpace(accountID))
	if !ok {
		return 0
	}
	count := value.(*atomic.Int64).Load()
	if count < 0 {
		return 0
	}
	return int(count)
}
