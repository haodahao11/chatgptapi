package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	updateTaskSettingName = "system_update_task"
	updateStatusFileName  = ".chatgpt2api-update-status.json"
)

type hostUpdateStatus struct {
	TaskID          string `json:"task_id"`
	State           string `json:"state"`
	Stage           string `json:"stage"`
	Current         int    `json:"current"`
	Total           int    `json:"total"`
	StatusLabel     string `json:"status_label"`
	Message         string `json:"message"`
	Tone            string `json:"tone"`
	Busy            bool   `json:"busy"`
	CurrentTag      string `json:"current_tag"`
	LatestTag       string `json:"latest_tag"`
	Error           string `json:"error"`
	RollbackStatus  string `json:"rollback_status"`
	RollbackMessage string `json:"rollback_message"`
	UpdatedAt       string `json:"updated_at"`
}

func (h *Handler) idleUpdateTask(current, latest string) map[string]any {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return map[string]any{"task_id": "", "state": "idle", "stage": "idle", "current": 0, "total": 1, "status_label": "空闲", "message": "当前没有更新任务。", "tone": "info", "busy": false, "current_tag": current, "latest_tag": latest, "error": "", "updated_at": now, "events": []any{}}
}

func (h *Handler) updateTaskView(current, latest string) map[string]any {
	h.updateMu.Lock()
	defer h.updateMu.Unlock()
	if err := h.loadUpdateTaskLocked(); err != nil {
		return h.idleUpdateTask(current, latest)
	}
	if h.updateTask == nil {
		return h.idleUpdateTask(current, latest)
	}
	if h.refreshUpdateTaskLocked(current, latest) {
		_ = h.persistUpdateTaskLocked()
	}
	return cloneMap(h.updateTask)
}

