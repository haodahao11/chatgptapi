package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	statusFileMode = 0o600
	outputLimit    = 16 * 1024
)

type updateStatus struct {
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

type limitedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	originalLength := len(data)
	if b.buffer.Len() < b.limit {
		remaining := b.limit - b.buffer.Len()
		if len(data) > remaining {
			data = data[:remaining]
		}
		_, _ = b.buffer.Write(data)
	}
	return originalLength, nil
}

func (b *limitedBuffer) String() string {
	return strings.TrimSpace(b.buffer.String())
}

func main() {
	if err := run(); err != nil {
		log.Printf("更新失败：%v", err)
		os.Exit(1)
	}
}

func run() error {
	directory := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_DIR"))
	if directory == "" {
		return errors.New("缺少 CHATGPT2API_UPDATE_DIR")
	}
	absoluteDirectory, err := filepath.Abs(directory)
	if err != nil {
		return fmt.Errorf("解析部署目录失败：%w", err)
	}
	composeFile, err := resolveComposeFile(absoluteDirectory)
	if err != nil {
		return err
	}
	taskID := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_TASK_ID"))
	latestTag := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_LATEST"))
	targetImage := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_IMAGE"))
	previousImage := currentContainerImage()
	statusFile := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_STATUS_FILE"))
	if statusFile == "" {
		statusFile = filepath.Join(absoluteDirectory, ".chatgpt2api-update-status.json")
	}

	base := updateStatus{TaskID: taskID, LatestTag: latestTag, Total: 3}
	writeStatus := func(status updateStatus) {
		status.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		if writeErr := writeUpdateStatus(statusFile, status); writeErr != nil {
			log.Printf("写入更新状态失败：%v", writeErr)
		}
	}

	base.State, base.Stage, base.Current, base.StatusLabel, base.Message, base.Tone, base.Busy = "running", "downloading", 1, "正在拉取镜像", "正在拉取目标版本镜像", "info", true
	writeStatus(base)
	if output, pullErr := runCompose(absoluteDirectory, composeFile, targetImage, 15*time.Minute, "pull"); pullErr != nil {
		base.State, base.Stage, base.StatusLabel, base.Message, base.Tone, base.Busy, base.Error = "failed", "failed", "更新失败", "拉取镜像失败："+truncate(output+pullErr.Error(), 1200), "danger", false, "拉取镜像失败"
		writeStatus(base)
		return pullErr
	}

	base.State, base.Stage, base.Current, base.StatusLabel, base.Message, base.Tone, base.Busy = "running", "installing", 2, "正在安装更新", "正在重建并启动服务", "info", true
	writeStatus(base)
	if output, upErr := runCompose(absoluteDirectory, composeFile, targetImage, 5*time.Minute, "up", "-d"); upErr != nil {
		base.State, base.Stage, base.StatusLabel, base.Message, base.Tone, base.Busy, base.Error = "failed", "failed", "更新失败", "重建服务失败："+truncate(output+upErr.Error(), 1200), "danger", false, "重建服务失败"
		if previousImage != "" && previousImage != targetImage {
			base.RollbackStatus = "running"
			base.RollbackMessage = "正在恢复更新前的镜像"
			writeStatus(base)
			if rollbackOutput, rollbackErr := runCompose(absoluteDirectory, composeFile, previousImage, 5*time.Minute, "up", "-d"); rollbackErr != nil {
				base.RollbackStatus = "failed"
				base.RollbackMessage = "自动回滚失败：" + truncate(rollbackOutput+rollbackErr.Error(), 800)
			} else {
				base.RollbackStatus = "succeeded"
				base.RollbackMessage = "已恢复更新前的镜像"
			}
		} else {
			base.RollbackStatus = "unavailable"
			base.RollbackMessage = "无法识别更新前镜像，未执行自动回滚"
		}
		writeStatus(base)
		return upErr
	}

	base.State, base.Stage, base.Current, base.StatusLabel, base.Message, base.Tone, base.Busy, base.Error = "succeeded", "completed", 3, "更新完成", "服务已更新到 "+latestTag, "success", false, ""
	base.CurrentTag = latestTag
	base.RollbackStatus = "not_needed"
	base.RollbackMessage = ""
	writeStatus(base)
	return nil
}

func currentContainerImage() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "docker", "inspect", "chatgpt2api", "--format", "{{.Config.Image}}")
	output, err := command.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func resolveComposeFile(directory string) (string, error) {
	if configured := strings.TrimSpace(os.Getenv("CHATGPT2API_UPDATE_COMPOSE_FILE")); configured != "" {
		if _, err := os.Stat(configured); err != nil {
			return "", fmt.Errorf("读取 Compose 文件失败：%w", err)
		}
		return configured, nil
	}
	for _, name := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"} {
		candidate := filepath.Join(directory, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", errors.New("未找到 docker-compose.yml 或 compose.yaml")
}

func runCompose(directory, composeFile, targetImage string, timeout time.Duration, arguments ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	commandArguments := append([]string{"compose", "--project-directory", directory, "-f", composeFile}, arguments...)
	command := exec.CommandContext(ctx, "docker", commandArguments...)
	command.Dir = directory
	if targetImage != "" {
		environment := os.Environ()
		filtered := make([]string, 0, len(environment)+1)
		for _, item := range environment {
			if !strings.HasPrefix(item, "CHATGPT2API_IMAGE=") {
				filtered = append(filtered, item)
			}
		}
		command.Env = append(filtered, "CHATGPT2API_IMAGE="+targetImage)
	}
	output := &limitedBuffer{limit: outputLimit}
	command.Stdout = output
	command.Stderr = output
	err := command.Run()
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		return output.String(), fmt.Errorf("执行 docker compose 超时：%w", ctx.Err())
	}
	return output.String(), err
}

func writeUpdateStatus(path string, status updateStatus) error {
	encoded, err := json.Marshal(status)
	if err != nil {
		return err
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, encoded, statusFileMode); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

func truncate(value string, limit int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if limit <= 0 || len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "..."
}
