package admin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"chatgptapi/internal/logging"
)

// persistImageTask 将运行时任务投影为可持久化的 JSON。
// quota_reservation_id 是跨进程可恢复的唯一标识；QuotaReservation 本体
// 只属于执行回调，禁止进入任务 JSON、SQLite 或恢复队列。
func persistImageTask(task map[string]any) (map[string]any, error) {
	if task == nil {
		return nil, errors.New("图片任务不能为空")
	}
	result := make(map[string]any, len(task))
	for key, value := range task {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "quota_reservation", "quotareservation", "quota_reservation_object", "quotareservationobject":
			continue
		case "quota_reservation_id":
			if value == nil {
				continue
			}
			reservationID, ok := value.(string)
			if !ok {
				return nil, errors.New("quota_reservation_id 必须是字符串")
			}
			result[key] = strings.TrimSpace(reservationID)
			continue
		}
		result[key] = value
	}
	// 在写入数据库前提前验证整个投影，避免把不可序列化对象带到事务中。
	if _, err := json.Marshal(result); err != nil {
		return nil, fmt.Errorf("图片任务 JSON 序列化失败：%w", err)
	}
	return result, nil
}

// imageTaskJSON 统一生成任务持久化正文，调用者仍可继续使用原始 task。
func imageTaskJSON(task map[string]any) ([]byte, error) {
	persisted, err := persistImageTask(task)
	if err != nil {
		return nil, err
	}
	return json.Marshal(persisted)
}

