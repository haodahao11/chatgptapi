package admin

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}
func sha256Hex(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func s3EscapePath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
func signR2Request(target map[string]any, method, objectKey string, payload []byte) (*http.Request, error) {
	account := textValue(target["account_id"])
	bucket := textValue(target["bucket"])
	access := textValue(target["access_key_id"])
	secret := textValue(target["secret_access_key"])
	if account == "" || bucket == "" || access == "" || secret == "" {
		return nil, fmt.Errorf("R2 目标缺少必要配置")
	}
	endpoint := "https://" + account + ".r2.cloudflarestorage.com"
	canonicalURI := "/" + bucket
	if objectKey != "" {
		canonicalURI += "/" + s3EscapePath(strings.TrimLeft(objectKey, "/"))
	}
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	payloadHash := sha256Hex(payload)
	canonicalHeaders := "host:" + strings.ToLower(account+".r2.cloudflarestorage.com") + "\n" + "x-amz-content-sha256:" + payloadHash + "\n" + "x-amz-date:" + amzDate + "\n"
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := method + "\n" + canonicalURI + "\n\n" + canonicalHeaders + "\n" + signedHeaders + "\n" + payloadHash
	scope := date + "/auto/s3/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonicalRequest))
	kDate := hmacSHA256([]byte("AWS4"+secret), date)
	kRegion := hmacSHA256(kDate, "auto")
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	request, err := http.NewRequest(method, endpoint+canonicalURI, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Host", strings.ToLower(account+".r2.cloudflarestorage.com"))
	request.Header.Set("x-amz-date", amzDate)
	request.Header.Set("x-amz-content-sha256", payloadHash)
	request.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+access+"/"+scope+", SignedHeaders="+signedHeaders+", Signature="+signature)
	return request, nil
}

func (h *Handler) testR2Target(target map[string]any) map[string]any {
	request, err := signR2Request(target, http.MethodHead, "", nil)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "target_id": target["id"], "error": err.Error()}
	}
	timeout := toInt(target["upload_timeout_secs"], 60)
	response, err := h.store.HTTPClientDefault(time.Duration(timeout)*time.Second, true).Do(request)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "target_id": target["id"], "error": err.Error()}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return map[string]any{"ok": false, "status": response.StatusCode, "target_id": target["id"], "error": fmt.Sprintf("R2 返回 HTTP %d", response.StatusCode)}
	}
	return map[string]any{"ok": true, "status": response.StatusCode, "target_id": target["id"], "error": nil}
}

func (h *Handler) syncR2Targets() (int, int, int) {
	targets, _ := h.store.listStorageTargets()
	assets, _ := h.store.listImageAssets()
	uploaded, skipped, failed := 0, 0, 0
	for _, target := range targets {
		if target["enabled"] == false {
			continue
		}
		prefix := strings.Trim(strings.TrimSpace(textValue(target["prefix"])), " /")
		for _, asset := range assets {
			path := textValue(asset["path"])
			uploadedTargets, _ := asset["r2_uploaded"].(map[string]any)
			if uploadedTargets != nil && uploadedTargets[textValue(target["id"])] == true {
				skipped++
				continue
			}
			full, err := safeAssetPath(h.store.imagesDirectory(), path)
			if err != nil {
				failed++
				continue
			}
			data, err := os.ReadFile(full)
			if err != nil {
				failed++
				continue
			}
			objectKey := path
			if prefix != "" {
				objectKey = prefix + "/" + path
			}
			request, err := signR2Request(target, http.MethodPut, objectKey, data)
			if err != nil {
				failed++
				continue
			}
			timeout := toInt(target["upload_timeout_secs"], 60)
			response, err := h.store.HTTPClientDefault(time.Duration(timeout)*time.Second, true).Do(request)
			if err != nil || response.StatusCode < 200 || response.StatusCode >= 300 {
				failed++
				if response != nil {
					response.Body.Close()
				}
				continue
			}
			response.Body.Close()
			nextUploadedTargets := map[string]any{}
			for id, value := range uploadedTargets {
				nextUploadedTargets[id] = value
			}
			nextUploadedTargets[textValue(target["id"])] = true
			asset["r2_uploaded"] = nextUploadedTargets
			encoded, _ := json.Marshal(asset)
			if _, err := h.store.db.Exec(`UPDATE image_assets SET metadata=? WHERE path=?`, string(encoded), path); err != nil {
				if uploadedTargets == nil {
					delete(asset, "r2_uploaded")
				} else {
					asset["r2_uploaded"] = uploadedTargets
				}
				failed++
				continue
			}
			uploaded++
		}
	}
	return uploaded, skipped, failed
}

// uploadImageToR2 将图片上传到第一个可用的 R2 存储目标。
func (s *Store) uploadImageToR2(relative string, data []byte, contentType string) (string, string, bool) {
	targets, err := s.listStorageTargets()
	if err != nil {
		return "", "", false
	}
	for _, target := range targets {
		if target["enabled"] == false {
			continue
		}
		prefix := strings.Trim(strings.TrimSpace(textValue(target["prefix"])), " /")
		objectKey := relative
		if prefix != "" {
			objectKey = prefix + "/" + relative
		}
		request, err := signR2Request(target, http.MethodPut, objectKey, data)
		if err != nil {
			continue
		}
		if contentType != "" {
			request.Header.Set("Content-Type", contentType)
		}
		timeout := toInt(target["upload_timeout_secs"], 60)
		response, err := s.HTTPClientDefault(time.Duration(timeout)*time.Second, true).Do(request)
		if err != nil {
			continue
		}
		response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			continue
		}
		remoteURL := ""
		if base := strings.TrimRight(textValue(target["public_base_url"]), "/"); base != "" {
			remoteURL = base + "/" + strings.TrimLeft(objectKey, "/")
		}
		return textValue(target["id"]), remoteURL, true
	}
	return "", "", false
}
