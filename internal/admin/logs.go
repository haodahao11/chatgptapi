package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type activeCall struct {
	ID, StartedAt, Endpoint, Model, KeyID, KeyName, Status string
	UpdatedAt                                              string
}

type callRecordProjection struct {
	ID             string
	CreatedAt      string
	RecordType     string
	Outcome        string
	Endpoint       string
	Model          string
	AccountEmail   string
	Business       string
	ConversationID string
	StartedAt      string
	Day            string
	SearchText     string
}

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func callRecordProjectionDay(value string) string {
	if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value)); err == nil {
		return parsed.In(beijingTime).Format("2006-01-02")
	}
	if len(value) >= 10 {
		return value[:10]
	}
	return ""
}

func callRecordSearchValue(data map[string]any, key string) string {
	if value := textValue(data[key]); value != "" {
		return value
	}
	if detail, ok := data["detail"].(map[string]any); ok {
		return textValue(detail[key])
	}
	return ""
}

func buildCallRecordSearchText(data map[string]any, id string) string {
	keys := []string{
		"id", "time", "type", "summary", "endpoint", "model", "status", "key_id", "key_name",
		"account_email", "conversation_id", "request_text", "request_text_full", "error",
		"public_error", "error_code", "reason", "stage",
	}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		value := callRecordSearchValue(data, key)
		if value == "" && key == "id" {
			value = id
		}
		if value != "" {
			parts = append(parts, value)
		}
	}
	return strings.ToLower(strings.Join(parts, " "))
}

func buildCallRecordProjection(data map[string]any, id, createdAt string) callRecordProjection {
	started := textValue(data["started_at"])
	if started == "" {
		started = createdAt
	}
	return callRecordProjection{
		ID: id, CreatedAt: createdAt,
		RecordType: fallbackText(textValue(data["type"]), "call"),
		Outcome:    fallbackText(textValue(data["outcome"]), "unknown"),
		Endpoint:   textValue(data["endpoint"]), Model: textValue(data["model"]),
		AccountEmail: textValue(data["account_email"]), Business: fallbackText(textValue(data["business"]), "other"),
		ConversationID: textValue(data["conversation_id"]), StartedAt: started,
		Day: callRecordProjectionDay(started), SearchText: buildCallRecordSearchText(data, id),
	}
}

func upsertCallRecordProjection(ctx context.Context, execer sqlExecer, item callRecordProjection) error {
	_, err := execer.ExecContext(ctx, `INSERT INTO call_record_projection(id,created_at,record_type,outcome,endpoint,model,account_email,business,conversation_id,started_at,day,search_text) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET created_at=excluded.created_at,record_type=excluded.record_type,outcome=excluded.outcome,endpoint=excluded.endpoint,model=excluded.model,account_email=excluded.account_email,business=excluded.business,conversation_id=excluded.conversation_id,started_at=excluded.started_at,day=excluded.day,search_text=excluded.search_text`, item.ID, item.CreatedAt, item.RecordType, item.Outcome, item.Endpoint, item.Model, item.AccountEmail, item.Business, item.ConversationID, item.StartedAt, item.Day, item.SearchText)
	return err
}

func syncCallRecordProjection(db *sql.DB) error {
	const batchSize = 500
	var lastRowID int64
	for {
		rows, err := db.Query(`SELECT c.rowid,c.id,c.created_at,c.data
			FROM call_records c
			LEFT JOIN call_record_projection p ON p.id=c.id
			WHERE c.rowid>? AND (p.id IS NULL OR p.search_text='')
			ORDER BY c.rowid ASC LIMIT ?`, lastRowID, batchSize)
		if err != nil {
			return err
		}
		items := make([]callRecordProjection, 0, batchSize)
		nextRowID := lastRowID
		for rows.Next() {
			var rowID int64
			var id, created, raw string
			if err := rows.Scan(&rowID, &id, &created, &raw); err != nil {
				_ = rows.Close()
				return err
			}
			nextRowID = rowID
			var data map[string]any
			if json.Unmarshal([]byte(raw), &data) != nil {
				continue
			}
			ensureCallProjection(data)
			items = append(items, buildCallRecordProjection(data, id, created))
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if nextRowID == lastRowID {
			return nil
		}
		lastRowID = nextRowID
		if len(items) == 0 {
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		for _, item := range items {
			if err := upsertCallRecordProjection(context.Background(), tx, item); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
}

const callLogCacheTTL = 10 * time.Second
const callLogCacheMaxEntries = 8
const callLogCacheMaxBody = 256 * 1024

func (s *Store) getCallLogCache(key string) ([]byte, bool) {
	if s == nil || key == "" {
		return nil, false
	}
	s.callLogCacheMu.Lock()
	defer s.callLogCacheMu.Unlock()
	entry, ok := s.callLogCache[key]
	if !ok || entry.version != s.callLogCacheVersion || time.Since(entry.createdAt) > callLogCacheTTL {
		if ok {
			delete(s.callLogCache, key)
		}
		return nil, false
	}
	return entry.body, true
}

func (s *Store) setCallLogCache(key string, body []byte) {
	if s == nil || key == "" || len(body) == 0 || len(body) > callLogCacheMaxBody {
		return
	}
	s.callLogCacheMu.Lock()
	defer s.callLogCacheMu.Unlock()
	if s.callLogCache == nil || len(s.callLogCache) >= callLogCacheMaxEntries {
		s.callLogCache = make(map[string]callLogCacheEntry, callLogCacheMaxEntries)
	}
	s.callLogCache[key] = callLogCacheEntry{version: s.callLogCacheVersion, createdAt: time.Now(), body: append([]byte(nil), body...)}
}

func (s *Store) invalidateCallLogCache() {
	if s == nil {
		return
	}
	s.callLogCacheMu.Lock()
	s.callLogCacheVersion++
	s.callLogCache = nil
	s.callLogCacheMu.Unlock()
}

func (s *Store) RecordCall(data map[string]any) error {
	id := textValue(data["id"])
	if id == "" {
		id = newID("call_")
	}
	started := textValue(data["started_at"])
	if started == "" {
		started = beijingTimestamp(time.Now())
	}
	data["id"] = id
	data["started_at"] = started
	if textValue(data["ended_at"]) == "" {
		data["ended_at"] = beijingTimestamp(time.Now())
	}
	if _, ok := data["duration_ms"]; !ok {
		data["duration_ms"] = 0
	}
	s.normalizeLegacyUserKeyLogName(data)
	ensureCallProjection(data)
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO call_records(id,created_at,data) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, id, started, string(encoded)); err != nil {
		return err
	}
	if err := upsertCallRecordProjection(context.Background(), tx, buildCallRecordProjection(data, id, started)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateCallLogCache()
	return nil
}

func ensureCallProjection(data map[string]any) {
	if textValue(data["role"]) == "user" && (textValue(data["key_name"]) == "" || textValue(data["key_name"]) == textValue(data["key_id"])) {
		data["key_name"] = "用户密钥"
	}
	outcome := NormalizeCallOutcome(toInt(data["status_code"], 0), textValue(data["outcome"]), fallbackText(textValue(data["error_code"]), textValue(data["failure_code"])))
	if outcome == "" {
		outcome = "unknown"
	}
	data["outcome"] = outcome
	statusLabel, statusTone := "记录", "muted"
	switch outcome {
	case "success":
		statusLabel, statusTone = "成功", "success"
	case "failed", "error", "fail":
		statusLabel, statusTone = "失败", "danger"
	case "rate_limited":
		statusLabel, statusTone = "限流", "warning"
	case "text_review":
		statusLabel, statusTone = "文本", "warning"
	case "client_canceled":
		statusLabel, statusTone = "客户端取消", "muted"
	case "generated_but_delivery_failed":
		statusLabel, statusTone = "生成成功，响应交付失败", "warning"
	case "partial_success":
		statusLabel, statusTone = "部分成功", "warning"
	case "running":
		statusLabel, statusTone = "运行中", "info"
	}
	if textValue(data["display_status"]) == "" {
		data["display_status"] = statusLabel
	}
	if textValue(data["time"]) == "" {
		data["time"] = data["started_at"]
	}
	if textValue(data["type"]) == "" {
		data["type"] = "call"
	}
	duration := toInt(data["duration_ms"], 0)
	if textValue(data["summary"]) == "" && textValue(data["public_error"]) != "" {
		data["summary"] = textValue(data["public_error"])
	}
	business := callBusinessKind(data)
	if business == "" {
		business = fallbackText(textValue(data["business"]), "other")
	}
	data["business"] = business
	if business == "account" {
		if displayStatus := normalizeLogAccountStatus(textValue(data["status"])); displayStatus != "" {
			data["display_status"] = displayStatus
		}
	}
	requestedCount := toInt(data["image_requested_count"], 0)
	if requestedCount == 0 {
		if requestMeta, ok := data["request_meta"].(map[string]any); ok {
			requestedCount = toInt(requestMeta["n"], 0)
		}
	}
	succeededCount := toInt(data["image_succeeded_count"], 0)
	if succeededCount == 0 {
		succeededCount = len(callImageURLs(data))
		if succeededCount == 0 {
			succeededCount = len(anySlice(data["result_images"]))
		}
	}
	if strings.HasPrefix(business, "image_") || requestedCount > 0 {
		if requestedCount == 0 && succeededCount > 0 {
			requestedCount = succeededCount
		}
		data["image_requested_count"] = requestedCount
		data["image_succeeded_count"] = succeededCount
		data["image_failed_count"] = max(0, requestedCount-succeededCount)
		resultStatus := "failed"
		if succeededCount > 0 && succeededCount < requestedCount {
			resultStatus = "partial_success"
		} else if requestedCount > 0 && succeededCount >= requestedCount {
			resultStatus = "success"
		}
		if textValue(data["image_result_status"]) == "" {
			data["image_result_status"] = resultStatus
		}
	}
	// 日志列表只加载调用摘要，前端缩略图使用 preview_image_url；
	// 详情仍保留完整 image_urls，避免列表为每条记录重复解析图片数组。
	if textValue(data["preview_image_url"]) == "" {
		if urls := callImageURLs(data); len(urls) > 0 {
			data["preview_image_url"] = urls[0]
		}
	}
	presentation, _ := data["presentation"].(map[string]any)
	if presentation == nil {
		presentation = map[string]any{}
	}
	request, _ := presentation["request"].(map[string]any)
	if request == nil {
		request = map[string]any{}
	}
	kindLabels := map[string]string{"image_generation": "文生图", "image_edit": "图生图", "image_chat": "对话生图", "chat": "对话", "responses": "响应", "messages": "消息", "search": "搜索", "file": "文件", "account": "账号操作"}
	requestKind := kindLabels[business]
	if textValue(data["type"]) == "account" {
		requestKind = ""
	} else if requestKind == "" {
		requestKind = logTypeLabel(textValue(data["type"]))
	}
	request["kind"] = requestKind
	request["primary"] = fallbackText(textValue(data["model"]), logTypeLabel(textValue(data["type"])))
	request["secondary"] = textValue(data["endpoint"])
	requestMeta, _ := data["request_meta"].(map[string]any)
	parameters := make([]string, 0, 3)
	for _, item := range []struct{ key, label string }{{"size", "请求"}, {"quality", "质量"}, {"response_format", "返回"}} {
		if value := textValue(requestMeta[item.key]); value != "" {
			parameters = append(parameters, item.label+" "+value)
		}
	}
	request["parameters"] = strings.Join(parameters, " · ")
	presentation["request"] = request
	execution, _ := presentation["execution"].(map[string]any)
	if execution == nil {
		execution = map[string]any{}
	}
	requested := toInt(data["image_requested_count"], 0)
	attempts := anySlice(data["attempts"])
	attemptCount := len(attempts)
	if attemptCount == 0 {
		attemptCount = toInt(data["attempt_count"], 0)
	}
	attemptSwitches := 0
	for _, rawAttempt := range attempts {
		if attempt, ok := rawAttempt.(map[string]any); ok && imageTaskBool(attempt["switched_account"]) {
			attemptSwitches++
		}
	}
	switchCount := max(attemptSwitches, toInt(data["switch_count"], 0))
	data["attempt_count"] = attemptCount
	data["switch_count"] = switchCount
	caller := fallbackText(textValue(data["key_name"]), textValue(data["key_id"]))
	if requested > 0 || strings.HasPrefix(business, "image_") {
		parts := make([]string, 0, 2)
		if requested > 0 {
			parts = append(parts, fmt.Sprintf("%d 个任务", requested))
		}
		if attemptCount > 0 {
			parts = append(parts, fmt.Sprintf("%d 次尝试", attemptCount))
		}
		execution["primary"] = strings.Join(parts, " · ")
		execution["secondary"] = maskLogKey(caller)
	} else {
		execution["primary"] = fallbackText(caller, "-")
		execution["secondary"] = ""
	}
	presentation["execution"] = execution
	if business == "account" {
		displayStatus := textValue(data["display_status"])
		if displayStatus == "" {
			displayStatus = statusLabel
		}
		tones := map[string]string{"正常": "success", "异常": "danger", "限流": "warning", "禁用": "muted"}
		statusLabel, statusTone = displayStatus, fallbackText(tones[displayStatus], "muted")
	}
	presentation["status"] = map[string]any{"label": statusLabel, "tone": statusTone}
	result, _ := presentation["result"].(map[string]any)
	if result == nil {
		result = map[string]any{}
	}
	resultText := logResultText(data, outcome, business, requested, toInt(data["image_succeeded_count"], 0))
	result["text"] = resultText
	result["diagnostics"] = logResultDiagnostics(data, outcome)
	result["resolution"] = fallbackText(textValue(result["resolution"]), imageResolution(data))
	presentation["result"] = result
	presentation["summary_text"] = fallbackText(textValue(presentation["summary_text"]), textValue(data["summary"]))
	durationTone := "success"
	if outcome == "failed" {
		durationTone = "danger"
	} else if duration >= 60000 {
		durationTone = "warning"
	}
	presentation["duration"] = map[string]any{"text": formatDuration(duration), "breakdown": durationBreakdown(data), "tone": durationTone}
	presentation["is_failure"] = outcome == "failed"
	data["presentation"] = presentation
	data["recovered_after_switch"] = switchCount > 0 && (outcome == "success" || outcome == "partial_success")
}

func callImageURLs(data map[string]any) []string {
	urls := []string{}
	seen := map[string]bool{}
	appendURL := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			return
		}
		if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "/images/") || strings.HasPrefix(value, "/image-thumbnails/") {
			seen[value] = true
			urls = append(urls, value)
		}
	}
	for _, key := range []string{"image_urls", "urls", "result_urls", "_image_urls", "data"} {
		switch values := data[key].(type) {
		case []string:
			for _, value := range values {
				appendURL(value)
			}
		case []any:
			for _, raw := range values {
				if item, ok := raw.(map[string]any); ok {
					appendURL(textValue(item["url"]))
				} else {
					appendURL(textValue(raw))
				}
			}
		}
	}
	return urls
}
func callBusinessKind(data map[string]any) string {
	logType := strings.ToLower(textValue(data["type"]))
	endpoint := strings.ToLower(strings.TrimRight(strings.TrimSpace(textValue(data["endpoint"])), "/"))
	model := strings.ToLower(textValue(data["model"]))
	if logType == "account" {
		return "account"
	}
	switch {
	case strings.HasSuffix(endpoint, "/images/generations"):
		return "image_generation"
	case strings.HasSuffix(endpoint, "/images/edits"):
		return "image_edit"
	case imageTaskBool(data["image_request"]):
		return "image_chat"
	case strings.HasSuffix(endpoint, "/chat/completions"):
		if strings.Contains(model, "image") {
			return "image_chat"
		}
		return "chat"
	case strings.HasSuffix(endpoint, "/responses"):
		return "responses"
	case strings.HasSuffix(endpoint, "/messages"):
		return "messages"
	case strings.Contains(endpoint, "search"):
		return "search"
	case strings.Contains(endpoint, "file"):
		return "file"
	}
	return ""
}
func logResultText(data map[string]any, outcome, business string, requested, succeeded int) string {
	publicError := textValue(data["public_error"])
	summaryText := textValue(data["summary"])
	if outcome == "partial_success" {
		return fmt.Sprintf("生成 %d/%d 张图片", succeeded, requested)
	}
	if outcome == "text_review" {
		return "上游返回文本"
	}
	if outcome == "client_canceled" {
		return "客户端已取消"
	}
	if outcome == "generated_but_delivery_failed" {
		if publicError != "" {
			return "图片已生成，响应交付失败：" + publicError
		}
		return "图片已生成，响应交付失败"
	}
	if outcome == "failed" || outcome == "rate_limited" || outcome == "error" || outcome == "fail" {
		if publicError != "" {
			return publicError
		}
		if label := imageFailureLabel(textValue(data["error_code"])); label != "" {
			return label
		}
		if summaryText != "" {
			return summaryText
		}
		return "调用失败"
	}
	if succeeded > 0 {
		if requested > 1 {
			return fmt.Sprintf("生成 %d/%d 张图片", succeeded, requested)
		}
		return fmt.Sprintf("生成 %d 张图片", succeeded)
	}
	if outcome == "success" {
		switch business {
		case "image_generation", "image_edit", "image_chat":
			return "图片生成完成"
		case "search":
			return "搜索完成"
		case "chat", "responses", "messages":
			return "文本响应完成"
		case "account":
			return fallbackText(summaryText, "账号操作完成")
		default:
			return "调用完成"
		}
	}
	if summaryText != "" {
		return summaryText
	}
	if publicError != "" {
		return publicError
	}
	return "调用完成"
}

func logResultDiagnostics(data map[string]any, outcome string) string {
	if outcome != "failed" && outcome != "rate_limited" && outcome != "error" && outcome != "fail" && outcome != "generated_but_delivery_failed" {
		return ""
	}
	parts := make([]string, 0, 2)
	if statusCode := toInt(data["status_code"], 0); statusCode > 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", statusCode))
	}
	if errorCode := textValue(data["error_code"]); errorCode != "" {
		parts = append(parts, errorCode)
	}
	return strings.Join(parts, " · ")
}

