package admin

import (
	"os"
	"strings"
	"time"
)

// Docker 部署由宿主机负责拉取镜像和重建容器，应用容器不操作 Docker socket，
// 也不替换自身可执行文件。该接口保留原有任务契约，便于旧版面板平滑升级。
func (h *Handler) idleUpdateTask(current, latest string) map[string]any {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return map[string]any{"task_id": "", "state": "idle", "stage": "idle", "current": 0, "total": 1, "status_label": "空闲", "message": "Docker 部署请在宿主机执行镜像更新。", "tone": "info", "busy": false, "current_tag": current, "latest_tag": latest, "error": "", "updated_at": now, "events": []any{}}
}

func (h *Handler) updateTaskView(current, latest string) map[string]any {
	h.updateMu.Lock()
	defer h.updateMu.Unlock()
	if h.updateTask == nil {
		return h.idleUpdateTask(current, latest)
	}
	return cloneMap(h.updateTask)
}

func (h *Handler) startUpdate(current, latest, _, _ string) map[string]any {
	h.updateMu.Lock()
	defer h.updateMu.Unlock()
	if h.updateTask != nil && h.updateTask["busy"] == true {
		return cloneMap(h.updateTask)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	repository := strings.TrimSpace(os.Getenv("CHATGPT2API_GIT_REPOSITORY"))
	if repository == "" {
		repository = "https://github.com/haodahao11/chatgptapi"
	}
	image := strings.TrimSpace(os.Getenv("CHATGPT2API_IMAGE"))
	if image == "" {
		image = "ghcr.io/haodahao11/chatgptapi:latest"
	}
	message := "容器内不执行自更新。请在部署目录执行 docker compose pull && docker compose up -d。"
	task := map[string]any{
		"task_id": newID("update_"), "state": "succeeded", "stage": "completed", "current": 1, "total": 1,
		"status_label": "请更新镜像", "message": message, "tone": "info", "busy": false,
		"current_tag": current, "latest_tag": latest, "error": "", "updated_at": now,
		"repository": repository, "image": image, "update_mode": "docker-compose", "update_command": "docker compose pull && docker compose up -d",
		"events": []any{map[string]any{"id": "1", "timestamp": now, "label": "Docker 更新", "message": message, "tone": "info"}},
	}
	h.updateTask = task
	return cloneMap(task)
}
