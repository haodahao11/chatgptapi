package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// latestRelease 返回最新 release 信息（含 assets），失败时返回 false。
func (h *Handler) latestRelease(force bool) (map[string]any, bool) {
	if tag := textValue(os.Getenv("CHATGPT2API_GO_LATEST_TAG")); tag != "" {
		return map[string]any{"tag_name": tag, "html_url": textValue(os.Getenv("CHATGPT2API_GO_RELEASE_URL"))}, true
	}
	h.releaseMu.Lock()
	defer h.releaseMu.Unlock()
	if !force && h.releaseCache != nil && time.Since(h.releaseAt) < 10*time.Minute {
		return h.releaseCache, true
	}
	repository := strings.TrimSpace(os.Getenv("CHATGPT2API_RELEASE_REPOSITORY"))
	if repository == "" {
		repository = "haodahao11/chatgptapi"
	}
	repository = strings.TrimSuffix(repository, "/")
	if strings.HasPrefix(repository, "https://github.com/") {
		repository = strings.TrimPrefix(repository, "https://github.com/")
	}
	if strings.HasPrefix(repository, "http://github.com/") {
		repository = strings.TrimPrefix(repository, "http://github.com/")
	}
	repository = strings.TrimSuffix(repository, ".git")
	if strings.Contains(repository, "/releases") || strings.Contains(repository, "/tree/") {
		return nil, false
	}
	request, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/"+repository+"/releases/latest", nil)
	if err != nil {
		return nil, false
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "chatgpt2api-go")
	response, err := h.store.HTTPClientDefault(5*time.Second, true).Do(request)
	if err != nil {
		return nil, false
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, false
	}
	var release map[string]any
	if json.Unmarshal(data, &release) != nil {
		return nil, false
	}
	h.releaseCache = release
	h.releaseAt = time.Now()
	return release, true
}

func currentGoTag() string {
	current := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_CURRENT_TAG"))
	if current == "" {
		current = appVersion
	}
	if current != "" && !strings.HasPrefix(strings.ToLower(current), "v") {
		current = "v" + current
	}
	return current
}

func parseVersionTag(value string) ([3]int, []string, bool) {
	var core [3]int
	raw := strings.TrimSpace(value)
	if strings.HasPrefix(strings.ToLower(raw), "v") {
		raw = raw[1:]
	}
	if index := strings.Index(raw, "+"); index >= 0 {
		raw = raw[:index]
	}
	prerelease := []string{}
	if index := strings.Index(raw, "-"); index >= 0 {
		prerelease = strings.Split(raw[index+1:], ".")
		raw = raw[:index]
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return core, nil, false
	}
	for index, part := range parts {
		if part == "" {
			return core, nil, false
		}
		parsed, err := strconv.Atoi(part)
		if err != nil || parsed < 0 {
			return core, nil, false
		}
		core[index] = parsed
	}
	return core, prerelease, true
}

func compareVersionTags(latest, current string) (int, bool) {
	latestCore, latestPre, ok1 := parseVersionTag(latest)
	currentCore, currentPre, ok2 := parseVersionTag(current)
	if !ok1 || !ok2 {
		return 0, false
	}
	for index := 0; index < 3; index++ {
		if latestCore[index] > currentCore[index] {
			return 1, true
		}
		if latestCore[index] < currentCore[index] {
			return -1, true
		}
	}
	if len(latestPre) == 0 && len(currentPre) == 0 {
		return 0, true
	}
	if len(latestPre) == 0 {
		return 1, true
	}
	if len(currentPre) == 0 {
		return -1, true
	}
	limit := min(len(latestPre), len(currentPre))
	for index := 0; index < limit; index++ {
		left, right := latestPre[index], currentPre[index]
		if left == right {
			continue
		}
		leftNumber, leftErr := strconv.Atoi(left)
		rightNumber, rightErr := strconv.Atoi(right)
		switch {
		case leftErr == nil && rightErr == nil:
			if leftNumber > rightNumber {
				return 1, true
			}
			return -1, true
		case leftErr == nil:
			return -1, true
		case rightErr == nil:
			return 1, true
		case left > right:
			return 1, true
		default:
			return -1, true
		}
	}
	if len(latestPre) > len(currentPre) {
		return 1, true
	}
	if len(latestPre) < len(currentPre) {
		return -1, true
	}
	return 0, true
}

func (h *Handler) serveSystem(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	current := currentGoTag()
	release, fetched := h.latestRelease(r.URL.Query().Get("force") == "true")
	latest, changelog, releaseURL := "", "", ""
	if release != nil {
		latest = textValue(release["tag_name"])
		changelog = textValue(release["body"])
		releaseURL = textValue(release["html_url"])
	}
	repository := strings.TrimSpace(os.Getenv("CHATGPT2API_GIT_REPOSITORY"))
	if repository == "" {
		repository = "https://github.com/haodahao11/chatgptapi"
	}
	if releaseURL == "" {
		releaseURL = strings.TrimSuffix(repository, "/") + "/releases"
	}
	image := strings.TrimSpace(os.Getenv("CHATGPT2API_IMAGE"))
	if image == "" {
		image = "ghcr.io/haodahao11/chatgptapi:latest"
	}
	_, _, _, canUpdate, updateReason := h.updateRuntimeConfig()
	updateCommand := "docker compose pull && docker compose up -d"
	switch {
	case r.URL.Path == "/api/system/update-status" && r.Method == http.MethodGet:
		if !fetched {
			writeJSON(w, http.StatusOK, map[string]any{"current_tag": current, "latest_tag": "", "update_available": false, "release_url": releaseURL, "repository": repository, "image": image, "update_mode": "docker-compose", "update_command": updateCommand, "status_label": "检查失败", "status_message": "暂时无法检查最新版本，请稍后重试", "tone": "warning", "changelog": "", "can_update": false})
			return
		}
		available := false
		if latest != "" {
			comparison, comparable := compareVersionTags(latest, current)
			if !comparable {
				writeJSON(w, http.StatusOK, map[string]any{"current_tag": current, "latest_tag": "", "update_available": false, "release_url": releaseURL, "repository": repository, "image": image, "update_mode": "docker-compose", "update_command": updateCommand, "status_label": "检查失败", "status_message": "暂时无法检查最新版本，请稍后重试", "tone": "warning", "changelog": "", "can_update": false})
				return
			}
			available = comparison > 0
		}
		label, message, tone := "已是最新", "当前 Docker 镜像无需更新", "success"
		if available {
			label, tone = "发现新版本", "warning"
			if canUpdate {
				message = "发现新版本 " + latest + "，点击“立即更新”即可自动拉取镜像并重启服务"
			} else {
				message = "发现新版本 " + latest + "，但当前部署未启用一键更新：" + updateReason
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"current_tag": current, "latest_tag": latest, "update_available": available, "release_url": releaseURL, "repository": repository, "image": image, "update_mode": "docker-compose", "update_command": updateCommand, "status_label": label, "status_message": message, "tone": tone, "changelog": changelog, "can_update": available && canUpdate})
	case r.URL.Path == "/api/system/update-task" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, h.updateTaskView(current, latest))
	case r.URL.Path == "/api/system/update" && r.Method == http.MethodPost:
		writeJSON(w, http.StatusAccepted, h.startUpdate(current, latest, "", ""))
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
	}
}