func imageFailureLabel(code string) string {
	labels := map[string]string{
		"upstream_error": "上游请求失败", "internal_error": "内部处理异常", "upstream_unavailable": "上游服务暂不可用",
		"upstream_connection_failed": "无法连接上游", "upstream_connection_timeout": "上游连接超时",
		"upstream_forbidden":    "上游拒绝访问",
		"upstream_rate_limited": "上游服务限流", "image_poll_timeout": "等待图片结果超时",
		"image_stream_timeout": "上游图片流超时", "image_stream_interrupted": "上游图片流中断",
		"image_tool_error": "图片工具异常", "image_quota_exhausted": "图片额度已用尽",
		"file_upload_throttled": "参考图上传受限", "auth_invalid": "账号登录态失效",
		"content_policy_violation": "内容安全策略拒绝", "invalid_image_input": "图片输入无效",
		"upstream_text_reply": "上游仅返回文本", "no_image_generated": "未生成图片",
		"unsupported_model": "模型不支持生图", "image_download_failed": "图片下载失败",
		"image_output_format_mismatch": "图片输出格式不匹配", "task_interrupted": "图片任务被中断",
		"no_available_account": "暂无可用账号", "insufficient_quota": "图片额度不足",
	}
	return labels[strings.ToLower(strings.TrimSpace(code))]
}

func normalizeLogAccountStatus(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	aliases := map[string]string{
		"正常": "正常", "normal": "正常", "ready": "正常", "success": "正常", "completed": "正常", "complete": "正常", "done": "正常",
		"限流": "限流", "limited": "限流", "rate_limited": "限流", "cooling": "限流", "backoff": "限流",
		"异常": "异常", "abnormal": "异常", "invalid": "异常", "error": "异常", "failed": "异常", "fail": "异常", "incomplete": "异常",
		"禁用": "禁用", "disabled": "禁用",
	}
	if mapped, ok := aliases[normalized]; ok {
		return mapped
	}
	return strings.TrimSpace(value)
}
func fallbackText(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

func logTypeLabel(logType string) string {
	switch strings.TrimSpace(logType) {
	case "call":
		return "调用日志"
	case "account":
		return "账号日志"
	default:
		return fallbackText(strings.TrimSpace(logType), "日志")
	}
}

func compactDurationNumber(value float64, digits int) string {
	text := strconv.FormatFloat(value, 'f', digits, 64)
	text = strings.TrimRight(text, "0")
	return strings.TrimRight(text, ".")
}

func formatDuration(milliseconds int) string {
	if milliseconds < 0 {
		milliseconds = 0
	}
	if milliseconds < 1000 {
		return fmt.Sprintf("%dms", milliseconds)
	}
	if milliseconds < 10000 {
		return compactDurationNumber(float64(milliseconds)/1000, 2) + "s"
	}
	if milliseconds < 60000 {
		return compactDurationNumber(float64(milliseconds)/1000, 1) + "s"
	}
	return compactDurationNumber(float64(milliseconds)/60000, 1) + "m"
}

func durationBreakdown(data map[string]any) string {
	type attemptDuration struct {
		attempt int
		ms      int
	}
	attemptsBySlot := map[int][]attemptDuration{}
	slotCount := map[int]struct{}{}
	for _, raw := range anySlice(data["attempts"]) {
		attempt, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		slot := max(1, toInt(attempt["slot"], 1))
		slotCount[slot] = struct{}{}
		if duration := toInt(attempt["duration_ms"], 0); duration > 0 {
			attemptsBySlot[slot] = append(attemptsBySlot[slot], attemptDuration{
				attempt: max(1, toInt(attempt["attempt"], 1)),
				ms:      duration,
			})
		}
	}
	retrySlots := make([]int, 0, len(attemptsBySlot))
	for slot, values := range attemptsBySlot {
		if len(values) > 1 {
			retrySlots = append(retrySlots, slot)
		}
	}
	if len(retrySlots) == 0 {
		return ""
	}
	sort.Ints(retrySlots)
	parts := make([]string, 0, len(retrySlots))
	for _, slot := range retrySlots {
		values := attemptsBySlot[slot]
		sort.SliceStable(values, func(i, j int) bool { return values[i].attempt < values[j].attempt })
		durations := make([]string, 0, len(values))
		for _, value := range values {
			durations = append(durations, formatDuration(value.ms))
		}
		part := strings.Join(durations, " + ")
		if len(slotCount) > 1 {
			part = fmt.Sprintf("图 %d：%s", slot, part)
		}
		parts = append(parts, part)
	}
	return "(" + strings.Join(parts, "；") + ")"
}

func imageResolution(data map[string]any) string {
	for _, key := range []string{"result_images", "image_results"} {
		items := anySlice(data[key])
		if len(items) == 0 {
			continue
		}
		parts := make([]string, 0, len(items))
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			width, height := toInt(item["width"], 0), toInt(item["height"], 0)
			if width > 0 && height > 0 {
				parts = append(parts, fmt.Sprintf("%d×%d", width, height))
			} else {
				parts = append(parts, "未知")
			}
		}
		return strings.Join(parts, " / ")
	}
	width, height := toInt(data["width"], 0), toInt(data["height"], 0)
	if width > 0 && height > 0 {
		return fmt.Sprintf("%d×%d", width, height)
	}
	return ""
}
func (s *Store) getCallRecord(id string) (map[string]any, error) {
	var raw string
	if err := s.db.QueryRow(`SELECT data FROM call_records WHERE id=?`, id).Scan(&raw); err != nil {
		return nil, err
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil, err
	}
	s.normalizeLegacyUserKeyLogName(data)
	ensureCallProjection(data)
	return data, nil
}

