package admin

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var ErrEditableTaskOwnerConflict = errors.New("任务编号已被其他用户使用")
var ErrEditableTaskNotTerminal = errors.New("文件任务尚未结束，不能删除")

func (s *Store) CreateEditableTask(task map[string]any) (bool, map[string]any, error) {
	s.editableTasksMu.Lock()
	defer s.editableTasksMu.Unlock()
	id := textValue(task["id"])
	owner := textValue(task["owner_id"])
	created := textValue(task["created_at"])
	if id == "" || owner == "" {
		return false, nil, errors.New("任务编号或所属用户无效")
	}
	if created == "" {
		created = time.Now().UTC().Format(time.RFC3339Nano)
	}
	task["created_at"] = created
	task["updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	encoded, err := json.Marshal(task)
	if err != nil {
		return false, nil, err
	}
	result, err := s.db.Exec(`INSERT OR IGNORE INTO editable_file_tasks(id,owner_id,created_at,updated_at,data) VALUES(?,?,?,?,?)`, id, owner, created, task["updated_at"], string(encoded))
	if err != nil {
		return false, nil, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, nil, err
	}
	if inserted > 0 {
		return true, nil, nil
	}
	existing, err := s.GetEditableTask(id)
	if err != nil {
		return false, nil, err
	}
	if textValue(existing["owner_id"]) != owner {
		return false, nil, ErrEditableTaskOwnerConflict
	}
	return false, existing, nil
}

func (s *Store) SaveEditableTask(task map[string]any) error {
	s.editableTasksMu.Lock()
	defer s.editableTasksMu.Unlock()
	id := textValue(task["id"])
	owner := textValue(task["owner_id"])
	created := textValue(task["created_at"])
	if created == "" {
		created = time.Now().UTC().Format(time.RFC3339Nano)
	}
	task["created_at"] = created
	task["updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	encoded, err := json.Marshal(task)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO editable_file_tasks(id,owner_id,created_at,updated_at,data) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET owner_id=excluded.owner_id,updated_at=excluded.updated_at,data=excluded.data`, id, owner, created, task["updated_at"], string(encoded))
	return err
}
func (s *Store) GetEditableTask(id string) (map[string]any, error) {
	var raw string
	err := s.db.QueryRow(`SELECT data FROM editable_file_tasks WHERE id=?`, id).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var task map[string]any
	if err := json.Unmarshal([]byte(raw), &task); err != nil {
		return nil, err
	}
	return task, nil
}
func (s *Store) ListEditableTasks(owner string, ids []string, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 200)
	if len(ids) > 200 {
		return nil, errors.New("一次最多查询 200 个文件任务")
	}
	query := `SELECT data FROM editable_file_tasks WHERE owner_id=? ORDER BY created_at DESC`
	args := []any{owner}
	if len(ids) > 0 {
		query = `SELECT data FROM editable_file_tasks WHERE owner_id=?`
		placeholders := []string{}
		for _, id := range ids {
			placeholders = append(placeholders, "?")
			args = append(args, id)
		}
		query += " AND id IN (" + strings.Join(placeholders, ",") + ") ORDER BY created_at DESC"
	}
	if len(ids) == 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var task map[string]any
		if json.Unmarshal([]byte(raw), &task) == nil {
			items = append(items, task)
		}
	}
	return items, rows.Err()
}
func (s *Store) DeleteEditableTask(id string) (bool, error) {
	s.editableTasksMu.Lock()
	defer s.editableTasksMu.Unlock()
	task, err := s.GetEditableTask(id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status := textValue(task["status"]); status != "success" && status != "error" {
		return false, ErrEditableTaskNotTerminal
	}
	kind := textValue(task["kind"])
	storageID := textValue(task["storage_id"])
	if storageID == "" {
		storageID = "asset-" + id
	}
	if kind != "ppt" && kind != "psd" || !strings.HasPrefix(storageID, "asset-") || strings.ContainsAny(storageID, `/\:`) || strings.ContainsAny(storageID, "\x00\r\n") || strings.TrimSpace(storageID) != storageID || strings.HasSuffix(storageID, ".") {
		return false, errors.New("文件任务存储目录无效，未执行删除")
	}
	root, err := filepath.Abs(filepath.Join(s.dataDirectory, "files", kind))
	if err != nil {
		return false, err
	}
	directory := filepath.Join(root, storageID)
	relative, err := filepath.Rel(root, directory)
	if err != nil || relative != storageID || relative == "." || relative == ".." {
		return false, errors.New("文件任务存储目录越界，未执行删除")
	}
	// 先记录删除意图，目录清理失败时保留记录，以便重试和启动恢复。
	if _, err := s.db.Exec(`UPDATE editable_file_tasks SET data=json_set(data,'$.delete_pending',json('true')) WHERE id=?`, id); err != nil {
		return false, err
	}
	if err := os.RemoveAll(directory); err != nil {
		return false, err
	}
	result, err := s.db.Exec(`DELETE FROM editable_file_tasks WHERE id=?`, id)
	if err != nil {
		return false, err
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}

// RecoverEditableTasks 将上次进程中断的任务转为失败，并重试未完成的删除。
func (s *Store) RecoverEditableTasks() error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := s.db.Exec(`UPDATE editable_file_tasks SET updated_at=?,data=json_remove(json_set(data,'$.status','error','$.error','服务重启，上次未完成的文件任务已中断','$.ended_at',?,'$.updated_at',?),'$.base64_images','$.prompt') WHERE json_valid(data)=1 AND json_extract(data,'$.status') IN ('queued','running')`, now, now, now); err != nil {
		return err
	}
	for {
		rows, err := s.db.Query(`SELECT id FROM editable_file_tasks WHERE json_valid(data)=1 AND json_extract(data,'$.delete_pending')=1 LIMIT 100`)
		if err != nil {
			return err
		}
		ids := []string{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		readErr := rows.Err()
		_ = rows.Close()
		if readErr != nil {
			return readErr
		}
		if len(ids) == 0 {
			return nil
		}
		for _, id := range ids {
			if _, err := s.DeleteEditableTask(id); err != nil {
				return err
			}
		}
	}
}