func (s *Store) SaveImageTask(task map[string]any) error {
	id := textValue(task["id"])
	owner := textValue(task["owner_id"])
	storageID := imageTaskStorageID(owner, id)
	created := textValue(task["created_at"])
	if created == "" {
		created = beijingTimestamp(time.Now())
	}
	task["created_at"] = created
	task["updated_at"] = beijingTimestamp(time.Now())
	encoded, err := imageTaskJSON(task)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	legacy, err := tx.Exec(`UPDATE image_tasks SET id=?,created_at=?,updated_at=?,data=? WHERE id=? AND owner_id=?`, storageID, created, task["updated_at"], string(encoded), id, owner)
	if err != nil {
		return err
	}
	updated, err := legacy.RowsAffected()
	if err != nil {
		return err
	}
	if updated == 0 {
		if _, err := tx.Exec(`INSERT INTO image_tasks(id,owner_id,created_at,updated_at,data) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET updated_at=excluded.updated_at,data=excluded.data WHERE owner_id=excluded.owner_id`, storageID, owner, created, task["updated_at"], string(encoded)); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func imageTaskStorageID(owner, id string) string {
	digest := sha256.Sum256([]byte(owner + "\x00" + id))
	return "owner:" + hex.EncodeToString(digest[:])
}

func (s *Store) CreateImageTaskIfAbsent(task map[string]any) (map[string]any, bool, error) {
	id := textValue(task["id"])
	owner := textValue(task["owner_id"])
	created := textValue(task["created_at"])
	if created == "" {
		created = beijingTimestamp(time.Now())
	}
	task["created_at"] = created
	task["updated_at"] = beijingTimestamp(time.Now())
	encoded, err := imageTaskJSON(task)
	if err != nil {
		return nil, false, err
	}
	var raw string
	// 旧版任务使用明文 ID。先在事务外读取，避免读事务与后台写入并发时升级锁失败。
	legacyErr := s.db.QueryRow(`SELECT data FROM image_tasks WHERE id=? AND owner_id=?`, id, owner).Scan(&raw)
	if legacyErr == nil {
		var existing map[string]any
		if err := json.Unmarshal([]byte(raw), &existing); err != nil {
			return nil, false, err
		}
		return existing, false, nil
	}
	if !errors.Is(legacyErr, sql.ErrNoRows) {
		return nil, false, legacyErr
	}
	// 新版任务通过唯一主键原子去重。单条 autocommit 写入避免 deferred transaction 的读写锁升级竞态。
	result, err := s.db.Exec(`INSERT OR IGNORE INTO image_tasks(id,owner_id,created_at,updated_at,data) VALUES(?,?,?,?,?)`, imageTaskStorageID(owner, id), owner, created, task["updated_at"], string(encoded))
	if err != nil {
		return nil, false, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if inserted == 1 {
		return task, true, nil
	}
	if err := s.db.QueryRow(`SELECT data FROM image_tasks WHERE id=? AND owner_id=?`, imageTaskStorageID(owner, id), owner).Scan(&raw); err != nil {
		return nil, false, err
	}
	var existing map[string]any
	if err := json.Unmarshal([]byte(raw), &existing); err != nil {
		return nil, false, err
	}
	return existing, false, nil
}

func (s *Store) GetImageTaskForOwner(owner, id string) (map[string]any, error) {
	var raw string
	err := s.db.QueryRow(`SELECT data FROM image_tasks WHERE id=? AND owner_id=?`, imageTaskStorageID(owner, id), owner).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		// 兼容早期 Go 版本以原始任务 ID 存储的记录。
		err = s.db.QueryRow(`SELECT data FROM image_tasks WHERE id=? AND owner_id=?`, id, owner).Scan(&raw)
	}
	if err != nil {
		return nil, err
	}
	var task map[string]any
	if err := json.Unmarshal([]byte(raw), &task); err != nil {
		return nil, err
	}
	return task, nil
}

var (
	ErrImageTaskNotFound       = errors.New("image task not found")
	ErrImageTaskResumeNotReady = errors.New("image task is not resumable")
	ErrImageTaskStateChanged   = errors.New("image task state changed")
)

func (s *Store) ClaimImageTaskResume(owner, id, reservationID string) (map[string]any, error) {
	storageID := imageTaskStorageID(owner, id)
	rowID := storageID
	var raw string
	err := s.db.QueryRow(`SELECT data FROM image_tasks WHERE id=? AND owner_id=?`, rowID, owner).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		rowID = id
		err = s.db.QueryRow(`SELECT data FROM image_tasks WHERE id=? AND owner_id=?`, rowID, owner).Scan(&raw)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrImageTaskNotFound
	}
	if err != nil {
		return nil, err
	}
	var task map[string]any
	if err := json.Unmarshal([]byte(raw), &task); err != nil {
		return nil, err
	}
	canResume := imageTaskBool(task["can_resume_poll"])
	if _, exists := task["can_resume_poll"]; !exists {
		canResume = textValue(task["status"]) == "failed" && textValue(task["error_code"]) == "image_poll_timeout" &&
			textValue(task["conversation_id"]) != "" && textValue(task["upstream_account_id"]) != "" &&
			!strings.EqualFold(textValue(task["output_format"]), "svg")
	}
	if !canResume || textValue(task["status"]) != "failed" || textValue(task["error_code"]) != "image_poll_timeout" || textValue(task["conversation_id"]) == "" {
		return nil, ErrImageTaskResumeNotReady
	}
	task["status"] = "running"
	task["pending_count"] = 1
	task["failed_count"] = 0
	task["duration_ms"] = nil
	task["can_resume_poll"] = false
	task["error_code"] = ""
	task["public_error"] = ""
	if reservationID != "" {
		task["quota_reservation_id"] = reservationID
	}
	task["updated_at"] = beijingTimestamp(time.Now())
	encoded, err := imageTaskJSON(task)
	if err != nil {
		return nil, err
	}
	result, err := s.db.Exec(`UPDATE image_tasks SET id=?,updated_at=?,data=? WHERE id=? AND owner_id=? AND data=?`, storageID, task["updated_at"], string(encoded), rowID, owner, raw)
	if err != nil {
		return nil, err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if updated != 1 {
		return nil, ErrImageTaskStateChanged
	}
	return task, nil
}

// GetImageTask 兼容 Go 原型内部按任务 ID 查询的调用方。
func (s *Store) GetImageTask(id string) (map[string]any, error) {
	var raw string
	err := s.db.QueryRow(`SELECT data FROM image_tasks WHERE id=?`, id).Scan(&raw)
	if err == nil {
		var task map[string]any
		if err := json.Unmarshal([]byte(raw), &task); err != nil {
			return nil, err
		}
		return task, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT data FROM image_tasks`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var task map[string]any
		if err := json.Unmarshal([]byte(raw), &task); err != nil {
			continue
		}
		if textValue(task["id"]) == id {
			return task, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, sql.ErrNoRows
}
func (s *Store) ListImageTasks(owner string, ids []string) ([]map[string]any, error) {
	query := `SELECT data FROM image_tasks WHERE owner_id=? ORDER BY updated_at DESC`
	args := []any{owner}
	if len(ids) > 0 {
		query = `SELECT data FROM image_tasks WHERE owner_id=?`
		placeholders := make([]string, 0, len(ids)*2)
		for _, id := range ids {
			placeholders = append(placeholders, "?", "?")
			args = append(args, imageTaskStorageID(owner, id), id)
		}
		query += " AND id IN (" + strings.Join(placeholders, ",") + ") ORDER BY updated_at DESC"
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored := []map[string]any{}
	byID := map[string]map[string]any{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var task map[string]any
		if json.Unmarshal([]byte(raw), &task) == nil {
			stored = append(stored, task)
			byID[textValue(task["id"])] = task
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return stored, nil
	}
	// Python 按请求 ids 的顺序逐项投影，重复 id 也会得到对应结果。
	items := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		if task, ok := byID[id]; ok {
			items = append(items, task)
		}
	}
	return items, nil
}
func (h *Handler) serveImageTasks(w http.ResponseWriter, r *http.Request) {
	owner := ""
	ownerConcurrencyLimit := int64(0)
	if h.authorized(r) {
		owner = "admin"
	} else if item, err := h.store.AuthorizeUserKey(bearerKey(r), "image"); err == nil {
		owner = item.ID
		ownerConcurrencyLimit = item.ConcurrencyLimit
	} else {
		status := http.StatusForbidden
		if errors.Is(err, ErrUserKeyQuotaExhausted) || errors.Is(err, ErrUserKeyImageCooldown) {
			status = http.StatusTooManyRequests
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if r.URL.Path == "/api/image-tasks" && r.Method == http.MethodGet {
		ids := []string{}
		for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
		items, err := h.store.ListImageTasks(owner, ids)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		views := make([]map[string]any, 0, len(items))
		found := map[string]bool{}
		deliveries := make([]imageTaskQuotaDelivery, 0, len(items))
		for _, task := range items {
			view := imageTaskView(task)
			views = append(views, view)
			found[textValue(task["id"])] = true
			results, _ := view["results"].([]any)
			if owner != "admin" && len(results) > 0 {
				reservationID := textValue(task["quota_reservation_id"])
				if reservationID != "" {
					deliveries = append(deliveries, imageTaskQuotaDelivery{
						reservationID: reservationID,
						actualUnits:   int64(len(results)),
						policyCount:   toInt(task["policy_violation_count"], 0),
						reason:        textValue(task["public_error"]),
						requestID:     textValue(task["id"]),
					})
				}
			}
		}
		missing := []string{}
		for _, id := range ids {
			if !found[id] {
				missing = append(missing, id)
			}
		}
		if writeImageTaskJSON(w, http.StatusOK, map[string]any{"items": views, "missing_ids": missing}) {
			for _, delivery := range deliveries {
				markErr := h.store.MarkUserKeyQuotaDelivered(delivery.reservationID, delivery.actualUnits)
				var settleErr error
				if delivery.policyCount > 0 {
					settleErr = h.store.SettleUserKeyQuotaWithPolicyCount(delivery.reservationID, delivery.actualUnits, delivery.policyCount, delivery.reason, delivery.requestID)
				} else {
					settleErr = h.store.SettleUserKeyQuota(delivery.reservationID, delivery.actualUnits)
				}
				if deliveryErr := errors.Join(markErr, settleErr); deliveryErr != nil {
					logging.Errorf("图片任务结果已返回，但交付标记或额度结算失败：%v", deliveryErr)
				}
			}
		}
		return
	}
	if r.URL.Path == "/api/image-tasks/generations" && r.Method == http.MethodPost {
		h.submitImageTask(w, r, owner, ownerConcurrencyLimit, false)
		return
	}
	if r.URL.Path == "/api/image-tasks/edits" && r.Method == http.MethodPost {
		h.submitImageTask(w, r, owner, ownerConcurrencyLimit, true)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/image-tasks/") && strings.HasSuffix(r.URL.Path, "/resume-poll") && r.Method == http.MethodPost {
		userKeyLeaseHandedOff := false
		var releaseUserKeyTask func()
		defer func() {
			if !userKeyLeaseHandedOff && releaseUserKeyTask != nil {
				releaseUserKeyTask()
			}
		}()
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/image-tasks/"), "/resume-poll")
		var input struct {
			ExtraTimeoutSecs *float64 `json:"extra_timeout_secs"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&input); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求内容无效"})
			return
		}
		extraTimeout := 30.0
		if input.ExtraTimeoutSecs != nil {
			extraTimeout = *input.ExtraTimeoutSecs
		}
		if extraTimeout < 5 || extraTimeout > 120 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "extra_timeout_secs 必须在 5 到 120 秒之间"})
			return
		}
		if !h.acquireImageTaskSlot(r.Context()) {
			writeJSON(w, http.StatusRequestTimeout, map[string]string{"code": "request_cancelled", "error": "等待图片任务队列空位时请求已取消"})
			return
		}
		var quotaReservation *QuotaReservation
		if owner != "admin" {
			existing, lookupErr := h.store.GetImageTaskForOwner(owner, id)
			if lookupErr != nil {
				h.releaseImageTaskSlot()
				if errors.Is(lookupErr, sql.ErrNoRows) {
					writeJSON(w, http.StatusNotFound, map[string]string{"error": "任务不存在"})
				} else {
					writeStoreError(w, lookupErr)
				}
				return
			}
			modelAllowed, modelErr := h.store.UserAPIModelAllowed(textValue(existing["model"]), "image")
			if modelErr != nil {
				h.releaseImageTaskSlot()
				writeStoreError(w, modelErr)
				return
			}
			if !modelAllowed {
				h.releaseImageTaskSlot()
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "不支持该模型！"})
				return
			}
			canResume := imageTaskBool(existing["can_resume_poll"])
			if _, exists := existing["can_resume_poll"]; !exists {
				canResume = textValue(existing["status"]) == "failed" && textValue(existing["error_code"]) == "image_poll_timeout" &&
					textValue(existing["conversation_id"]) != "" && textValue(existing["upstream_account_id"]) != "" &&
					!strings.EqualFold(textValue(existing["output_format"]), "svg")
			}
			if !canResume || textValue(existing["status"]) != "failed" || textValue(existing["error_code"]) != "image_poll_timeout" || textValue(existing["conversation_id"]) == "" {
				h.releaseImageTaskSlot()
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "任务当前不支持继续轮询"})
				return
			}
			var allowed bool
			releaseUserKeyTask, allowed = h.store.TryAcquireUserKeyConcurrency(owner, ownerConcurrencyLimit)
			if !allowed {
				h.releaseImageTaskSlot()
				writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": ErrUserKeyConcurrencyLimit.Error()})
				return
			}
			requested := max(1, toInt(existing["requested_count"], 1))
			remaining := max(0, requested-len(imageTaskResults(existing, requested)))
			if remaining > 0 {
				var reserveErr error
				quotaReservation, reserveErr = h.store.ReserveUserKeyQuota(owner, "image", int64(remaining))
				if reserveErr != nil {
					h.releaseImageTaskSlot()
					status := http.StatusTooManyRequests
					if !errors.Is(reserveErr, ErrUserKeyQuotaExhausted) && !errors.Is(reserveErr, ErrUserKeyImageCooldown) {
						status = http.StatusInternalServerError
					}
					writeJSON(w, status, map[string]string{"error": reserveErr.Error()})
					return
				}
			}
		}
		reservationID := ""
		if quotaReservation != nil {
			reservationID = quotaReservation.ID
		}
		task, err := h.store.ClaimImageTaskResume(owner, id, reservationID)
		if err != nil {
			h.releaseImageTaskSlot()
			if quotaReservation != nil {
				_ = h.store.ReleaseUserKeyQuota(quotaReservation.ID)
			}
			switch {
			case errors.Is(err, ErrImageTaskNotFound):
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "任务不存在"})
			case errors.Is(err, ErrImageTaskResumeNotReady):
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "任务当前不支持继续轮询"})
			case errors.Is(err, ErrImageTaskStateChanged):
				writeJSON(w, http.StatusConflict, map[string]string{"error": "任务状态已变化，请刷新后重试"})
			default:
				writeStoreError(w, err)
			}
			return
		}
		responseView := imageTaskView(task)
		userKeyLeaseHandedOff = true
		h.enqueueImageTask(func() {
			defer h.releaseImageTaskSlot()
			h.runResumeImageTask(task, time.Duration(extraTimeout*float64(time.Second)), releaseUserKeyTask)
		})
		writeJSON(w, http.StatusOK, responseView)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
}

