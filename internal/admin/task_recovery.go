package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RecoverStaleTasks 在服务启动时把上次进程遗留的进行中任务标记为失败，避免前端无限轮询。
func (s *Store) RecoverStaleTasks(ctx context.Context) error {
	s.cleanupStaleImageTaskSpool()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	const batchSize = 64
	type taskRow struct {
		id    string
		raw   string
		rowID int64
	}
	// 状态保存在 JSON 中；扫描按主键分批，避免一次性驻留所有任务数据。
	for _, table := range []string{"image_tasks", "editable_file_tasks"} {
		cursor := int64(0)
		for {
			rows, err := s.db.QueryContext(ctx, `SELECT rowid,id,data FROM `+table+` WHERE rowid>? ORDER BY rowid LIMIT ?`, cursor, batchSize)
			if err != nil {
				return fmt.Errorf("读取 %s 中断任务失败：%w", table, err)
			}
			items := make([]taskRow, 0, batchSize)
			lastRowID := cursor
			for rows.Next() {
				var item taskRow
				if err := rows.Scan(&item.rowID, &item.id, &item.raw); err != nil {
					_ = rows.Close()
					return fmt.Errorf("读取 %s 任务内容失败：%w", table, err)
				}
				items = append(items, item)
				lastRowID = item.rowID
			}
			readErr := rows.Err()
			closeErr := rows.Close()
			if readErr != nil {
				return fmt.Errorf("遍历 %s 任务失败：%w", table, readErr)
			}
			if closeErr != nil {
				return fmt.Errorf("关闭 %s 任务查询失败：%w", table, closeErr)
			}
			if len(items) == 0 {
				break
			}
			updates := make([]taskRow, 0, len(items))
			for _, item := range items {
				// 先只解码状态字段；绝大多数已完成任务无需构造完整 JSON map。
				var statusView struct {
					Status any `json:"status"`
				}
				if err := json.Unmarshal([]byte(item.raw), &statusView); err != nil {
					return fmt.Errorf("%s 任务 %s 的 JSON 内容无效：%w", table, item.id, err)
				}
				if strings.TrimSpace(item.raw) == "null" {
					return fmt.Errorf("%s 任务 %s 的 JSON 内容无效", table, item.id)
				}
				status := textValue(statusView.Status)
				if status != "queued" && status != "running" {
					continue
				}
				var task map[string]any
				if err := json.Unmarshal([]byte(item.raw), &task); err != nil || task == nil {
					return fmt.Errorf("%s 任务 %s 的 JSON 内容无效", table, item.id)
				}
				if table == "image_tasks" {
					task["status"] = "failed"
					task["error_code"] = "service_restarted"
					task["public_error"] = "服务重启导致任务中断"
					task["pending_count"] = 0
				} else {
					task["status"] = "error"
					task["error"] = "服务重启导致任务中断"
				}
				task["updated_at"] = now
				encoded, err := json.Marshal(task)
				if err != nil {
					return fmt.Errorf("编码 %s 中断任务失败：%w", table, err)
				}
				item.raw = string(encoded)
				updates = append(updates, item)
			}
			if len(updates) > 0 {
				batch, err := s.db.BeginTx(ctx, nil)
				if err != nil {
					return fmt.Errorf("开始恢复 %s 任务批次失败：%w", table, err)
				}
				statement, err := batch.PrepareContext(ctx, `UPDATE `+table+` SET data=?,updated_at=? WHERE id=?`)
				if err != nil {
					_ = batch.Rollback()
					return fmt.Errorf("准备恢复 %s 任务失败：%w", table, err)
				}
				for _, item := range updates {
					if _, err := statement.ExecContext(ctx, item.raw, now, item.id); err != nil {
						_ = statement.Close()
						_ = batch.Rollback()
						return fmt.Errorf("保存 %s 中断任务失败：%w", table, err)
					}
				}
				if err := statement.Close(); err != nil {
					_ = batch.Rollback()
					return fmt.Errorf("关闭 %s 任务更新失败：%w", table, err)
				}
				if err := batch.Commit(); err != nil {
					return fmt.Errorf("提交恢复 %s 任务批次失败：%w", table, err)
				}
			}
			if len(items) < batchSize {
				break
			}
			cursor = lastRowID
		}
	}
	return nil
}

func (s *Store) cleanupStaleImageTaskSpool() {
	directory := filepath.Join(s.dataDirectory, "image-task-spool")
	entries, err := os.ReadDir(directory)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "edit-") || !strings.HasSuffix(entry.Name(), ".multipart") {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(directory, entry.Name()))
		}
	}
}