func (s *Store) deleteCallRecords(ctx context.Context, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	// 与 Python 仓储一致，先去空并去重；再按小批量 IN 删除，减少逐条 SQL 往返。
	uniqueIDs := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	const batchSize = 500 // 低于常见 SQLite 参数上限，兼顾较长批量删除。
	removed := int64(0)
	for start := 0; start < len(uniqueIDs); start += batchSize {
		end := min(start+batchSize, len(uniqueIDs))
		placeholders := strings.TrimSuffix(strings.Repeat("?,", end-start), ",")
		args := make([]any, end-start)
		for index, id := range uniqueIDs[start:end] {
			args[index] = id
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM call_records WHERE id IN (`+placeholders+`)`, args...)
		if err != nil {
			return 0, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		removed += count
		if _, err := tx.ExecContext(ctx, `DELETE FROM call_record_projection WHERE id IN (`+placeholders+`)`, args...); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.invalidateCallLogCache()
	return int(removed), nil
}

// cleanupCallRecords 固定扫描上界，分批处理；不持有查询游标等待唯一的 SQLite 连接。
func (s *Store) cleanupCallRecords(ctx context.Context, cutoff time.Time, execute bool) (int, int64, error) {
	var upperBound int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid),0) FROM call_records`).Scan(&upperBound); err != nil {
		return 0, 0, err
	}
	const batchSize = 256
	type expiredRecord struct {
		id, created string
		dataBytes   int64
	}
	removed := 0
	var removedBytes int64
	var cursor int64
	for cursor < upperBound {
		// 清理只需要记录大小，不把可能很大的 JSON 正文从 SQLite 复制到 Go 堆。
		rows, err := s.db.QueryContext(ctx, `SELECT rowid,id,created_at,length(CAST(data AS BLOB)) FROM call_records WHERE rowid>? AND rowid<=? ORDER BY rowid LIMIT ?`, cursor, upperBound, batchSize)
		if err != nil {
			return removed, removedBytes, err
		}
		expired := make([]expiredRecord, 0, batchSize)
		count := 0
		for rows.Next() {
			var item expiredRecord
			var rowID int64
			if err := rows.Scan(&rowID, &item.id, &item.created, &item.dataBytes); err != nil {
				_ = rows.Close()
				return removed, removedBytes, err
			}
			cursor = rowID
			count++
			created, err := time.Parse(time.RFC3339Nano, item.created)
			if err == nil && created.Before(cutoff) {
				expired = append(expired, item)
			}
		}
		readErr := rows.Err()
		closeErr := rows.Close()
		if readErr != nil {
			return removed, removedBytes, readErr
		}
		if closeErr != nil {
			return removed, removedBytes, closeErr
		}
		if !execute {
			removed += len(expired)
			for _, item := range expired {
				removedBytes += item.dataBytes
			}
		} else if len(expired) > 0 {
			batchRemoved, batchBytes, err := func() (int, int64, error) {
				tx, err := s.db.BeginTx(ctx, nil)
				if err != nil {
					return 0, 0, err
				}
				defer tx.Rollback()
				statement, err := tx.PrepareContext(ctx, `DELETE FROM call_records WHERE id=? AND created_at=?`)
				if err != nil {
					return 0, 0, err
				}
				defer statement.Close()
				projectionStatement, err := tx.PrepareContext(ctx, `DELETE FROM call_record_projection WHERE id=? AND created_at=?`)
				if err != nil {
					return 0, 0, err
				}
				defer projectionStatement.Close()
				deleted := int64(0)
				deletedBytes := int64(0)
				for _, item := range expired {
					result, err := statement.ExecContext(ctx, item.id, item.created)
					if err != nil {
						return 0, 0, err
					}
					n, err := result.RowsAffected()
					if err != nil {
						return 0, 0, err
					}
					deleted += n
					if n > 0 {
						deletedBytes += item.dataBytes
						if _, projectionErr := projectionStatement.ExecContext(ctx, item.id, item.created); projectionErr != nil {
							return 0, 0, projectionErr
						}
					}
				}
				if err := tx.Commit(); err != nil {
					return 0, 0, err
				}
				return int(deleted), deletedBytes, nil
			}()
			if err != nil {
				return removed, removedBytes, err
			}
			removed += batchRemoved
			removedBytes += batchBytes
		}
		if count == 0 || cursor == upperBound {
			break
		}
	}
	if removed > 0 {
		s.invalidateCallLogCache()
	}
	return removed, removedBytes, nil
}

type callLogQuery struct {
	StartDate      string
	EndDate        string
	Status         string
	Endpoint       string
	Model          string
	Account        string
	ConversationID string
	Type           string
	Search         string
}

func (q callLogQuery) whereClause() (string, []any) {
	conditions := []string{"1=1"}
	args := []any{}
	if q.StartDate != "" {
		conditions = append(conditions, "day>=?")
		args = append(args, q.StartDate)
	}
	if q.EndDate != "" {
		conditions = append(conditions, "day<=?")
		args = append(args, q.EndDate)
	}
	switch q.Status {
	case "":
	case "success":
		conditions = append(conditions, "(outcome='success' OR outcome='partial_success')")
	case "limited":
		conditions = append(conditions, "outcome='rate_limited'")
	default:
		conditions = append(conditions, "outcome=?")
		args = append(args, q.Status)
	}
	for _, filter := range []struct{ column, value string }{
		{"endpoint", q.Endpoint}, {"model", q.Model}, {"account_email", q.Account},
		{"conversation_id", q.ConversationID}, {"record_type", q.Type},
	} {
		if filter.value != "" {
			conditions = append(conditions, filter.column+"=?")
			args = append(args, filter.value)
		}
	}
	if q.Search != "" {
		conditions = append(conditions, "instr(search_text, ?) > 0")
		args = append(args, q.Search)
	}
	return strings.Join(conditions, " AND "), args
}

func (q callLogQuery) precise() bool {
	return q.StartDate != "" || q.EndDate != "" || q.Status != "" || q.Endpoint != "" || q.Model != "" || q.Account != "" || q.ConversationID != "" || q.Search != ""
}

func buildCallProjectionQuery(q callLogQuery, limit, offset int) (string, []any) {
	where, args := q.whereClause()
	query := "SELECT id FROM call_record_projection WHERE " + where + " ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)
	return query, args
}

type callLogPageResult struct {
	IDs       []string
	Total     int
	Stats     map[string]int
	Statuses  map[string]int
	Endpoints map[string]int
	Models    map[string]int
	Accounts  map[string]int
}

func loadCallLogProjectionPage(ctx context.Context, db *sql.DB, q callLogQuery, limit, offset int) (callLogPageResult, error) {
	result := callLogPageResult{
		IDs:       make([]string, 0, min(limit, 500)),
		Stats:     map[string]int{"total": 0, "success": 0, "text_review": 0, "failed": 0, "limited": 0, "image": 0},
		Statuses:  map[string]int{},
		Endpoints: map[string]int{},
		Models:    map[string]int{},
		Accounts:  map[string]int{},
	}
	where, args := q.whereClause()
	aggregateQuery := `WITH filtered AS (
		SELECT outcome,endpoint,model,account_email,business
		FROM call_record_projection WHERE ` + where + `
	)
	SELECT 'status',outcome,COUNT(*) FROM filtered GROUP BY outcome
	UNION ALL
	SELECT 'endpoint',TRIM(endpoint),COUNT(*) FROM filtered WHERE TRIM(endpoint)<>'' GROUP BY 2
	UNION ALL
	SELECT 'model',TRIM(model),COUNT(*) FROM filtered WHERE TRIM(model)<>'' GROUP BY 2
	UNION ALL
	SELECT 'account',TRIM(account_email),COUNT(*) FROM filtered WHERE TRIM(account_email)<>'' GROUP BY 2
	UNION ALL
	SELECT 'image',CASE WHEN instr(business,'image')>0 THEN '1' ELSE '0' END,COUNT(*) FROM filtered GROUP BY 2`
	rows, err := db.QueryContext(ctx, aggregateQuery, args...)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var dimension, key string
		var count int
		if scanErr := rows.Scan(&dimension, &key, &count); scanErr != nil {
			_ = rows.Close()
			return result, scanErr
		}
		switch dimension {
		case "status":
			result.Statuses[key] += count
		case "endpoint":
			result.Endpoints[key] += count
		case "model":
			result.Models[key] += count
		case "account":
			result.Accounts[key] += count
		case "image":
			if key == "1" {
				result.Stats["image"] = count
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return result, err
	}
	if err := rows.Close(); err != nil {
		return result, err
	}
	for outcome, count := range result.Statuses {
		result.Total += count
		switch outcome {
		case "success", "partial_success":
			result.Stats["success"] += count
		case "failed":
			result.Stats["failed"] += count
		case "rate_limited":
			result.Stats["limited"] += count
		case "text_review":
			result.Stats["text_review"] += count
		}
	}
	result.Stats["total"] = result.Total

	pageQuery, pageArgs := buildCallProjectionQuery(q, limit, offset)
	pageRows, err := db.QueryContext(ctx, pageQuery, pageArgs...)
	if err != nil {
		return result, err
	}
	for pageRows.Next() {
		var id string
		if scanErr := pageRows.Scan(&id); scanErr != nil {
			_ = pageRows.Close()
			return result, scanErr
		}
		result.IDs = append(result.IDs, id)
	}
	if err := pageRows.Err(); err != nil {
		_ = pageRows.Close()
		return result, err
	}
	if err := pageRows.Close(); err != nil {
		return result, err
	}
	return result, nil
}

func (h *Handler) serveLogs(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	if r.URL.Path == "/api/logs/delete" && r.Method == http.MethodPost {
		var input struct {
			IDs []string `json:"ids"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		removed, err := h.store.deleteCallRecords(r.Context(), input.IDs)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/logs/") && r.Method == http.MethodGet {
		id := strings.TrimPrefix(r.URL.Path, "/api/logs/")
		if strings.Contains(id, "/") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "日志不存在"})
			return
		}
		item, err := h.store.getCallRecord(id)
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "日志不存在"})
			return
		}
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detailFromSummary(item))
		return
	}
	if r.URL.Path != "/api/logs" || r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit < 1 || limit > 20000 {
		limit = 200
	}
	requestedOffset, _ := strconv.Atoi(q.Get("offset"))
	if requestedOffset < 0 {
		requestedOffset = 0
	}
	searchRaw := strings.TrimSpace(q.Get("search"))
	filters := callLogQuery{
		StartDate:      strings.TrimSpace(q.Get("start_date")),
		EndDate:        strings.TrimSpace(q.Get("end_date")),
		Status:         strings.TrimSpace(q.Get("status")),
		Endpoint:       strings.TrimSpace(q.Get("endpoint")),
		Model:          strings.TrimSpace(q.Get("model")),
		Account:        strings.TrimSpace(q.Get("account")),
		ConversationID: strings.TrimSpace(q.Get("conversation_id")),
		Type:           strings.TrimSpace(q.Get("type")),
		Search:         strings.ToLower(searchRaw),
	}
	cacheKey := q.Encode()
	if cached, ok := h.store.getCallLogCache(cacheKey); ok {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cached)
		return
	}
	pageResult, err := loadCallLogProjectionPage(r.Context(), h.store.db, filters, limit, requestedOffset)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	pageIDs := pageResult.IDs
	total := pageResult.Total
	stats := pageResult.Stats
	pageItems := make([]map[string]any, 0, len(pageIDs))
	pageByID := make(map[string]map[string]any, len(pageIDs))
	const pageLoadBatchSize = 400
	for start := 0; start < len(pageIDs); start += pageLoadBatchSize {
		batchIDs := pageIDs[start:min(start+pageLoadBatchSize, len(pageIDs))]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batchIDs)), ",")
		args := make([]any, len(batchIDs))
		for index, id := range batchIDs {
			args[index] = id
		}
		pageRows, queryErr := h.store.db.QueryContext(r.Context(), `SELECT id,data FROM call_records WHERE id IN (`+placeholders+`)`, args...)
		if queryErr != nil {
			writeStoreError(w, queryErr)
			return
		}
		for pageRows.Next() {
			var id, raw string
			if scanErr := pageRows.Scan(&id, &raw); scanErr != nil {
				_ = pageRows.Close()
				writeStoreError(w, scanErr)
				return
			}
			var item map[string]any
			if json.Unmarshal([]byte(raw), &item) == nil {
				h.store.normalizeLegacyUserKeyLogName(item)
				ensureCallProjection(item)
				pageByID[id] = item
			}
		}
		rowsErr := pageRows.Err()
		closeErr := pageRows.Close()
		if rowsErr != nil {
			writeStoreError(w, rowsErr)
			return
		}
		if closeErr != nil {
			writeStoreError(w, closeErr)
			return
		}
	}
	for _, id := range pageIDs {
		if item, ok := pageByID[id]; ok {
			pageItems = append(pageItems, item)
		}
	}
	end := min(requestedOffset+limit, total)
	totalScope := "all"
	if filters.precise() {
		totalScope = "filtered"
	} else if filters.Type != "" {
		totalScope = "type"
	}
	response := map[string]any{"items": pageItems, "total": total, "limit": limit, "offset": requestedOffset, "has_more": end < total, "facets_scope": "filtered", "stats_scope": "filtered", "total_scope": totalScope, "facets": map[string]any{"statuses": pageResult.Statuses, "endpoints": pageResult.Endpoints, "models": pageResult.Models, "accounts": pageResult.Accounts}, "stats": stats}
	encoded, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		writeStoreError(w, marshalErr)
		return
	}
	encoded = append(encoded, '\n')
	h.store.setCallLogCache(cacheKey, encoded)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

func detailFromSummary(summary map[string]any) map[string]any {
	if urls := callImageURLs(summary); len(urls) > 0 {
		if current := anySlice(summary["image_urls"]); len(current) == 0 {
			summary = cloneMap(summary)
			summary["image_urls"] = urls
		}
	}
	detail := cloneMap(summary)
	for key, value := range map[string]any{"request_text": "", "request_text_full": "", "request_text_truncated": false, "request_shape": map[string]any{}, "request_meta": map[string]any{}, "internal_error": "", "upstream_error": "", "upstream_text": "", "image_urls": []string{}, "attempts": []any{}, "timings_ms": map[string]any{}, "perf": map[string]any{}, "metrics": map[string]any{}, "monitor": map[string]any{}, "raw_detail": map[string]any{}} {
		if _, ok := detail[key]; !ok {
			detail[key] = value
		}
	}
	// 历史图片记录可能只有阶段事件和耗时，没有持久化 step_states。
	// 详情读取时复用 Python 的步骤状态规则补齐失败、恢复和跳过状态。
	if textValue(detail["type"]) == "image" || strings.HasPrefix(textValue(detail["business"]), "image_") {
		monitor := timelineMap(detail["monitor"])
		if len(timelineMap(detail["step_states"])) == 0 && len(timelineMap(monitor["step_states"])) == 0 {
			eventsRaw := detail["events"]
			if len(anySlice(eventsRaw)) == 0 {
				eventsRaw = monitor["events"]
			}
			timingsRaw := detail["timings_ms"]
			if len(timelineMap(timingsRaw)) == 0 {
				timingsRaw = monitor["metrics"]
			}
			started, _ := time.Parse(time.RFC3339Nano, textValue(detail["started_at"]))
			outcome := textValue(detail["outcome"])
			events := requestStepEvents(eventsRaw)
			if isTerminalLogOutcome(outcome) && !hasTerminalFailureEvent(events) && len(events) > 0 {
				events = append(events, map[string]any{
					"event": "image_attempt_failed", "time": textValue(detail["ended_at"]),
					"failure_code": textValue(detail["error_code"]), "status_code": toInt(detail["status_code"], 0),
					"error": textValue(detail["public_error"]),
				})
			}
			states := imageStageStepStates(events, timingsRaw, started, outcome)
			if isTerminalLogOutcome(outcome) && len(states) > 0 {
				failed := false
				for _, rawState := range states {
					if state, ok := rawState.(map[string]any); ok && textValue(state["state"]) == "failed" {
						failed = true
						break
					}
				}
				if !failed {
					failureKey := imageFailedStepKey(eventsRaw)
					if imageDeliveryFailed(detail) {
						failureKey = "delivery_ms"
					}
					if failureKey != "" {
						states[failureKey] = map[string]any{
							"state": "failed", "time": textValue(detail["ended_at"]),
							"error_code": textValue(detail["error_code"]), "status_code": toInt(detail["status_code"], 0),
							"error": textValue(detail["public_error"]),
						}
					}
				}
			}
			if isTerminalLogOutcome(outcome) && imageDeliveryFailed(detail) {
				states["delivery_ms"] = map[string]any{
					"state": "failed", "time": textValue(detail["ended_at"]),
					"error_code": textValue(detail["error_code"]), "status_code": toInt(detail["status_code"], 0),
					"error": textValue(detail["public_error"]),
				}
			}
			if len(states) > 0 {
				detail["step_states"] = states
			}
		}
	}
	if textValue(detail["internal_error"]) == "" {
		detail["internal_error"] = buildLogInternalError(detail)
	}
	normalizeLogRequestText(detail)
	enrichAttemptPresentations(detail)
	// 保留记录器生成的详情展示结构；旧记录缺少字段时才提供空结构。
	presentation, ok := detail["detail_presentation"].(map[string]any)
	if !ok {
		presentation, ok = detail["detailPresentation"].(map[string]any)
	}
	if !ok {
		presentation = buildDetailPresentation(detail)
	}
	detail["detail_presentation"] = presentation
	detail["detailPresentation"] = presentation
	// Python 保存的 detail 是原始详情 JSON。GO 未单独保存时，从记录中已有的
	// 请求、错误、耗时和图片字段构造可读 JSON，避免详情面板为空。
	if raw, ok := detail["raw_detail"].(map[string]any); !ok || len(raw) == 0 {
		if raw, ok := summary["detail"].(map[string]any); ok && len(raw) > 0 {
			detail["raw_detail"] = cloneMap(raw)
		} else {
			raw := cloneMap(summary)
			delete(raw, "raw_detail")
			detail["raw_detail"] = raw
		}
	}
	return detail
}

func buildLogInternalError(detail map[string]any) string {
	diagnosticKeys := []string{
		"error_code", "failure_code", "raw_error", "upstream_error", "raw_upstream_error",
		"last_task_error", "diagnosis", "stream_timeout_followup", "exception_detail",
		"status", "outcome", "status_code", "error_type", "upstream_error_type",
		"upstream_request_id", "failure_scope", "failure_capability", "failure_retryable", "failure_account_failure",
		"failure_retry_after", "stage", "reason", "raw_upstream_message", "upstream_text",
		"upstream_message", "upstream_message_preview", "upstream_preview", "blocked",
		"poll_attempts", "step_states", "poll_timeout_secs", "stream_timeout_secs",
	}
	errorKeys := []string{"error_code", "failure_code", "raw_error", "upstream_error", "raw_upstream_error", "last_task_error", "diagnosis", "stream_timeout_followup", "exception_detail"}
	outcome := strings.ToLower(textValue(detail["outcome"]))
	failed := outcome == "failed" || outcome == "partial_success" || outcome == "rate_limited" || outcome == "text_review" || outcome == "error" || outcome == "fail"
	callFailed := failed
	callHasError := false
	for _, key := range errorKeys {
		if value := detail[key]; value != nil && textValue(value) != "" {
			callHasError = true
			break
		}
	}
	topLevelHasError := callHasError
	if !callFailed && !callHasError {
		for _, raw := range anySlice(detail["attempts"]) {
			attempt, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			attemptOutcome := normalizeAttemptOutcome(attempt, fallbackText(textValue(attempt["outcome"]), textValue(attempt["status"])))
			if attemptOutcome == "failed" || attemptOutcome == "partial_success" || attemptOutcome == "rate_limited" || attemptOutcome == "text_review" {
				callHasError = true
				break
			}
			for _, key := range errorKeys {
				if value := attempt[key]; value != nil && textValue(value) != "" {
					callHasError = true
					break
				}
			}
			if callHasError {
				break
			}
		}
	}
	if !callFailed && !callHasError {
		return ""
	}
	selectDiagnostic := func(source map[string]any) map[string]any {
		result := map[string]any{}
		rawKeys := []string{"raw_error", "upstream_error", "raw_upstream_error", "raw_upstream_message", "upstream_text", "upstream_message", "upstream_message_preview", "upstream_preview", "last_task_error", "diagnosis", "stream_timeout_followup", "exception_detail"}
		hasRaw := false
		for _, key := range rawKeys {
			if value, exists := source[key]; exists && value != nil && textValue(value) != "" {
				hasRaw = true
				break
			}
		}
		for _, key := range diagnosticKeys {
			value, exists := source[key]
			if !exists || value == nil || textValue(value) == "" {
				continue
			}
			result[key] = value
		}
		if !hasRaw {
			result["diagnostic_note"] = "该日志未采集原始错误信息，仅能展示已记录的错误码和状态。"
		}
		return result
	}
	result := map[string]any{}
	if callFailed || topLevelHasError {
		if call := selectDiagnostic(detail); len(call) > 0 && (callFailed || len(call) > 1) {
			result["call"] = call
		}
	}
	attempts := []any{}
	for _, raw := range anySlice(detail["attempts"]) {
		attempt, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		attemptOutcome := strings.ToLower(textValue(attempt["outcome"]))
		attemptFailed := attemptOutcome == "failed" || attemptOutcome == "partial_success" || attemptOutcome == "rate_limited" || attemptOutcome == "text_review" || attemptOutcome == "error" || attemptOutcome == "fail"
		attemptHasError := false
		for _, key := range errorKeys {
			if value := attempt[key]; value != nil && textValue(value) != "" {
				attemptHasError = true
				break
			}
		}
		if !attemptFailed && !attemptHasError {
			continue
		}
		diagnostic := selectDiagnostic(attempt)
		if len(diagnostic) == 0 {
			continue
		}
		diagnostic["slot"] = max(1, toInt(attempt["slot"], 1))
		diagnostic["attempt"] = max(1, toInt(attempt["attempt"], 1))
		attempts = append(attempts, diagnostic)
	}
	if len(attempts) > 0 {
		result["image_attempts"] = attempts
	}
	if len(result) == 0 {
		return ""
	}
	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return ""
	}
	return string(encoded)
}
func imageFailedStepKey(raw any) string {
	events := anySlice(raw)
	stageMetrics := map[string]string{
		"image_uploading": "upload_ms", "image_bootstrapping": "bootstrap_ms",
		"image_getting_token": "requirements_ms", "image_preparing_conversation": "prepare_conversation_ms",
		"image_starting_generation": "generation_start_ms", "image_generating": "conversation_stream_ms",
		"image_stream_resolve_start": "conversation_stream_ms", "image_poll_waiting": "poll_wait_ms",
		"image_poll_querying": "poll_request_ms", "image_resolving": "resolve_ms",
		"image_downloading": "download_ms", "image_delivering": "delivery_ms",
	}
	for index := len(events) - 1; index >= 0; index-- {
		if event, ok := events[index].(map[string]any); ok {
			if key := stageMetrics[textValue(event["event"])]; key != "" {
				return key
			}
		}
	}
	return ""
}

func imageDeliveryFailed(detail map[string]any) bool {
	if textValue(detail["error_code"]) == "image_save_failed" {
		return true
	}
	for _, raw := range anySlice(detail["attempts"]) {
		attempt, ok := raw.(map[string]any)
		if ok && textValue(attempt["error_code"]) == "image_save_failed" {
			return true
		}
	}
	return false
}

func extractPromptFromRequestText(value string) string {
	lines := strings.Split(value, "\n")
	for index, line := range lines {
		if !strings.HasPrefix(line, "prompt=") {
			continue
		}
		promptLines := []string{strings.TrimPrefix(line, "prompt=")}
		for next := index + 1; next < len(lines); next++ {
			trimmed := strings.TrimSpace(lines[next])
			if strings.HasPrefix(trimmed, "model=") || strings.HasPrefix(trimmed, "size=") || strings.HasPrefix(trimmed, "quality=") || strings.HasPrefix(trimmed, "output_format=") || strings.HasPrefix(trimmed, "response_format=") || strings.HasPrefix(trimmed, "stream=") || strings.HasPrefix(trimmed, "n=") {
				break
			}
			promptLines = append(promptLines, lines[next])
		}
		return strings.TrimSpace(strings.Join(promptLines, "\n"))
	}
	return strings.TrimSpace(value)
}

func normalizeLogRequestText(detail map[string]any) {
	if !strings.HasPrefix(textValue(detail["business"]), "image_") && textValue(detail["business"]) != "image_chat" {
		return
	}
	for _, key := range []string{"request_text", "request_text_full"} {
		value := textValue(detail[key])
		if strings.Contains(value, "prompt=") {
			detail[key] = extractPromptFromRequestText(value)
		}
	}
}
func enrichAttemptPresentations(detail map[string]any) {
	items := anySlice(detail["attempts"])
	for _, raw := range items {
		attempt, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		outcome := strings.ToLower(textValue(attempt["outcome"]))
		if outcome == "" {
			outcome = strings.ToLower(textValue(attempt["status"]))
		}
		outcome = normalizeAttemptOutcome(attempt, outcome)
		attempt["outcome"] = outcome
		statusLabel, statusTone := attemptStatusPresentation(outcome)
		resultStatus := attemptResultStatus(attempt, outcome)
		if resultStatus == "generated_but_delivery_failed" {
			statusLabel, statusTone = "生成成功", "warning"
		} else if resultStatus == "success" {
			statusLabel, statusTone = "成功", "success"
		}
		attempt["result_status"] = resultStatus
		if textValue(attempt["internal_error"]) == "" {
			attemptOutcome := strings.ToLower(fallbackText(textValue(attempt["outcome"]), textValue(attempt["status"])))
			attemptFailed := attemptOutcome == "failed" || attemptOutcome == "error" || attemptOutcome == "fail" || attemptOutcome == "partial_success" || attemptOutcome == "rate_limited" || attemptOutcome == "text_review"
			hasError := textValue(attempt["error_code"]) != "" || textValue(attempt["raw_error"]) != "" || textValue(attempt["upstream_error"]) != ""
			if attemptFailed || hasError {
				attempt["internal_error"] = buildAttemptInternalError(attempt)
			}
		}
		if textValue(attempt["upstream_error"]) == "" {
			attempt["upstream_error"] = fallbackText(textValue(attempt["raw_upstream_error"]), textValue(attempt["upstream_error"]))
		}
		if textValue(attempt["upstream_text"]) == "" {
			attempt["upstream_text"] = fallbackText(textValue(attempt["raw_upstream_message"]), textValue(attempt["upstream_message_preview"]))
		}
		monitor := timelineMap(attempt["monitor"])
		eventsRaw := attempt["events"]
		if len(anySlice(eventsRaw)) == 0 {
			eventsRaw = monitor["events"]
		}
		events := requestStepEvents(eventsRaw)
		stateEvents := append([]map[string]any(nil), events...)
		if isTerminalLogOutcome(outcome) && !hasTerminalFailureEvent(stateEvents) {
			stateEvents = append(stateEvents, map[string]any{
				"event": "image_attempt_failed", "time": fallbackText(textValue(attempt["ended_at"]), textValue(attempt["time"])),
				"failure_code": textValue(attempt["error_code"]), "status_code": toInt(attempt["status_code"], 0),
				"error": fallbackText(textValue(attempt["error"]), textValue(attempt["public_error"])),
			})
		}
		metrics := timelineMetrics(attempt)
		if len(metrics) == 0 && len(events) > 1 {
			started := parseImageStageTime(textValue(events[0]["time"]))
			ended := parseImageStageTime(textValue(events[len(events)-1]["time"]))
			if !started.IsZero() && ended.After(started) {
				metrics = imageStageTimings(events, started, ended)
			}
		}
		if len(metrics) > 0 {
			positive := map[string]int{}
			for key, value := range metrics {
				if strings.HasSuffix(key, "_ms") && value > 0 {
					positive[key] = value
				}
			}
			if len(positive) > 0 {
				attempt["timings_ms"] = positive
				monitor["metrics"] = positive
				metrics = positive
			}
		}
		states := timelineMap(attempt["step_states"])
		if len(states) == 0 {
			states = timelineMap(monitor["step_states"])
		}
		if len(states) == 0 && (len(stateEvents) > 0 || len(metrics) > 0) {
			states = imageStageStepStates(stateEvents, metrics, time.Time{}, outcome)
		}
		if len(states) > 0 {
			monitor["step_states"] = states
		}
		if len(events) > 0 {
			monitor["events"] = compactRequestEvents(events, 40)
		}
		if len(monitor) > 0 {
			attempt["monitor"] = monitor
		}
		presentation := timelineMap(attempt["presentation"])
		presentation["status"] = map[string]any{"label": statusLabel, "tone": statusTone}
		presentation["marker_tone"] = map[bool]string{true: "success", false: "danger"}[resultStatus == "success"]
		if outcome == "text_review" || outcome == "rate_limited" {
			presentation["marker_tone"] = "warning"
		}
		presentation["show_failure"] = resultStatus != "success"
		errorCode := textValue(attempt["error_code"])
		errorLabel := imageFailureLabel(errorCode)
		failureLabel := errorLabel
		if failureLabel == "" {
			if resultStatus == "generated_but_delivery_failed" {
				failureLabel = "结果交付失败"
			} else {
				failureLabel = "生成失败"
			}
		}
		attempt["error_label"] = errorLabel
		presentation["failure_label"] = failureLabel
		presentation["switch_label"] = ""
		if imageTaskBool(attempt["switched_account"]) {
			presentation["switch_label"] = "切换账号"
		}
		presentation["error_code_text"] = errorCode
		statusCode := toInt(attempt["status_code"], 0)
		presentation["status_code_text"] = ""
		if statusCode > 0 {
			presentation["status_code_text"] = fmt.Sprintf("HTTP %d", statusCode)
		}
		presentation["show_error_details"] = textValue(attempt["public_error"]) != "" ||
			textValue(attempt["internal_error"]) != "" || textValue(attempt["upstream_error"]) != "" ||
			textValue(attempt["upstream_text"]) != ""
		presentation["timeline"] = buildRequestTimeline(attempt)
		attempt["presentation"] = presentation
	}
}

func attemptStatusPresentation(outcome string) (string, string) {
	switch outcome {
	case "success":
		return "成功", "success"
	case "partial_success":
		return "部分成功", "warning"
	case "rate_limited":
		return "限流", "warning"
	case "text_review":
		return "文本", "warning"
	case "client_canceled":
		return "客户端取消", "muted"
	case "failed", "error", "fail":
		return "失败", "danger"
	default:
		return "未知", "muted"
	}
}

func attemptResultStatus(attempt map[string]any, outcome string) string {
	failureScope := strings.ToLower(textValue(attempt["failure_scope"]))
	errorCode := strings.ToLower(fallbackText(textValue(attempt["error_code"]), textValue(attempt["failure_code"])))
	if failureScope == "delivery" || errorCode == "image_response_delivery_failed" || (failureScope == "" && errorCode == "image_download_failed") {
		return "generated_but_delivery_failed"
	}
	if outcome == "success" {
		return "success"
	}
	return "failed"
}

func isTerminalLogOutcome(outcome string) bool {
	switch strings.ToLower(strings.TrimSpace(outcome)) {
	case "failed", "error", "fail", "rate_limited", "text_review", "client_canceled":
		return true
	default:
		return false
	}
}

func hasTerminalFailureEvent(events []map[string]any) bool {
	for _, event := range events {
		switch textValue(event["event"]) {
		case "image_attempt_failed", "image_local_rejected", "failed", "rate_limited":
			return true
		}
	}
	return false
}

func normalizeAttemptOutcome(attempt map[string]any, outcome string) string {
	return NormalizeCallOutcome(toInt(attempt["status_code"], 0), outcome, textValue(attempt["error_code"]))
}
func buildAttemptInternalError(attempt map[string]any) string {
	keys := []string{"error_code", "failure_code", "raw_error", "upstream_error", "raw_upstream_error", "last_task_error", "diagnosis", "stream_timeout_followup", "exception_detail", "status", "outcome", "status_code", "error_type", "upstream_error_type", "upstream_request_id", "failure_scope", "failure_capability", "failure_retryable", "failure_account_failure", "failure_retry_after", "reason", "stage"}
	diagnostic := map[string]any{}
	for _, key := range keys {
		if value, ok := attempt[key]; ok && value != nil && textValue(value) != "" {
			diagnostic[key] = value
		}
	}
	rawKeys := []string{"raw_error", "upstream_error", "raw_upstream_error", "raw_upstream_message", "upstream_text", "upstream_message", "upstream_message_preview", "upstream_preview", "last_task_error", "diagnosis", "stream_timeout_followup", "exception_detail"}
	hasRaw := false
	for _, key := range rawKeys {
		if value, ok := attempt[key]; ok && value != nil && textValue(value) != "" {
			hasRaw = true
			break
		}
	}
	if len(diagnostic) > 0 && !hasRaw {
		diagnostic["diagnostic_note"] = "该日志未采集原始错误信息，仅能展示已记录的错误码和状态。"
	}
	if len(diagnostic) == 0 {
		return ""
	}
	encoded, err := json.MarshalIndent(diagnostic, "", "  ")
	if err != nil {
		return ""
	}
	return string(encoded)
}
func buildDetailPresentation(detail map[string]any) map[string]any {
	primary := []any{}
	add := func(label, value string, copyable, wide bool) {
		if strings.TrimSpace(value) != "" {
			primary = append(primary, map[string]any{"label": label, "value": value, "copyable": copyable, "wide": wide})
		}
	}
	attempts := anySlice(detail["attempts"])
	requested := toInt(detail["image_requested_count"], 0)
	deliveryFailed := false
	for _, raw := range attempts {
		if attempt, ok := raw.(map[string]any); ok && textValue(attempt["result_status"]) == "generated_but_delivery_failed" {
			deliveryFailed = true
			break
		}
	}
	hasAttemptBreakdown := len(attempts) > 0 && (len(attempts) > 1 || requested > 1 || deliveryFailed)
	identityLivesInAttempts := len(attempts) > 1 || requested > 1
	add("请求 ID", textValue(detail["id"]), true, false)
	add("接口", textValue(detail["endpoint"]), true, false)
	add("模型", textValue(detail["model"]), true, false)
	meta, _ := detail["request_meta"].(map[string]any)
	add("请求尺寸", textValue(meta["size"]), false, false)
	add("实际分辨率", imageResolution(detail), false, false)
	add("请求质量", textValue(meta["quality"]), false, false)
	add("返回格式", textValue(meta["response_format"]), false, false)
	requestedCount := max(0, toInt(detail["image_requested_count"], toInt(meta["n"], 0)))
	if requestedCount > 0 {
		add("请求张数", fmt.Sprint(requestedCount), false, false)
	}
	succeededCount := max(0, toInt(detail["image_succeeded_count"], 0))
	if succeededCount > 0 {
		add("出图张数", fmt.Sprint(succeededCount), false, false)
	}
	if !identityLivesInAttempts {
		add("账号", textValue(detail["account_email"]), true, false)
	}
	add("密钥", maskLogKey(fallbackText(textValue(detail["key_name"]), textValue(detail["key_id"]))), false, false)
	add("出口", fallbackText(textValue(detail["egress_label"]), "直连"), false, false)
	if !identityLivesInAttempts {
		add("会话 ID", textValue(detail["conversation_id"]), true, false)
	}
	if started, ended := textValue(detail["started_at"]), textValue(detail["ended_at"]); started != "" && ended != "" {
		add("时间", formatLogTimeRange(started, ended), false, true)
	}
	diagnostic := []any{}
	addDiagnostic := func(label, value string, copyable bool) {
		if strings.TrimSpace(value) != "" && value != "0" {
			diagnostic = append(diagnostic, map[string]any{"label": label, "value": value, "copyable": copyable, "wide": false})
		}
	}
	addDiagnostic("状态码", textValue(detail["status_code"]), false)
	addDiagnostic("错误码", textValue(detail["error_code"]), true)
	addDiagnostic("阶段", textValue(detail["stage"]), true)
	addDiagnostic("原因", fallbackText(textValue(detail["reason"]), textValue(detail["local_reason"])), true)
	addDiagnostic("上游错误", textValue(detail["upstream_error"]), true)
	addDiagnostic("上游请求 ID", textValue(detail["upstream_request_id"]), true)
	timeline := buildRequestTimeline(detail)
	if hasAttemptBreakdown {
		// 与 Python 一致：身份与步骤拆分由尝试卡片承载，顶层不再重复时间线。
		timeline = map[string]any{"segments": []any{}, "legend_items": []any{}, "groups": []any{}}
	}
	attemptGroups := []any{}
	if hasAttemptBreakdown {
		attemptGroups = buildAttemptGroups(detail)
	}
	return map[string]any{
		"primary_fields":        primary,
		"diagnostic_fields":     diagnostic,
		"auto_expand_timeline":  false,
		"timeline":              timeline,
		"has_attempt_breakdown": hasAttemptBreakdown,
		"attempt_groups":        attemptGroups,
	}
}

var logSKKeyPattern = regexp.MustCompile(`sk-[A-Za-z0-9_-]{6,}`)

func maskLogKey(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return logSKKeyPattern.ReplaceAllStringFunc(value, func(match string) string {
		return match[:5] + "***" + match[len(match)-4:]
	})
}

func formatLogTimeRange(started, ended string) string {
	parse := func(value string) time.Time {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return time.Time{}
		}
		return parsed.In(beijingTime)
	}
	start, finish := parse(started), parse(ended)
	if start.IsZero() || finish.IsZero() {
		return ""
	}
	return start.Format("2006-01-02 15:04:05") + " → " + finish.Format("2006-01-02 15:04:05")
}

type timelineDefinition struct {
	key, label, category string
	metrics              []string
}

var requestTimelineSegments = []timelineDefinition{
	{key: "entry_queue", label: "入口排队", category: "entry", metrics: []string{"handler_queue_ms", "stream_first_queue_ms"}},
	{key: "account_egress", label: "账号与出口", category: "entry", metrics: []string{"account_wait_ms", "egress_wait_ms"}},
	{key: "prepare", label: "上游准备", category: "prepare", metrics: []string{"upload_ms", "bootstrap_ms", "requirements_ms", "prepare_conversation_ms"}},
	{key: "upstream", label: "上游生成", category: "upstream", metrics: []string{"generation_start_ms", "sse_stream_ms"}},
	{key: "poll_wait", label: "等待结果", category: "resolve", metrics: []string{"poll_wait_ms"}},
	{key: "query_resolve", label: "查询与解析", category: "resolve", metrics: []string{"poll_request_ms", "resolve_ms", "response_ms"}},
	{key: "download", label: "图片下载", category: "download", metrics: []string{"download_ms"}},
	{key: "delivery", label: "结果交付", category: "download", metrics: []string{"delivery_ms"}},
}

var requestTimelineSteps = []timelineDefinition{
	{key: "handler_queue_ms", label: "等待入口", category: "entry"},
	{key: "stream_first_queue_ms", label: "读取首包", category: "entry"},
	{key: "account_wait_ms", label: "等待账号", category: "entry"},
	{key: "egress_wait_ms", label: "等待出口", category: "entry"},
	{key: "egress_acquire_ms", label: "出口租约", category: "entry"},
	{key: "upload_ms", label: "上传输入图", category: "prepare"},
	{key: "bootstrap_ms", label: "预热页面", category: "prepare"},
	{key: "requirements_ms", label: "获取请求令牌", category: "prepare"},
	{key: "prepare_conversation_ms", label: "准备会话", category: "prepare"},
	{key: "http_dns_ms", label: "HTTP DNS", category: "prepare"},
	{key: "http_tcp_ms", label: "HTTP TCP", category: "prepare"},
	{key: "http_tls_ms", label: "HTTP TLS", category: "prepare"},
	{key: "http_wait_ms", label: "HTTP 等待", category: "prepare"},
	{key: "http_ttfb_ms", label: "HTTP 首包", category: "prepare"},
	{key: "generation_start_ms", label: "启动生成", category: "upstream"},
	{key: "sse_stream_ms", label: "SSE 流耗时", category: "upstream"},
	{key: "sse_first_event_ms", label: "SSE 首事件", category: "upstream"},
	{key: "sse_max_gap_ms", label: "SSE 最大空窗", category: "upstream"},
	{key: "sse_last_gap_ms", label: "SSE 收尾空窗", category: "upstream"},
	{key: "conversation_stream_ms", label: "上游生成", category: "upstream"},
	{key: "stream_error_ms", label: "上游断流", category: "upstream"},
	{key: "poll_wait_ms", label: "等待结果", category: "resolve"},
	{key: "poll_request_ms", label: "查询结果", category: "resolve"},
	{key: "resolve_ms", label: "解析结果", category: "resolve"},
	{key: "response_ms", label: "响应整理", category: "resolve"},
	{key: "download_ms", label: "下载图片", category: "download"},
	{key: "delivery_ms", label: "结果交付", category: "download"},
	{key: "result_validation_ms", label: "结果校验", category: "download"},
}

func timelineMap(value any) map[string]any {
	if result, ok := value.(map[string]any); ok {
		return result
	}
	result := map[string]any{}
	switch typed := value.(type) {
	case map[string]int:
		for key, item := range typed {
			result[key] = item
		}
	case map[string]int64:
		for key, item := range typed {
			result[key] = item
		}
	case map[string]float64:
		for key, item := range typed {
			result[key] = item
		}
	}
	return result
}

var requestStepStartEvents = map[string]string{
	"handler_submitted": "handler_queue_ms", "image_getting_account": "account_wait_ms",
	"image_egress_waiting": "egress_wait_ms", "image_uploading": "upload_ms",
	"image_bootstrapping": "bootstrap_ms", "image_getting_token": "requirements_ms",
	"image_preparing_conversation": "prepare_conversation_ms", "image_starting_generation": "generation_start_ms",
	"image_generating": "conversation_stream_ms", "image_poll_waiting": "poll_wait_ms",
	"image_poll_querying": "poll_request_ms", "image_resolving": "resolve_ms",
	"image_downloading": "download_ms", "image_codex_response_start": "response_ms",
	"image_delivering": "delivery_ms",
}

var requestStepDoneEvents = map[string][]string{
	"handler_started": {"handler_queue_ms"}, "image_account_lookup": {"account_wait_ms"},
	"image_egress_ready": {"egress_wait_ms"}, "image_stream_resolve_start": {"conversation_stream_ms"},
	"image_resolve_done":    {"poll_wait_ms", "poll_request_ms", "resolve_ms"},
	"image_poll_query_done": {"poll_request_ms"}, "image_download_done": {"download_ms"},
	"image_codex_response_done": {"response_ms"}, "image_delivery_done": {"delivery_ms"},
}

var requestStepOrder = []string{
	"handler_queue_ms", "account_wait_ms", "egress_wait_ms", "upload_ms", "bootstrap_ms",
	"requirements_ms", "prepare_conversation_ms", "generation_start_ms", "conversation_stream_ms",
	"poll_wait_ms", "poll_request_ms", "resolve_ms", "download_ms", "response_ms", "delivery_ms",
}

var timelineWarningThresholds = map[string]int{
	"handler_queue_ms": 1000, "stream_first_queue_ms": 1000, "account_wait_ms": 10000,
	"egress_wait_ms": 10000, "egress_acquire_ms": 10000, "upload_ms": 60000,
	"bootstrap_ms": 60000, "requirements_ms": 60000, "prepare_conversation_ms": 60000,
	"generation_start_ms": 60000, "http_dns_ms": 1000, "http_tcp_ms": 3000,
	"http_tls_ms": 5000, "http_wait_ms": 30000, "http_ttfb_ms": 30000,
	"sse_first_event_ms": 30000, "sse_max_gap_ms": 60000, "sse_last_gap_ms": 30000,
	"poll_wait_ms": 60000, "poll_request_ms": 30000, "download_ms": 60000, "response_ms": 30000,
}

func requestStepEvents(raw any) []map[string]any {
	items := anySlice(raw)
	events := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if event, ok := item.(map[string]any); ok {
			events = append(events, event)
		}
	}
	return events
}

func compactRequestEvents(events []map[string]any, limit int) []any {
	if limit > 0 && len(events) > limit {
		events = events[len(events)-limit:]
	}
	items := make([]any, 0, len(events))
	for _, event := range events {
		if len(event) > 0 {
			items = append(items, event)
		}
	}
	return items
}

func buildRequestStepStates(raw any, outcome string) map[string]any {
	events := requestStepEvents(raw)
	if len(events) == 0 {
		return map[string]any{}
	}
	steps := map[string]map[string]any{}
	stepOrder := make([]string, 0, 12)
	touchOrder := func(key string) {
		for _, existing := range stepOrder {
			if existing == key {
				return
			}
		}
		stepOrder = append(stepOrder, key)
	}
	current := ""
	complete := func(key string) {
		if key == "" {
			return
		}
		state, ok := steps[key]
		if !ok || textValue(state["state"]) != "running" {
			return
		}
		if hadFailure, _ := state["had_failure"].(bool); hadFailure {
			state["state"] = "recovered"
		} else {
			state["state"] = "success"
		}
	}
	for _, event := range events {
		name := textValue(event["event"])
		if key := requestStepStartEvents[name]; key != "" {
			if current != key {
				complete(current)
			}
			previous := map[string]any{}
			if existing, ok := steps[key]; ok {
				previous = cloneMap(existing)
			}
			previous["state"] = "running"
			previous["time"] = textValue(event["time"])
			steps[key] = previous
			touchOrder(key)
			current = key
		}
		for _, key := range requestStepDoneEvents[name] {
			if _, exists := steps[key]; exists {
				complete(key)
			} else if key == "handler_queue_ms" || toInt(event[key], 0) > 0 {
				steps[key] = map[string]any{"state": "success", "time": textValue(event["time"])}
				touchOrder(key)
			}
			if current == key {
				current = ""
			}
		}
		failureKey := ""
		switch name {
		case "image_stream_failed":
			failureKey = "conversation_stream_ms"
		case "image_download_failed":
			failureKey = "download_ms"
		case "image_poll_query_failed":
			failureKey = "poll_request_ms"
		case "image_resolve_failed":
			if current == "poll_wait_ms" || current == "poll_request_ms" || current == "resolve_ms" {
				failureKey = current
			} else {
				failureKey = "resolve_ms"
			}
		case "image_egress_fallback_retry":
			failureKey = current
		}
		if name == "image_attempt_failed" || name == "image_local_rejected" || name == "failed" || name == "rate_limited" {
			if current != "" && textValue(steps[current]["state"]) == "running" {
				failureKey = current
			} else {
				for index := len(stepOrder) - 1; index >= 0; index-- {
					if state, ok := steps[stepOrder[index]]; ok && textValue(state["state"]) == "failed" {
						failureKey = stepOrder[index]
						break
					}
				}
			}
			if failureKey == "" && len(stepOrder) > 0 {
				failureKey = "result_validation_ms"
			}
		}
		if failureKey != "" {
			previous := map[string]any{}
			if existing, ok := steps[failureKey]; ok {
				previous = cloneMap(existing)
			}
			previous["state"] = "failed"
			previous["had_failure"] = true
			previous["time"] = textValue(event["time"])
			previous["error_code"] = fallbackText(textValue(event["failure_code"]), fallbackText(textValue(event["error_code"]), textValue(previous["error_code"])))
			if statusCode := max(toInt(event["status_code"], 0), toInt(previous["status_code"], 0)); statusCode > 0 {
				previous["status_code"] = statusCode
			}
			previous["error"] = fallbackText(textValue(event["raw_error"]), fallbackText(textValue(event["upstream_error"]), fallbackText(textValue(event["error"]), textValue(previous["error"]))))
			steps[failureKey] = previous
			touchOrder(failureKey)
			if name == "image_poll_query_failed" {
				current = failureKey
			}
		}
		if name == "image_resolve_done" && toInt(event["url_count"], 0) > 0 {
			if streamStep, ok := steps["conversation_stream_ms"]; ok && textValue(streamStep["state"]) == "failed" {
				streamStep["state"] = "recovered"
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(outcome)) {
	case "success", "partial_success":
		complete(current)
		for _, state := range steps {
			if textValue(state["state"]) == "failed" {
				state["state"] = "recovered"
			}
		}
	case "failed", "rate_limited", "text_review", "client_canceled":
		for _, state := range steps {
			if textValue(state["state"]) == "running" {
				state["state"] = "unknown"
			}
		}
		failedIndex := -1
		for index, key := range requestStepOrder {
			if state, ok := steps[key]; ok && textValue(state["state"]) == "failed" && index > failedIndex {
				failedIndex = index
			}
		}
		if failedIndex >= 0 {
			for _, key := range requestStepOrder[failedIndex+1:] {
				if key == "response_ms" {
					continue
				}
				if _, exists := steps[key]; !exists {
					steps[key] = map[string]any{"state": "skipped", "time": ""}
				}
			}
		}
	}
	result := make(map[string]any, len(steps))
	for key, state := range steps {
		result[key] = state
	}
	return result
}

func requestTimelineEventTime(events []map[string]any, key string) string {
	for _, event := range events {
		if toInt(event[key], 0) > 0 {
			return textValue(event["time"])
		}
	}
	return ""
}

func timelineMetrics(detail map[string]any) map[string]int {
	metrics := map[string]int{}
	add := func(raw any) {
		for key, value := range timelineMap(raw) {
			if !strings.HasSuffix(key, "_ms") {
				continue
			}
			if metric := toInt(value, 0); metric > metrics[key] {
				metrics[key] = metric
			}
		}
	}
	monitor := timelineMap(detail["monitor"])
	add(monitor["metrics"])
	add(detail["metrics"])
	add(detail["perf"])
	add(detail["timings"])
	add(detail["timings_ms"])
	return metrics
}

func timelineMetric(detail map[string]any, key string) int {
	return timelineMetrics(detail)[key]
}

func timelineDuration(value int) string { return formatDuration(value) }

func timelineStepStates(detail map[string]any, outcome string) map[string]any {
	monitor := timelineMap(detail["monitor"])
	if states := timelineMap(detail["step_states"]); len(states) > 0 {
		return states
	}
	if states := timelineMap(monitor["step_states"]); len(states) > 0 {
		return states
	}
	eventsRaw := detail["events"]
	if len(anySlice(eventsRaw)) == 0 {
		eventsRaw = monitor["events"]
	}
	if len(anySlice(eventsRaw)) == 0 {
		return map[string]any{}
	}
	return buildRequestStepStates(eventsRaw, outcome)
}

func timelineStatus(state string) (string, string) {
	switch state {
	case "success":
		return "成功", "success"
	case "failed":
		return "失败", "danger"
	case "skipped":
		return "已跳过", "muted"
	case "running":
		return "执行中", "info"
	case "recovered":
		return "异常后恢复", "warning"
	default:
		return "未采集状态", "muted"
	}
}

func timelineMetricTone(key string, value int) string {
	if key == "stream_error_ms" {
		return "danger"
	}
	threshold, ok := timelineWarningThresholds[key]
	if !ok {
		threshold = 60000
	}
	if value >= threshold {
		return "warning"
	}
	return "info"
}

func buildRequestTimeline(detail map[string]any) map[string]any {
	metrics := timelineMetrics(detail)
	states := timelineStepStates(detail, strings.ToLower(textValue(detail["outcome"])))
	monitor := timelineMap(detail["monitor"])
	eventsRaw := detail["events"]
	if len(anySlice(eventsRaw)) == 0 {
		eventsRaw = monitor["events"]
	}
	events := requestStepEvents(eventsRaw)

	segments := []any{}
	segmentValues := map[string]int{}
	prepareValue := 0
	for _, definition := range requestTimelineSegments {
		value := 0
		for _, metric := range definition.metrics {
			value += metrics[metric]
			if definition.key == "prepare" {
				prepareValue += metrics[metric]
			}
		}
		if definition.key == "upstream" {
			envelope := metrics["conversation_stream_ms"]
			if envelope == 0 {
				envelope = metrics["stream_error_ms"]
			}
			if envelope > 0 && envelope-prepareValue > value {
				value = envelope - prepareValue
			}
		}
		if value > 0 {
			segmentValues[definition.key] = value
		}
	}
	for _, definition := range requestTimelineSegments {
		value := segmentValues[definition.key]
		if value == 0 {
			continue
		}
		tone := "info"
		toneMetrics := append([]string(nil), definition.metrics...)
		if definition.key == "upstream" {
			toneMetrics = append(toneMetrics, "stream_error_ms")
		}
		for _, metric := range toneMetrics {
			if metrics[metric] <= 0 {
				continue
			}
			metricTone := timelineMetricTone(metric, metrics[metric])
			if metricTone == "danger" {
				tone = "danger"
			} else if metricTone == "warning" && tone != "danger" {
				tone = "warning"
			}
		}
		segments = append(segments, map[string]any{"key": definition.key, "label": definition.label, "category": definition.category, "value_ms": value, "value_text": timelineDuration(value), "tone": tone})
	}

	byCategory := map[string][]any{}
	imageCount := toInt(detail["image_succeeded_count"], len(anySlice(detail["image_urls"])))
	descriptions := map[string]string{
		"handler_queue_ms": "run_in_threadpool", "stream_first_queue_ms": "首个响应事件",
		"account_wait_ms": "账号池筛选", "egress_wait_ms": "代理出口准备", "egress_acquire_ms": "代理节点并发",
		"upload_ms": "参考图上传", "bootstrap_ms": "ChatGPT 页面", "requirements_ms": "requirements / token",
		"prepare_conversation_ms": "图片会话上下文", "http_dns_ms": "域名解析", "http_tcp_ms": "代理 / TCP 建连",
		"http_tls_ms": "TLS 握手", "http_wait_ms": "请求发出到首包", "http_ttfb_ms": "请求开始到首包",
		"generation_start_ms": "提交上游请求", "sse_stream_ms": "data 事件持续时间",
		"sse_first_event_ms": "首个 data 事件", "sse_max_gap_ms": "两次事件最大间隔",
		"sse_last_gap_ms": "最后事件到关闭", "conversation_stream_ms": "ChatGPT 会话流",
		"stream_error_ms": "HTTP2 / SSE", "poll_wait_ms": "首次等待 / 轮询间隔 / 退避",
		"poll_request_ms": "task / conversation", "resolve_ms": "file ID / 下载地址",
		"response_ms": "Codex 响应", "download_ms": "图片文件下载", "delivery_ms": "图片处理 / 存储 / 返回格式",
		"result_validation_ms": "校验是否有可交付图片",
	}
	for _, definition := range requestTimelineSteps {
		value := metrics[definition.key]
		stateData := timelineMap(states[definition.key])
		if definition.key == "stream_error_ms" && value > 0 && len(stateData) == 0 {
			stateData = timelineMap(states["conversation_stream_ms"])
		}
		if value == 0 && len(stateData) == 0 {
			continue
		}
		state := textValue(stateData["state"])
		switch state {
		case "success", "failed", "skipped", "running", "recovered":
		default:
			state = "unknown"
		}
		statusLabel, statusTone := timelineStatus(state)
		tone := timelineMetricTone(definition.key, value)
		if state == "failed" {
			tone = "danger"
		} else if state == "recovered" {
			tone = "warning"
		}
		description := descriptions[definition.key]
		if definition.key == "resolve_ms" && imageCount > 0 {
			description += fmt.Sprintf(" · 结果图 %d", imageCount)
		}
		if definition.key == "download_ms" && imageCount > 0 {
			description += fmt.Sprintf(" · 下载 %d 张", imageCount)
		}
		statusText := ""
		if statusCode := toInt(stateData["status_code"], 0); statusCode > 0 {
			statusText = fmt.Sprintf("HTTP %d", statusCode)
		}
		errorText := strings.Join(filterNonEmpty(textValue(stateData["error_code"]), statusText, textValue(stateData["error"])), " · ")
		timeText := textValue(stateData["time"])
		if timeText == "" {
			timeText = requestTimelineEventTime(events, definition.key)
		}
		valueText := "未记录耗时"
		if value > 0 {
			valueText = timelineDuration(value)
		} else if state == "skipped" {
			valueText = "未执行"
		}
		byCategory[definition.category] = append(byCategory[definition.category], map[string]any{
			"key": definition.key, "label": definition.label, "category": definition.category,
			"value_ms": value, "value_text": valueText, "tone": tone, "state": state,
			"status_label": statusLabel, "status_tone": statusTone, "error": errorText,
			"time": timeText, "description": description,
		})
	}
	categories := []struct{ key, label string }{{"entry", "入口与账号"}, {"prepare", "上游准备"}, {"upstream", "上游生成"}, {"resolve", "结果处理"}, {"download", "图片下载"}}
	groups := []any{}
	for _, category := range categories {
		if steps := byCategory[category.key]; len(steps) > 0 {
			groups = append(groups, map[string]any{"key": category.key, "label": category.label, "steps": steps})
		}
	}
	legend := []any{}
	if len(segments) > 0 {
		for _, category := range categories {
			legend = append(legend, map[string]any{"key": category.key, "label": category.label, "category": category.key, "tone": "info"})
		}
		hasWarning, hasDanger := false, false
		for _, rawSegment := range segments {
			segment, _ := rawSegment.(map[string]any)
			switch textValue(segment["tone"]) {
			case "warning":
				hasWarning = true
			case "danger":
				hasDanger = true
			}
		}
		if hasWarning {
			legend = append(legend, map[string]any{"key": "warning", "label": "超过阈值", "category": "state", "tone": "warning"})
		}
		if hasDanger {
			legend = append(legend, map[string]any{"key": "danger", "label": "异常中断", "category": "state", "tone": "danger"})
		}
	}
	return map[string]any{"segments": segments, "legend_items": legend, "groups": groups}
}

func filterNonEmpty(values ...string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			result = append(result, value)
		}
	}
	return result
}

func buildAttemptGroups(detail map[string]any) []any {
	grouped := map[int][]map[string]any{}
	maxSlot := 0
	for _, raw := range anySlice(detail["attempts"]) {
		attempt, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		slot := max(1, toInt(attempt["slot"], 1))
		if slot > maxSlot {
			maxSlot = slot
		}
		grouped[slot] = append(grouped[slot], attempt)
	}
	slotCount := max(toInt(detail["image_requested_count"], 0), maxSlot)
	groups := make([]any, 0, slotCount)
	for slot := 1; slot <= slotCount; slot++ {
		slotAttempts := grouped[slot]
		attemptCount := len(slotAttempts)
		switchCount := 0
		succeeded := false
		deliveryFailed := false
		lastOutcome := ""
		for _, attempt := range slotAttempts {
			lastOutcome = normalizeAttemptOutcome(attempt, fallbackText(textValue(attempt["outcome"]), textValue(attempt["status"])))
			if imageTaskBool(attempt["switched_account"]) {
				switchCount++
			}
			resultStatus := textValue(attempt["result_status"])
			if resultStatus == "success" {
				succeeded = true
			}
			if resultStatus == "generated_but_delivery_failed" {
				deliveryFailed = true
			}
		}
		status := map[string]any{"label": "未记录", "tone": "muted"}
		if succeeded {
			status = map[string]any{"label": "成功", "tone": "success"}
		} else if deliveryFailed {
			status = map[string]any{"label": "生成成功", "tone": "warning"}
		} else if attemptCount > 0 {
			label, tone := attemptStatusPresentation(lastOutcome)
			status = map[string]any{"label": label, "tone": tone}
		}
		switchText := ""
		if switchCount > 0 {
			switchText = fmt.Sprintf("切换 %d 次", switchCount)
		}
		groups = append(groups, map[string]any{
			"slot": slot, "slot_label": fmt.Sprintf("图片 %d", slot),
			"attempt_count": attemptCount, "attempt_text": fmt.Sprintf("%d 次尝试", attemptCount),
			"switch_count": switchCount, "switch_text": switchText,
			"status": status,
		})
	}
	return groups
}
func (h *Handler) serveMonitor(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	detailCallID := strings.TrimSpace(r.URL.Query().Get("detail_call_id"))
	if len(detailCallID) > 128 {
		detailCallID = detailCallID[:128]
	}
	if strings.HasPrefix(r.URL.Path, "/api/monitor/realtime/") {
		id := strings.TrimPrefix(r.URL.Path, "/api/monitor/realtime/")
		if strings.Contains(id, "/") || id == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "监控记录不存在"})
			return
		}
		for _, active := range h.store.ListActiveCalls() {
			if textValue(active["call_id"]) == id || textValue(active["id"]) == id {
				record := monitorRecord(active)
				if events, ok := active["events"]; ok {
					record["events"] = events
				} else {
					record["events"] = []any{map[string]any{"time": active["updated_at"], "call_id": id, "event": "handler_started", "label": "请求处理中", "detail_text": "请求处理中", "model": active["model"], "timing_text": "", "account_email": active["account_email"], "status": "running"}}
				}
				writeJSON(w, http.StatusOK, record)
				return
			}
		}
		item, err := h.store.getCallRecord(id)
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "监控记录不存在"})
			return
		}
		if err != nil {
			writeStoreError(w, err)
			return
		}
		record := monitorRecord(item)
		record["events"] = []any{monitorEvent(item)}
		writeJSON(w, http.StatusOK, record)
		return
	}
	recent := make([]map[string]any, 0, 50)
	effective, _, _, _ := h.store.settingsSnapshot()
	tokens := toInt(effective["thread_tokens"], 120)
	previousTokens := tokens
	if h.requestLimiter != nil {
		tokens, previousTokens = h.requestLimiter.Snapshot()
	}
	active := h.store.ListActiveCalls()
	var detailItem map[string]any
	activeRecords := make([]map[string]any, 0, len(active))
	activeByModel := map[string]int{}
	activeByStage := map[string]int{}
	for _, item := range active {
		if detailCallID != "" && textValue(item["call_id"]) == detailCallID {
			detailItem = item
		}
		activeRecords = append(activeRecords, monitorRecord(item))
		activeByModel[textValue(item["model"])]++
		stage := textValue(item["stage"])
		if stage == "" {
			stage = "running"
		}
		activeByStage[stage]++
	}
	summaryCounts := map[string]int{"success": 0, "partial_success": 0, "failed": 0, "rate_limited": 0, "text_review": 0}
	byModel := map[string]int{}
	measured, switchRequests, switchCount, switchRecovered := 0, 0, 0, 0
	totalDuration := int64(0)
	durations := []int{}
	slowItems := []any{}
	recentRecordItems := make([]map[string]any, 0, 1000)
	// 实时监控与 Python 版的 1000 条完成窗口保持一致，避免每次轮询扫描全部历史记录。
	rows, err := h.store.db.Query(`SELECT json_extract(data,'$.id'), json_extract(data,'$.outcome'), json_extract(data,'$.endpoint'), json_extract(data,'$.model'), json_extract(data,'$.ended_at'), json_extract(data,'$.account_email'), json_extract(data,'$.public_error'), json_extract(data,'$.duration_ms'), json_extract(data,'$.switch_count'), json_extract(data,'$.summary'), data FROM call_records WHERE json_valid(data)=1 ORDER BY created_at DESC LIMIT 1000`)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	defer rows.Close()
	totalRecords := 0
	for rows.Next() {
		var id, outcome, endpoint, model, endedAt, accountEmail, publicError, summary sql.NullString
		var rawData sql.NullString
		var duration, switches sql.NullInt64
		if err := rows.Scan(&id, &outcome, &endpoint, &model, &endedAt, &accountEmail, &publicError, &duration, &switches, &summary, &rawData); err != nil {
			writeStoreError(w, err)
			return
		}
		item := map[string]any{}
		if rawData.Valid && rawData.String != "" {
			_ = json.Unmarshal([]byte(rawData.String), &item)
		}
		if item == nil {
			item = map[string]any{}
		}
		// JSON 正文是主数据源；SQL 投影只负责兼容旧记录或缺失字段。
		if _, ok := item["id"]; !ok {
			item["id"] = id.String
		}
		if _, ok := item["outcome"]; !ok {
			item["outcome"] = outcome.String
		}
		if _, ok := item["endpoint"]; !ok {
			item["endpoint"] = endpoint.String
		}
		if _, ok := item["model"]; !ok {
			item["model"] = model.String
		}
		if _, ok := item["ended_at"]; !ok {
			item["ended_at"] = endedAt.String
		}
		if _, ok := item["account_email"]; !ok {
			item["account_email"] = accountEmail.String
		}
		if _, ok := item["public_error"]; !ok {
			item["public_error"] = publicError.String
		}
		if _, ok := item["duration_ms"]; !ok {
			item["duration_ms"] = duration.Int64
		}
		if _, ok := item["switch_count"]; !ok {
			item["switch_count"] = switches.Int64
		}
		if _, ok := item["summary"]; !ok {
			item["summary"] = summary.String
		}
		item = normalizeMonitorRecord(item)
		recentRecordItems = append(recentRecordItems, item)
		if detailCallID != "" && textValue(item["id"]) == detailCallID {
			detailItem = item
		}
		totalRecords++
		if totalRecords <= 50 {
			recent = append(recent, monitorRecord(item))
		}
		outcomeText := textValue(item["outcome"])
		if _, ok := summaryCounts[outcomeText]; ok {
			summaryCounts[outcomeText]++
		}
		// 对齐 Python 实时监控，部分成功计入成功，文本不进入成功率分母。
		if outcomeText == "partial_success" {
			summaryCounts["success"]++
		} else if outcomeText == "unknown" {
			summaryCounts["failed"]++
		}
		if model := textValue(item["model"]); model != "" {
			byModel[model]++
		}
		if outcomeText == "success" || outcomeText == "partial_success" || outcomeText == "failed" || outcomeText == "unknown" || outcomeText == "rate_limited" {
			measured++
		}
		durationMs := toInt(item["duration_ms"], 0)
		totalDuration += int64(durationMs)
		durations = append(durations, durationMs)
		if durationMs > 120000 {
			slowItems = append(slowItems, monitorRecord(item))
		}
		switchCountValue := toInt(item["switch_count"], 0)
		if switchCountValue > 0 {
			switchRequests++
			switchCount += switchCountValue
			if outcomeText == "success" || outcomeText == "partial_success" {
				switchRecovered++
			}
		}
	}
	if err := rows.Err(); err != nil {
		writeStoreError(w, err)
		return
	}
	p95 := percentileValue(durations, 0.95)
	metricValues := make(map[string][]int, len(monitorMetricLabels))
	for key := range monitorMetricLabels {
		metricValues[key] = nil
	}
	streamErrorRequests := 0
	localRejectOrBusy := 0
	for _, item := range recentRecordItems {
		for key := range monitorMetricLabels {
			if value := monitorMetricValue(item, key); value > 0 {
				metricValues[key] = append(metricValues[key], value)
			}
		}
		if monitorMetricValue(item, "stream_error_ms") > 0 {
			streamErrorRequests++
		}
		if monitorLocalRejectOrBusy(item) {
			localRejectOrBusy++
		}
	}
	metricP95 := make(map[string]int, len(metricValues))
	for key, values := range metricValues {
		metricP95[key] = percentileValue(values, 0.95)
	}
	activeByEgress := map[string]int{}
	if len(active) > 0 {
		activeByEgress["direct"] = len(active)
	}
	successRate := 0.0
	if measured > 0 {
		successRate = float64(summaryCounts["success"]) * 100 / float64(measured)
	}
	avgDuration := 0.0
	if totalRecords > 0 {
		avgDuration = float64(totalDuration) / float64(totalRecords)
	}
	switchRate := 0.0
	if switchCount > 0 {
		switchRate = float64(switchRecovered) * 100 / float64(switchCount)
	}
	var detail any
	if detailItem != nil {
		view := monitorRecord(detailItem)
		if textValue(detailItem["outcome"]) == "running" || textValue(detailItem["status"]) == "running" {
			if events, ok := detailItem["events"]; ok {
				view["events"] = events
			} else {
				view["events"] = []any{map[string]any{"time": detailItem["updated_at"], "call_id": detailCallID, "event": "handler_started", "label": "请求处理中", "detail_text": "请求正在处理", "model": detailItem["model"], "timing_text": "", "account_email": detailItem["account_email"], "status": "running"}}
			}
		} else if events, ok := detailItem["events"]; ok {
			view["events"] = events
		} else {
			view["events"] = []any{monitorEvent(detailItem)}
		}
		detail = view
	}
	metricP95["total"] = p95
	entryQueueP95 := max(metricP95["handler_queue_ms"], metricP95["stream_first_queue_ms"])
	activeEgressCount := len(activeByEgress)
	completedWindowText := fmt.Sprintf("窗口 %d / %d", totalRecords, 1000)
	imageTaskActive, imageTaskQueued := h.imageTaskRuntimeSnapshot()
	imageResponseActive, imageResponseQueued := h.store.ImageResponseProcessingSnapshot()
	summary := map[string]any{"active": len(active), "completed": totalRecords, "success": summaryCounts["success"], "partial_success": summaryCounts["partial_success"], "failed": summaryCounts["failed"], "rate_limited": summaryCounts["rate_limited"], "text_review": summaryCounts["text_review"], "measured": measured, "success_rate": successRate, "image_task_active": imageTaskActive, "image_task_queued": imageTaskQueued, "image_response_active": imageResponseActive, "image_response_queued": imageResponseQueued, "account_switch_requests": switchRequests, "account_switches": switchCount, "account_switch_success": switchRecovered, "account_switch_recovery_rate": switchRate, "switch_unrecovered": max(0, switchCount-switchRecovered), "switch_average": averageFloat(switchCount, switchRequests), "stream_error_requests": streamErrorRequests, "avg_duration_ms": avgDuration, "entry_queue_p95_ms": entryQueueP95, "active_egress_count": activeEgressCount, "p95_duration_ms": p95, "metric_p95": metricP95, "slow_counts": map[string]any{"handler_queue": countMetricAtLeast(recentRecordItems, "handler_queue_ms", 1000), "stream_first_queue": countMetricAtLeast(recentRecordItems, "stream_first_queue_ms", 1000), "account_wait": countMetricAtLeast(recentRecordItems, "account_wait_ms", 5000), "egress_wait": countMetricAtLeast(recentRecordItems, "egress_wait_ms", 1000), "total_over_120s": len(slowItems), "local_reject_or_busy": localRejectOrBusy}, "by_model": byModel, "active_by_model": activeByModel, "active_by_egress": activeByEgress, "active_by_stage": activeByStage}
	activeStageItems := make([]any, 0, len(activeByStage))
	for label, count := range activeByStage {
		if count > 0 {
			activeStageItems = append(activeStageItems, map[string]any{"label": label, "count": count})
		}
	}
	sort.Slice(activeStageItems, func(i, j int) bool {
		return textValue(activeStageItems[i].(map[string]any)["label"]) < textValue(activeStageItems[j].(map[string]any)["label"])
	})
	writeJSON(w, http.StatusOK, map[string]any{"schema_version": 1, "updated_at": time.Now().UTC().Format(time.RFC3339Nano), "threadpool": map[string]any{"tokens": tokens, "previous_tokens": previousTokens}, "window": map[string]any{"completed": totalRecords, "completed_capacity": 1000, "events": totalRecords, "event_capacity": 1000}, "summary": summary, "active": activeRecords, "recent": recent, "slow": slowItems, "metric_labels": monitorMetricLabels, "completed_window_text": completedWindowText, "entry_queue_text": formatMonitorMS(entryQueueP95), "active_stage_items": activeStageItems, "diagnostic_groups": buildMonitorDiagnosticGroups(summary, tokens, completedWindowText), "detail": detail})
}
func monitorRecord(item map[string]any) map[string]any {
	duration := toInt(item["duration_ms"], 0)
	statusLabel := "完成"
	tone := "success"
	status := textValue(item["outcome"])
	if status == "" {
		status = textValue(item["status"])
	}
	stageText := "请求完成"
	if stage := textValue(item["stage_label"]); stage != "" {
		stageText = stage
	}
	switch status {
	case "failed":
		statusLabel = "失败"
		tone = "danger"
	case "running":
		statusLabel = "进行中"
		tone = "warning"
		if stageText == "请求完成" {
			stageText = "请求处理中"
		}
		if started := timestampSeconds(item["started_at"]); started > 0 {
			duration = max(0, int(time.Now().UnixMilli()-started*1000))
		}
	}
	id := textValue(item["id"])
	if id == "" {
		id = textValue(item["call_id"])
	}
	updatedAt := item["updated_at"]
	if updatedAt == nil || updatedAt == "" {
		updatedAt = item["ended_at"]
	}
	return map[string]any{"call_id": id, "status": status, "endpoint": item["endpoint"], "model": item["model"], "ended_at": item["ended_at"], "updated_at": updatedAt, "account_email": item["account_email"], "presentation": map[string]any{"status_label": statusLabel, "status_tone": tone, "stage_text": stageText, "error_text": item["public_error"], "duration_text": fmt.Sprintf("%d ms", duration), "metric_digest": fmt.Sprintf("总耗时 %d ms", duration), "egress_text": item["egress_label"], "account_attempt_text": fmt.Sprintf("账号尝试 %d 次", max(1, toInt(item["attempt_count"], 1))), "account_egress_text": textValue(item["egress_label"]), "tracked_duration_ms": duration, "untracked_duration_ms": 0, "slow_metrics": []any{}, "slow_reason_code": "", "slow_reason": ""}}
}
func monitorEvent(item map[string]any) map[string]any {
	return map[string]any{"time": item["ended_at"], "call_id": item["id"], "event": "completed", "label": "请求完成", "detail_text": item["summary"], "model": item["model"], "timing_text": "", "account_email": item["account_email"], "status": item["outcome"]}
}

func (s *Store) accountCleanupCandidates() (int, int, error) {
	invalid, rate := 0, 0
	err := s.ForEachUpstreamAccount(context.Background(), func(item UpstreamAccount) error {
		projection := s.accountProjection(item)
		switch projection["status_category"] {
		case "abnormal":
			invalid++
		case "limited":
			if !isTimedImageRateLimit(item.Data) {
				rate++
			}
		}
		return nil
	})
	return invalid, rate, err
}
func (s *Store) retentionCleanup(ctx context.Context, imageHours, logHours int, execute bool) (int, int64, int, int64, int, error) {
	now := time.Now().UTC()
	cutLog := now.Add(-time.Duration(logHours) * time.Hour)
	cutImage := now.Add(-time.Duration(imageHours) * time.Hour)
	logs, logBytes, err := s.cleanupCallRecords(ctx, cutLog, execute)
	if err != nil {
		return logs, logBytes, 0, 0, 0, err
	}
	images := 0
	var size int64
	assets, err := s.listImageAssets()
	if err != nil {
		return logs, logBytes, 0, 0, 0, err
	}
	for _, asset := range assets {
		created, _ := time.Parse(time.RFC3339Nano, textValue(asset["created_at"]))
		if created.Before(cutImage) {
			images++
			size += int64(toInt(asset["size_bytes"], 0))
			if execute {
				if err := s.deleteImageAsset(textValue(asset["path"])); err != nil {
					return logs, logBytes, images - 1, size, 0, err
				}
			}
		}
	}
	return logs, logBytes, images, size, 0, nil
}

func percentileValue(values []int, ratio float64) int {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]int(nil), values...)
	sort.Ints(sorted)
	index := int(float64(len(sorted)) * ratio)
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	if index < 0 {
		index = 0
	}
	return sorted[index]
}

// monitorMetricLabels 与 Python 监控契约保持一致；缺少数据的指标由前端显示为 "-"。
var monitorMetricLabels = map[string]string{
	"handler_queue_ms": "入口排队", "stream_first_queue_ms": "首包排队", "account_wait_ms": "等待账号",
	"egress_wait_ms": "等待出口", "egress_acquire_ms": "出口租约", "upload_ms": "图片上传",
	"bootstrap_ms": "上游初始化", "requirements_ms": "令牌获取", "prepare_conversation_ms": "会话准备",
	"generation_start_ms": "启动生成", "http_dns_ms": "DNS 解析", "http_tcp_ms": "TCP 连接",
	"http_tls_ms": "TLS 握手", "http_wait_ms": "HTTP 等待", "http_ttfb_ms": "HTTP 首包",
	"sse_first_event_ms": "SSE 首事件", "sse_max_gap_ms": "SSE 最大空窗", "sse_last_gap_ms": "SSE 收尾空窗",
	"conversation_stream_ms": "上游生成", "stream_error_ms": "断流耗时", "poll_wait_ms": "等待结果",
	"poll_request_ms": "查询结果", "resolve_ms": "结果处理", "download_ms": "图片下载",
	"response_ms": "响应整理", "stream_ms": "协议处理",
}

func normalizeMonitorRecord(item map[string]any) map[string]any {
	if textValue(item["outcome"]) == "" && textValue(item["status"]) != "" {
		item["outcome"] = item["status"]
	}
	item["outcome"] = NormalizeCallOutcome(toInt(item["status_code"], 0), textValue(item["outcome"]), fallbackText(textValue(item["error_code"]), textValue(item["failure_code"])))
	return item
}

func monitorMetricValue(record map[string]any, key string) int {
	value := toInt(record[key], 0)
	for _, field := range []string{"metrics", "perf", "timings", "timings_ms", "monitor"} {
		values, ok := record[field].(map[string]any)
		if !ok {
			continue
		}
		value = max(value, toInt(values[key], 0))
	}
	return max(0, value)
}

func countMetricAtLeast(records []map[string]any, key string, threshold int) int {
	count := 0
	for _, record := range records {
		if monitorMetricValue(record, key) >= threshold {
			count++
		}
	}
	return count
}

func monitorLocalRejectOrBusy(record map[string]any) bool {
	return textValue(record["local_reason"]) != "" || textValue(record["stage"]) == "image_local_rejected"
}

func averageFloat(total, count int) float64 {
	if count == 0 {
		return 0
	}
	return float64(total) / float64(count)
}

func formatMonitorMS(value any) string {
	ms := toInt(value, 0)
	if ms <= 0 {
		return "-"
	}
	return fmt.Sprintf("%d ms", ms)
}

func diagnosticItem(key, label string, value any, meta, tone string) map[string]any {
	return map[string]any{"key": key, "label": label, "value": value, "meta": meta, "tone": tone}
}

func activeEgressMeta(summary map[string]any) string {
	items, ok := summary["active_by_egress"].(map[string]int)
	if !ok || len(items) == 0 {
		return "暂无活跃出口"
	}
	parts := make([]string, 0, 2)
	for key, count := range items {
		parts = append(parts, fmt.Sprintf("%s %d", key, count))
		if len(parts) == 2 {
			break
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, " / ")
}

func buildMonitorDiagnosticGroups(summary map[string]any, threadTokens int, completedWindowText string) []any {
	p95, _ := summary["metric_p95"].(map[string]int)
	slow, _ := summary["slow_counts"].(map[string]any)
	metric := func(key string) string { return formatMonitorMS(p95[key]) }
	count := func(key string) int { return toInt(slow[key], 0) }
	activeEgress := activeEgressMeta(summary)
	failed := toInt(summary["failed"], 0)
	switchRequests := toInt(summary["account_switch_requests"], 0)
	switches := toInt(summary["account_switches"], 0)
	switchSuccess := toInt(summary["account_switch_success"], 0)
	groups := []any{
		map[string]any{"key": "overview", "title": "实时概览", "meta": "窗口与结果", "items": []any{
			diagnosticItem("active", "当前并发", toInt(summary["active"], 0), fmt.Sprintf("线程容量 %d", threadTokens), "muted"),
			diagnosticItem("completed", "完成窗口", toInt(summary["completed"], 0), completedWindowText, "muted"),
			diagnosticItem("success", "成功数", toInt(summary["success"], 0), "窗口内成功", "success"),
			diagnosticItem("failed", "失败数", failed, "窗口内失败", toneWhen(failed > 0, "danger", "muted")),
			diagnosticItem("text_review", "文本数", toInt(summary["text_review"], 0), "返回文本，不计失败", "warning"),
			diagnosticItem("success_rate", "成功率", fmt.Sprintf("%.1f%%", toFloat(summary["success_rate"])), "不含文本", "success"),
			diagnosticItem("slow_total", "慢请求", count("total_over_120s"), "总耗时超过 120 秒", toneWhen(count("total_over_120s") > 0, "warning", "muted")),
			diagnosticItem("rate_limited", "限流数", toInt(summary["rate_limited"], 0), "窗口内限流", "warning"),
		}},
		map[string]any{"key": "image_pipeline", "title": "图片任务与响应", "meta": "当前并发与等待队列", "items": []any{
			diagnosticItem("image_task_active", "当前任务并发", toInt(summary["image_task_active"], 0), "正在执行的图片任务", "info"),
			diagnosticItem("image_task_queued", "任务排队", toInt(summary["image_task_queued"], 0), "等待 Worker 执行", toneWhen(toInt(summary["image_task_queued"], 0) > 0, "warning", "muted")),
			diagnosticItem("image_response_active", "图片响应并发", toInt(summary["image_response_active"], 0), "正在解析、解码或存储", "info"),
			diagnosticItem("image_response_queued", "图片响应排队", toInt(summary["image_response_queued"], 0), "等待响应处理空位", toneWhen(toInt(summary["image_response_queued"], 0) > 0, "warning", "muted")),
		}},
		map[string]any{"key": "entry_egress", "title": "入口与出口", "meta": "本地线程、请求入口、代理出口", "items": []any{
			diagnosticItem("thread_capacity", "线程容量", threadTokens, "入口执行上限", "muted"),
			diagnosticItem("handler_queue_ms", "入口排队 P95", metric("handler_queue_ms"), fmt.Sprintf("线程容量 %d · 慢 %d", threadTokens, count("handler_queue")), "info"),
			diagnosticItem("stream_first_queue_ms", "首包排队 P95", metric("stream_first_queue_ms"), fmt.Sprintf("慢 %d", count("stream_first_queue")), "info"),
			diagnosticItem("egress_wait_ms", "出口等待 P95", metric("egress_wait_ms"), activeEgress, "info"),
			diagnosticItem("egress_acquire_ms", "出口租约 P95", metric("egress_acquire_ms"), "获取图片出口", "info"),
			diagnosticItem("active_egress", "活跃出口", toInt(summary["active_egress_count"], 0), activeEgress, "info"),
			diagnosticItem("egress_wait_slow", "出口等待慢请求", count("egress_wait"), "等待超过 1 秒", toneWhen(count("egress_wait") > 0, "warning", "muted")),
			diagnosticItem("local_busy", "本地拒绝/繁忙", count("local_reject_or_busy"), "无号 / 并发 / 策略", toneWhen(count("local_reject_or_busy") > 0, "danger", "muted")),
		}},
		map[string]any{"key": "account_switch", "title": "账号与切换", "meta": "账号等待、切换动作、恢复结果", "items": []any{
			diagnosticItem("account_wait_ms", "账号等待 P95", metric("account_wait_ms"), "账号池筛选", "info"),
			diagnosticItem("account_wait_slow", "账号等待慢请求", count("account_wait"), "等待超过 5 秒", toneWhen(count("account_wait") > 0, "warning", "muted")),
			diagnosticItem("account_switch_requests", "切号请求", switchRequests, "发生过账号切换", toneWhen(switchRequests > 0, "warning", "muted")),
			diagnosticItem("account_switches", "切换次数", switches, "窗口内实际切换", toneWhen(switches > 0, "warning", "muted")),
			diagnosticItem("account_switch_success", "切号后成功", switchSuccess, "已恢复请求", toneWhen(switchSuccess > 0, "success", "muted")),
			diagnosticItem("account_switch_recovery_rate", "切号恢复率", fmt.Sprintf("%.1f%%", toFloat(summary["account_switch_recovery_rate"])), "切号后成功 / 切号请求", "success"),
			diagnosticItem("account_switch_unrecovered", "切号未恢复", toInt(summary["switch_unrecovered"], 0), "切号后仍失败", toneWhen(toInt(summary["switch_unrecovered"], 0) > 0, "danger", "muted")),
			diagnosticItem("account_switch_average", "平均切换", summary["switch_average"], "每个切号请求", "muted"),
		}},
	}
	groups = append(groups,
		monitorMetricGroup("upstream_prepare", "上游准备", "上传、令牌、会话、建连", []any{
			diagnosticItem("upload_ms", "图片上传", metric("upload_ms"), "参考图上传", "muted"), diagnosticItem("bootstrap_ms", "上游初始化", metric("bootstrap_ms"), "ChatGPT 会话", "muted"), diagnosticItem("requirements_ms", "令牌获取", metric("requirements_ms"), "requirements / token", "muted"), diagnosticItem("prepare_conversation_ms", "会话准备", metric("prepare_conversation_ms"), "准备图片会话", "muted"), diagnosticItem("generation_start_ms", "启动生成", metric("generation_start_ms"), "提交上游请求", "muted"), diagnosticItem("http_dns_ms", "DNS 解析", metric("http_dns_ms"), "HTTP DNS P95", "info"), diagnosticItem("http_tcp_ms", "TCP 连接", metric("http_tcp_ms"), "HTTP TCP P95", "info"), diagnosticItem("http_tls_ms", "TLS 握手", metric("http_tls_ms"), "HTTP TLS P95", "info"),
		}),
		monitorMetricGroup("generation_transport", "生成与传输", "HTTP、SSE、上游生成、断流", []any{
			diagnosticItem("http_wait_ms", "HTTP 等待", metric("http_wait_ms"), "发出请求到首包", "info"), diagnosticItem("http_ttfb_ms", "HTTP 首包", metric("http_ttfb_ms"), "请求开始到首包", "info"), diagnosticItem("sse_first_event_ms", "SSE 首事件", metric("sse_first_event_ms"), "连接后首个事件", "info"), diagnosticItem("sse_max_gap_ms", "SSE 最大空窗", metric("sse_max_gap_ms"), "两次事件最大间隔", "info"), diagnosticItem("sse_last_gap_ms", "SSE 收尾空窗", metric("sse_last_gap_ms"), "最后事件到结束", "info"), diagnosticItem("conversation_stream_ms", "上游生成", metric("conversation_stream_ms"), "会话流响应", "success"), diagnosticItem("stream_error_requests", "断流请求", toInt(summary["stream_error_requests"], 0), "窗口内发生断流", toneWhen(toInt(summary["stream_error_requests"], 0) > 0, "danger", "muted")), diagnosticItem("stream_error_ms", "断流耗时 P95", metric("stream_error_ms"), "HTTP2 / SSE", "muted"),
		}),
		monitorMetricGroup("result_delivery", "结果与交付", "总耗时、轮询、解析、下载", []any{
			diagnosticItem("average", "平均总耗时", formatMonitorMS(summary["avg_duration_ms"]), "窗口均值", "info"), diagnosticItem("p95", "P95 总耗时", formatMonitorMS(summary["p95_duration_ms"]), "慢请求参考", "info"), diagnosticItem("poll_wait_ms", "等待结果", metric("poll_wait_ms"), "间隔 / 退避", "warning"), diagnosticItem("poll_request_ms", "查询结果", metric("poll_request_ms"), "task / conversation", "info"), diagnosticItem("resolve_ms", "结果处理", metric("resolve_ms"), "file ID / 下载地址", "warning"), diagnosticItem("download_ms", "图片下载", metric("download_ms"), "下载并返回", "muted"), diagnosticItem("response_ms", "响应整理", metric("response_ms"), "整理 API 响应", "muted"), diagnosticItem("stream_ms", "协议处理 P95", metric("stream_ms"), "图片协议完整处理", "info"),
		}),
	)
	return groups
}

func monitorMetricGroup(key, title, meta string, items []any) map[string]any {
	return map[string]any{"key": key, "title": title, "meta": meta, "items": items}
}

func toneWhen(condition bool, yes, no string) string {
	if condition {
		return yes
	}
	return no
}

func toFloat(value any) float64 {
	switch n := value.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return float64(toInt(value, 0))
	}
}