type imageTaskQuotaDelivery struct {
	reservationID string
	actualUnits   int64
	policyCount   int
	reason        string
	requestID     string
}

func writeImageTaskJSON(w http.ResponseWriter, status int, value any) bool {
	encoded, err := json.Marshal(value)
	if err != nil {
		writeStoreError(w, err)
		return false
	}
	encoded = append(encoded, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	written, err := w.Write(encoded)
	return err == nil && written == len(encoded)
}

func (h *Handler) acquireImageTaskSlot(ctx context.Context) bool {
	for {
		h.imageTaskSlotMu.Lock()
		limit := imageTaskWorkersSetting(h.store) + imageTaskQueueSizeSetting(h.store)
		if h.imageTaskSlotUsed < limit {
			h.imageTaskSlotUsed++
			h.imageTaskSlotMu.Unlock()
			return true
		}
		changed := h.imageTaskSlotChanged
		h.imageTaskSlotMu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

func (h *Handler) releaseImageTaskSlot() {
	h.imageTaskSlotMu.Lock()
	if h.imageTaskSlotUsed > 0 {
		h.imageTaskSlotUsed--
	}
	close(h.imageTaskSlotChanged)
	h.imageTaskSlotChanged = make(chan struct{})
	h.imageTaskSlotMu.Unlock()
}

func imageTaskView(task map[string]any) map[string]any {
	requested := max(1, toInt(task["requested_count"], toInt(task["n"], 1)))
	results := imageTaskResults(task, requested)
	succeeded := len(results)
	status := imageTaskStatus(task, succeeded, requested)
	terminal := status != "queued" && status != "running"
	failed := 0
	if terminal && status != "text_review" {
		failed = max(0, requested-succeeded)
	}
	pending := 0
	if !terminal {
		pending = max(0, requested-succeeded)
	}
	durationMS := imageTaskNullableNonNegativeInt(task["duration_ms"])
	elapsedMS := imageTaskElapsedMS(task, status, durationMS)
	stageCode, stageLabel := imageTaskStage(task, status)
	mode := "generate"
	if strings.EqualFold(textValue(task["mode"]), "edit") {
		mode = "edit"
	}
	outputFormat := strings.ToLower(textValue(task["output_format"]))
	if outputFormat == "" {
		outputFormat = "png"
	}
	canResumePoll := imageTaskBool(task["can_resume_poll"])
	if _, exists := task["can_resume_poll"]; !exists {
		// 兼容旧 Go 任务：仅缺字段时按同一可恢复条件补齐。
		canResumePoll = status == "failed" && textValue(task["error_code"]) == "image_poll_timeout" &&
			textValue(task["conversation_id"]) != "" && textValue(task["upstream_account_id"]) != "" &&
			!strings.EqualFold(textValue(task["output_format"]), "svg")
	}
	return map[string]any{
		"id": task["id"], "status": status, "terminal": terminal, "mode": mode,
		"model": fallbackText(textValue(task["model"]), "gpt-image-2"), "size": textValue(task["size"]),
		"quality": fallbackText(textValue(task["quality"]), "auto"), "output_format": outputFormat,
		"frame_count":       imageTaskNullablePositiveInt(task["frame_count"]),
		"frame_duration_ms": imageTaskNullablePositiveInt(task["frame_duration_ms"]),
		"stage_code":        stageCode, "stage_label": stageLabel,
		"created_at": textValue(task["created_at"]), "updated_at": textValue(task["updated_at"]),
		"requested_count": requested, "succeeded_count": succeeded, "failed_count": failed,
		"pending_count": pending, "duration_ms": durationMS, "elapsed_ms": elapsedMS,
		"error_code":   textValue(task["error_code"]),
		"public_error": fallbackText(textValue(task["public_error"]), textValue(task["error"])),
		"results":      results, "actions": map[string]any{"resume_poll": canResumePoll && status == "failed"},
	}
}

func imageTaskResults(task map[string]any, requested int) []any {
	raw := anySlice(task["results"])
	if raw == nil {
		raw = anySlice(task["data"])
	}
	results := make([]any, 0, min(len(raw), requested))
	for _, value := range raw {
		item, ok := value.(map[string]any)
		if !ok {
			continue
		}
		url := textValue(item["url"])
		b64 := textValue(item["b64_json"])
		if url == "" && b64 == "" {
			continue
		}
		results = append(results, map[string]any{
			"url": url, "path": textValue(item["path"]), "b64_json": b64,
			"revised_prompt": textValue(item["revised_prompt"]),
			"width":          imageTaskNullablePositiveInt(item["width"]),
			"height":         imageTaskNullablePositiveInt(item["height"]),
		})
		if len(results) >= requested {
			break
		}
	}
	return results
}

func imageTaskStatus(task map[string]any, succeeded, requested int) string {
	raw := strings.ToLower(strings.TrimSpace(textValue(task["status"])))
	if raw == "queued" || raw == "running" {
		return raw
	}
	if raw == "success" || raw == "completed" || raw == "partial_success" {
		if succeeded >= requested {
			return "success"
		}
		if succeeded > 0 {
			return "partial_success"
		}
		return "failed"
	}
	statusCode := imageTaskInt(task["status_code"], 0)
	errorCode := strings.ToLower(textValue(task["error_code"]))
	if raw == "text_review" || statusCode == 400 || errorCode == "upstream_text_reply" || errorCode == "content_policy_violation" {
		return "text_review"
	}
	return "failed"
}

func imageTaskStage(task map[string]any, status string) (string, string) {
	terminalLabels := map[string]string{"success": "成功", "partial_success": "部分成功", "failed": "失败", "text_review": "文本"}
	if label, ok := terminalLabels[status]; ok {
		return status, label
	}
	progress := imageTaskProgressStage(fallbackText(textValue(task["progress"]), textValue(task["stage_code"])))
	if label, ok := imageTaskStageLabels[progress]; ok {
		return progress, label
	}
	if progress == "" {
		progress = status
	}
	return progress, imageTaskStageLabels[status]
}

func imageTaskProgressStage(value string) string {
	stage := strings.TrimSpace(value)
	switch stage {
	case "image_uploading", "uploading":
		return "uploading"
	case "image_bootstrapping", "bootstrapping":
		return "bootstrapping"
	case "image_getting_token", "getting_token":
		return "getting_token"
	case "image_preparing_conversation", "preparing_conversation":
		return "preparing_conversation"
	case "image_starting_generation", "starting_generation":
		return "starting_generation"
	case "image_generating", "generating":
		return "generating"
	case "image_stream_resolve_start", "stream_resolve_start":
		return "image_stream_resolve_start"
	case "receiving_image", "image_receiving_image":
		return "receiving_image"
	case "getting_account", "image_getting_account", "account_lookup", "image_account_lookup":
		return "getting_account"
	case "egress_waiting":
		return "image_egress_waiting"
	case "egress_ready":
		return "image_egress_ready"
	}
	return stage
}

func imageTaskElapsedMS(task map[string]any, status string, durationMS any) any {
	if status != "queued" && status != "running" {
		return durationMS
	}
	baseKey := "started_ts"
	if status == "queued" {
		baseKey = "created_ts"
	}
	base, ok := imageTaskTimestamp(task[baseKey])
	if !ok {
		return nil
	}
	return max(0, int((float64(time.Now().UnixNano())/1e9-base)*1000))
}

func imageTaskTimestamp(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, typed > 0
	case float32:
		return float64(typed), typed > 0
	case int:
		return float64(typed), typed > 0
	case int64:
		return float64(typed), typed > 0
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil && parsed > 0
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, err == nil && parsed > 0
	default:
		return 0, false
	}
}

func imageTaskInt(value any, fallback int) int {
	if text, ok := value.(string); ok {
		text = strings.TrimSpace(text)
		if parsed, err := strconv.ParseFloat(text, 64); err == nil {
			return int(parsed)
		}
		return fallback
	}
	return toInt(value, fallback)
}
func imageTaskNullableNonNegativeInt(value any) any {
	if value == nil || textValue(value) == "" {
		return nil
	}
	if _, ok := value.(bool); ok {
		return nil
	}
	parsed := imageTaskInt(value, -1)
	if parsed < 0 {
		return nil
	}
	return parsed
}

func imageTaskNullablePositiveInt(value any) any {
	if value == nil || textValue(value) == "" {
		return nil
	}
	if _, ok := value.(bool); ok {
		return nil
	}
	parsed := imageTaskInt(value, 0)
	if parsed <= 0 {
		return nil
	}
	return parsed
}

func imageTaskBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case float64:
		return typed == 1
	case int:
		return typed == 1
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "1", "true", "yes", "on", "是":
			return true
		}
	}
	return false
}
func mustParseTime(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Now()
	}
	return parsed
}