func (h *Handler) startUpdate(current, latest, _, _ string) map[string]any {
	h.updateMu.Lock()
	if err := h.loadUpdateTaskLocked(); err == nil && h.updateTask != nil {
		if h.refreshUpdateTaskLocked(current, latest) {
			_ = h.persistUpdateTaskLocked()
		}
		if h.updateTask["busy"] == true {
			task := cloneMap(h.updateTask)
			h.updateMu.Unlock()
			return task
		}
	}
	task := h.newUpdateTask(current, latest)
	h.updateTask = task
	_ = h.persistUpdateTaskLocked()
	h.updateMu.Unlock()

	directory, composeFile, image, enabled, reason := h.updateRuntimeConfig()
	if !enabled {
		return h.failUpdateTask(textValue(task["task_id"]), "更新不可用", reason)
	}
	normalizedLatest := normalizedVersionTag(latest)
	if normalizedLatest == "" || !versionComparable(normalizedLatest, current) {
		return h.failUpdateTask(textValue(task["task_id"]), "更新不可用", "目标版本无效")
	}
	targetImage := updateImageForTag(image, normalizedLatest)
	if err := h.launchUpdateHelper(textValue(task["task_id"]), directory, composeFile, targetImage, normalizedLatest); err != nil {
		return h.failUpdateTask(textValue(task["task_id"]), "启动更新失败", err.Error())
	}
	h.updateMu.Lock()
	if h.updateTask != nil && h.updateTask["task_id"] == task["task_id"] {
		h.updateTask["state"] = "running"
		h.updateTask["stage"] = "queued"
		h.updateTask["status_label"] = "更新任务已启动"
		h.updateTask["message"] = "更新容器已启动，正在准备拉取镜像"
		h.updateTask["tone"] = "info"
		h.updateTask["busy"] = true
		h.updateTask["updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
		_ = h.persistUpdateTaskLocked()
	}
	result := cloneMap(h.updateTask)
	h.updateMu.Unlock()
	return result
}

func (h *Handler) newUpdateTask(current, latest string) map[string]any {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return map[string]any{"task_id": newID("update_"), "state": "queued", "stage": "queued", "current": 0, "total": 3, "status_label": "更新任务已排队", "message": "更新任务已创建，等待更新容器启动。", "tone": "info", "busy": true, "current_tag": current, "latest_tag": latest, "error": "", "rollback_status": "not_started", "rollback_message": "", "updated_at": now, "events": []any{map[string]any{"id": "1", "timestamp": now, "label": "任务已创建", "message": "更新任务已创建，正在启动更新容器。", "tone": "info"}}}
}

func (h *Handler) failUpdateTask(taskID, label, message string) map[string]any {
	h.updateMu.Lock()
	defer h.updateMu.Unlock()
	if h.updateTask == nil || h.updateTask["task_id"] != taskID {
		return h.idleUpdateTask("", "")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	h.updateTask["state"] = "failed"
	h.updateTask["stage"] = "failed"
	h.updateTask["status_label"] = label
	h.updateTask["message"] = message
	h.updateTask["tone"] = "danger"
	h.updateTask["busy"] = false
	h.updateTask["error"] = message
	h.updateTask["updated_at"] = now
	appendUpdateEvent(h.updateTask, label, message, "danger")
	_ = h.persistUpdateTaskLocked()
	return cloneMap(h.updateTask)
}

func (h *Handler) refreshUpdateTaskLocked(current, latest string) bool {
	changed := false
	if status, ok := h.readHostUpdateStatus(textValue(h.updateTask["task_id"])); ok {
		if status.Stage != "" && status.Stage != textValue(h.updateTask["stage"]) {
			appendUpdateEvent(h.updateTask, status.StatusLabel, status.Message, status.Tone)
			changed = true
		}
		if status.State != "" && status.State != textValue(h.updateTask["state"]) {
			changed = true
		}
		if status.Message != "" && status.Message != textValue(h.updateTask["message"]) {
			changed = true
		}
		if status.Stage != "" {
			h.updateTask["stage"] = status.Stage
		}
		if status.State != "" {
			h.updateTask["state"] = status.State
		}
		if status.Current > 0 {
			h.updateTask["current"] = status.Current
		}
		if status.Total > 0 {
			h.updateTask["total"] = status.Total
		}
		if status.StatusLabel != "" {
			h.updateTask["status_label"] = status.StatusLabel
		}
		if status.Message != "" {
			h.updateTask["message"] = status.Message
		}
		if status.Tone != "" {
			h.updateTask["tone"] = status.Tone
		}
		h.updateTask["busy"] = status.Busy
		if status.LatestTag != "" {
			h.updateTask["latest_tag"] = status.LatestTag
		}
		if status.Error != "" {
			h.updateTask["error"] = status.Error
		}
		if status.RollbackStatus != "" && status.RollbackStatus != textValue(h.updateTask["rollback_status"]) {
			if status.RollbackMessage != "" {
				tone := "info"
				if status.RollbackStatus == "failed" {
					tone = "danger"
				} else if status.RollbackStatus == "succeeded" {
					tone = "warning"
				}
				appendUpdateEvent(h.updateTask, "自动回滚", status.RollbackMessage, tone)
			}
			changed = true
			h.updateTask["rollback_status"] = status.RollbackStatus
		}
		if status.RollbackMessage != "" {
			h.updateTask["rollback_message"] = status.RollbackMessage
		}
		if status.UpdatedAt != "" {
			h.updateTask["updated_at"] = status.UpdatedAt
		}
	}
	latestTag := normalizedVersionTag(latest)
	if latestTag == "" {
		latestTag = normalizedVersionTag(textValue(h.updateTask["latest_tag"]))
	}
	if latestTag != "" && normalizedVersionTag(current) == latestTag && h.updateTask["busy"] == true {
		stage := textValue(h.updateTask["stage"])
		if stage == "installing" || stage == "restarting" || stage == "queued" {
			appendUpdateEvent(h.updateTask, "更新完成", "服务已更新到 "+latestTag, "success")
			h.updateTask["state"] = "succeeded"
			h.updateTask["stage"] = "completed"
			h.updateTask["current"] = 3
			h.updateTask["status_label"] = "更新完成"
			h.updateTask["message"] = "服务已更新到 " + latestTag
			h.updateTask["tone"] = "success"
			h.updateTask["busy"] = false
			h.updateTask["error"] = ""
			h.updateTask["updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
			changed = true
		}
	}
	if h.updateTask["busy"] == true {
		if updatedAt, err := time.Parse(time.RFC3339Nano, textValue(h.updateTask["updated_at"])); err == nil && time.Since(updatedAt) > 20*time.Minute {
			message := "更新任务超过 20 分钟未完成，请检查更新容器日志后重试"
			appendUpdateEvent(h.updateTask, "更新超时", message, "danger")
			h.updateTask["state"] = "failed"
			h.updateTask["stage"] = "failed"
			h.updateTask["status_label"] = "更新失败"
			h.updateTask["message"] = message
			h.updateTask["tone"] = "danger"
			h.updateTask["busy"] = false
			h.updateTask["error"] = message
			h.updateTask["updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
			changed = true
		}
	}
	return changed
}

func (h *Handler) readHostUpdateStatus(taskID string) (hostUpdateStatus, bool) {
	if taskID == "" {
		return hostUpdateStatus{}, false
	}
	statusFile := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_STATUS_FILE"))
	if statusFile == "" {
		directory := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_DIR"))
		if directory == "" {
			return hostUpdateStatus{}, false
		}
		statusFile = filepath.Join(directory, updateStatusFileName)
	}
	data, err := os.ReadFile(statusFile)
	if err != nil {
		return hostUpdateStatus{}, false
	}
	var status hostUpdateStatus
	if json.Unmarshal(data, &status) != nil || status.TaskID != taskID {
		return hostUpdateStatus{}, false
	}
	return status, true
}

func appendUpdateEvent(task map[string]any, label, message, tone string) {
	events := []any{}
	switch existing := task["events"].(type) {
	case []any:
		events = existing
	case []map[string]any:
		for _, event := range existing {
			events = append(events, event)
		}
	}
	if tone == "" {
		tone = "info"
	}
	events = append(events, map[string]any{"id": strconv.Itoa(len(events) + 1), "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "label": label, "message": message, "tone": tone})
	task["events"] = events
}

func (h *Handler) loadUpdateTaskLocked() error {
	if h.updateTask != nil || h.store == nil {
		return nil
	}
	var raw string
	err := h.store.db.QueryRow(`SELECT value FROM settings WHERE name=?`, updateTaskSettingName).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var task map[string]any
	if err := json.Unmarshal([]byte(raw), &task); err != nil {
		return err
	}
	h.updateTask = task
	return nil
}

func (h *Handler) persistUpdateTaskLocked() error {
	if h.store == nil || h.updateTask == nil {
		return nil
	}
	encoded, err := json.Marshal(h.updateTask)
	if err != nil {
		return err
	}
	_, err = h.store.db.Exec(`INSERT INTO settings(name,value,updated_at) VALUES(?,?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, updateTaskSettingName, string(encoded), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (h *Handler) updateRuntimeConfig() (string, string, string, bool, string) {
	if value := strings.ToLower(strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_ENABLED"))); value == "0" || value == "false" || value == "no" {
		return "", "", "", false, "已通过 CHATGPT2API_UPDATE_ENABLED 禁用一键更新"
	}
	directory := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_DIR"))
	if directory == "" {
		return "", "", "", false, "未配置 CHATGPT2API_UPDATE_DIR"
	}
	absoluteDirectory, err := filepath.Abs(directory)
	if err != nil {
		return "", "", "", false, "部署目录无效"
	}
	composeFile, err := resolveUpdateComposeFile(absoluteDirectory)
	if err != nil {
		return "", "", "", false, err.Error()
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return "", "", "", false, "当前镜像缺少 Docker CLI"
	}
	socket := strings.TrimSpace(os.Getenv("CHATGPT2API_DOCKER_SOCKET"))
	if socket == "" {
		socket = "/var/run/docker.sock"
	}
	connection, err := net.DialTimeout("unix", socket, 500*time.Millisecond)
	if err != nil {
		return "", "", "", false, "无法访问 Docker socket，请检查挂载和 docker 组权限"
	}
	_ = connection.Close()
	image := strings.TrimSpace(os.Getenv("CHATGPT2API_IMAGE"))
	if image == "" {
		image = "ghcr.io/haodahao11/chatgptapi:latest"
	}
	return absoluteDirectory, composeFile, image, true, ""
}

func resolveUpdateComposeFile(directory string) (string, error) {
	if configured := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_COMPOSE_FILE")); configured != "" {
		if _, err := os.Stat(configured); err != nil {
			return "", errors.New("无法读取 Compose 文件")
		}
		return configured, nil
	}
	for _, name := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"} {
		candidate := filepath.Join(directory, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", errors.New("部署目录缺少 docker-compose.yml 或 compose.yaml")
}

func (h *Handler) launchUpdateHelper(taskID, directory, composeFile, targetImage, latestTag string) error {
	socket := strings.TrimSpace(os.Getenv("CHATGPT2API_DOCKER_SOCKET"))
	if socket == "" {
		socket = "/var/run/docker.sock"
	}
	image := strings.TrimSpace(os.Getenv("CHATGPT2API_IMAGE"))
	if image == "" {
		image = "ghcr.io/haodahao11/chatgptapi:latest"
	}
	statusFile := filepath.Join(directory, updateStatusFileName)
	helperName := "chatgpt2api-updater-" + strings.ReplaceAll(taskID, "_", "-")
	arguments := []string{
		"run", "-d", "--rm", "--name", helperName, "--user", "0:0", "--entrypoint", "/app/updater",
		"-v", socket + ":" + socket,
		"-v", directory + ":" + directory,
		"-e", "CHATGPT2API_UPDATE_DIR=" + directory,
		"-e", "CHATGPT2API_UPDATE_COMPOSE_FILE=" + composeFile,
		"-e", "CHATGPT2API_UPDATE_STATUS_FILE=" + statusFile,
		"-e", "CHATGPT2API_UPDATE_TASK_ID=" + taskID,
		"-e", "CHATGPT2API_UPDATE_LATEST=" + latestTag,
		"-e", "CHATGPT2API_UPDATE_IMAGE=" + targetImage,
		"-e", "CHATGPT2API_INSTALL_DIR=" + directory,
	}
	if gid := strings.TrimSpace(os.Getenv("CHATGPT2API_DOCKER_GID")); gid != "" {
		arguments = append(arguments, "-e", "CHATGPT2API_DOCKER_GID="+gid)
	}
	arguments = append(arguments, image)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "docker", arguments...)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("启动更新容器失败：%w：%s", err, truncateText(string(output), 500))
	}
	return nil
}

func updateImageForTag(image, latest string) string {
	image = strings.TrimSpace(image)
	if image == "" {
		return image
	}
	if index := strings.LastIndex(image, "@"); index > 0 {
		image = image[:index]
	}
	lastSlash := strings.LastIndex(image, "/")
	if colon := strings.LastIndex(image, ":"); colon > lastSlash {
		image = image[:colon]
	}
	return image + ":" + normalizedVersionTag(latest)
}

func normalizedVersionTag(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if !strings.HasPrefix(strings.ToLower(value), "v") {
		value = "v" + value
	}
	return value
}

func versionComparable(latest, current string) bool {
	comparison, ok := compareVersionTags(latest, current)
	return ok && comparison > 0
}
