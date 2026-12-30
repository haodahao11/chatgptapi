package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const upstreamAccountBatchSize = 128

type upstreamAccountImportInput struct {
	Token string
	Data  map[string]any
}

type upstreamAccountSaveResult struct {
	Account  UpstreamAccount
	Inserted bool
}

type upstreamAccountSQLExecutor interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

type AccountGroup struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Priority     int    `json:"priority"`
	Proxy        string `json:"proxy"`
	ProxyGroupID string `json:"proxy_group_id"`
	ProxyMode    string `json:"proxy_mode"`
	ProxyLabel   string `json:"proxy_label"`
	Enabled      bool   `json:"enabled"`
	Notes        string `json:"notes"`
	AccountCount int    `json:"account_count"`
}

type AccountGroupInput struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Proxy        string `json:"proxy"`
	ProxyGroupID string `json:"proxy_group_id"`
	Priority     int    `json:"priority"`
	Enabled      bool   `json:"enabled"`
	Notes        string `json:"notes"`
}

func (s *Store) ListAccountGroups() ([]AccountGroup, error) {
	return s.listAccountGroups(true)
}

// ListAccountGroupsWithoutCounts 只读取分组定义，供已在遍历账号的列表接口复用。
func (s *Store) ListAccountGroupsWithoutCounts() ([]AccountGroup, error) {
	return s.listAccountGroups(false)
}

func (s *Store) listAccountGroups(includeAccountCounts bool) ([]AccountGroup, error) {
	rows, err := s.db.Query(`SELECT id,name,proxy,proxy_group_id,priority,enabled,notes FROM account_groups ORDER BY priority,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := make([]AccountGroup, 0)
	for rows.Next() {
		var group AccountGroup
		var enabled int
		if err := rows.Scan(&group.ID, &group.Name, &group.Proxy, &group.ProxyGroupID, &group.Priority, &enabled, &group.Notes); err != nil {
			return nil, err
		}
		group.Enabled = enabled != 0
		group.ProxyMode, group.ProxyLabel = "inherit", "继承账号代理"
		if group.Proxy != "" {
			group.ProxyMode, group.ProxyLabel = "custom", "自定义代理"
		} else if group.ProxyGroupID != "" {
			group.ProxyMode, group.ProxyLabel = "group", "代理组"
		}
		groups = append(groups, group)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	hasDefault := false
	for _, group := range groups {
		if group.ID == "__ungrouped__" {
			hasDefault = true
			break
		}
	}
	if !hasDefault {
		groups = append(groups, AccountGroup{
			ID: "__ungrouped__", Name: "默认分组", Priority: 2, Enabled: true,
			ProxyMode: "inherit", ProxyLabel: "继承账号代理",
		})
	}
	if includeAccountCounts {
		countRows, err := s.db.Query(`SELECT CASE WHEN json_valid(data)=1 THEN COALESCE(NULLIF(json_extract(data,'$.group_id'),''),'__ungrouped__') ELSE '__ungrouped__' END,COUNT(*) FROM upstream_accounts GROUP BY 1`)
		if err != nil {
			return nil, err
		}
		counts := make(map[string]int)
		for countRows.Next() {
			var groupID string
			var count int
			if err := countRows.Scan(&groupID, &count); err != nil {
				countRows.Close()
				return nil, err
			}
			counts[groupID] = count
		}
		if err := countRows.Err(); err != nil {
			countRows.Close()
			return nil, err
		}
		countRows.Close()
		for index := range groups {
			groups[index].AccountCount = counts[groups[index].ID]
		}
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].Priority == groups[j].Priority {
			return groups[i].ID < groups[j].ID
		}
		return groups[i].Priority < groups[j].Priority
	})
	return groups, nil
}

func (s *Store) SaveAccountGroup(input AccountGroupInput) (AccountGroup, error) {
	input.ID, input.Name = strings.TrimSpace(input.ID), strings.TrimSpace(input.Name)
	input.Proxy, input.ProxyGroupID, input.Notes = strings.TrimSpace(input.Proxy), strings.TrimSpace(input.ProxyGroupID), strings.TrimSpace(input.Notes)
	if input.Name == "" {
		return AccountGroup{}, errors.New("分组名称不能为空")
	}
	if input.ID == "" {
		randomID := make([]byte, 12)
		if _, err := rand.Read(randomID); err != nil {
			return AccountGroup{}, fmt.Errorf("生成分组编号失败：%w", err)
		}
		input.ID = "grp_" + hex.EncodeToString(randomID)
	}
	if input.ID == "__ungrouped__" {
		return AccountGroup{}, errors.New("默认分组不可修改")
	}
	if input.Priority < 1 || input.Priority > 10000 {
		return AccountGroup{}, errors.New("分组优先级必须在 1 到 10000 之间")
	}
	_, err := s.db.Exec(`INSERT INTO account_groups(id,name,proxy,proxy_group_id,priority,enabled,notes,updated_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,proxy=excluded.proxy,proxy_group_id=excluded.proxy_group_id,priority=excluded.priority,enabled=excluded.enabled,notes=excluded.notes,updated_at=excluded.updated_at`, input.ID, input.Name, input.Proxy, input.ProxyGroupID, input.Priority, input.Enabled, input.Notes, time.Now().UTC().Format(time.RFC3339))
	if err == nil {
		s.invalidateAccountGroupNameCache()
	}
	if err != nil {
		return AccountGroup{}, fmt.Errorf("保存账号分组失败：%w", err)
	}
	groups, err := s.ListAccountGroups()
	if err != nil {
		return AccountGroup{}, err
	}
	for _, group := range groups {
		if group.ID == input.ID {
			return group, nil
		}
	}
	return AccountGroup{}, sql.ErrNoRows
}

func (s *Store) DeleteAccountGroup(id string) error {
	id = strings.TrimSpace(id)
	if id == "" || id == "__ungrouped__" {
		return errors.New("默认分组不能删除")
	}
	var accountCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM upstream_accounts WHERE json_valid(data)=0 OR (json_valid(data)=1 AND COALESCE(NULLIF(json_extract(data,'$.group_id'),''),'__ungrouped__')=?)`, id).Scan(&accountCount); err != nil {
		return err
	}
	if accountCount > 0 {
		return errors.New("该分组中有账号，请先移到其他分组后再删除")
	}
	result, err := s.db.Exec(`DELETE FROM account_groups WHERE id=?`, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	s.invalidateAccountGroupNameCache()
	return nil
}

func accountText(data map[string]any, key string) string {
	value, _ := data[key].(string)
	return strings.TrimSpace(value)
}

func accountInt(data map[string]any, key string, fallback int64) int64 {
	switch value := data[key].(type) {
	case float64:
		return int64(value)
	case int:
		return int64(value)
	case int64:
		return value
	default:
		return fallback
	}
}

// AccountBool 兼容 SQLite、导入 JSON 中的布尔值、数字和字符串表示。
func AccountBool(data map[string]any, key string, fallback bool) bool {
	return accountBool(data, key, fallback)
}

// AccountImageQuotaEligible 保留未知额度账号的调度资格，只排除已确认额度为零的账号。
func AccountImageQuotaEligible(data map[string]any) bool {
	quota := accountInt(data, "quota", 0)
	unknown := accountBool(data, "image_quota_unknown", true)
	if _, exists := data["image_quota_unknown"]; !exists && quota > 0 {
		unknown = false
	}
	if unknown && quota <= 0 && accountText(data, "last_quota_estimated_empty_at") != "" {
		unknown = false
	}
	return unknown || quota > 0
}

func accountBool(data map[string]any, key string, fallback bool) bool {
	// SQLite json_set 可能把布尔值读回为 0/1 数字，导入数据也可能使用字符串。
	// 统一兼容这些表示，避免 image_quota_unknown=0 被误判为未知。
	value, ok := data[key]
	if !ok || value == nil {
		return fallback
	}
	switch typed := value.(type) {
	case bool:
		return typed
	case float64:
		return typed != 0
	case float32:
		return typed != 0
	case int:
		return typed != 0
	case int64:
		return typed != 0
	case json.Number:
		parsed, err := strconv.ParseFloat(string(typed), 64)
		if err == nil {
			return parsed != 0
		}
	case string:
		text := strings.TrimSpace(typed)
		if parsed, err := strconv.ParseBool(text); err == nil {
			return parsed
		}
		if parsed, err := strconv.ParseFloat(text, 64); err == nil {
			return parsed != 0
		}
	}
	return fallback
}

func accountTokenTimestamps(token string) (int64, int64) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return 0, 0
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, 0
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return 0, 0
	}
	timestamp := func(key string) int64 {
		value, ok := claims[key].(float64)
		if !ok || value <= 0 {
			return 0
		}
		return int64(value)
	}
	return timestamp("iat"), timestamp("exp")
}

func accountTimestampPresent(data map[string]any, key string) bool {
	switch value := data[key].(type) {
	case float64:
		return value > 0
	case int64:
		return value > 0
	case string:
		parsed, err := strconv.ParseInt(value, 10, 64)
		return err == nil && parsed > 0
	default:
		return false
	}
}

func (s *Store) invalidateAccountGroupNameCache() {
	s.accountGroupNamesMu.Lock()
	s.accountGroupNames = nil
	s.accountGroupNamesMu.Unlock()
}

func (s *Store) accountGroupName(groupID string) string {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return ""
	}
	s.accountGroupNamesMu.Lock()
	defer s.accountGroupNamesMu.Unlock()
	if s.accountGroupNames == nil {
		groups, err := s.ListAccountGroups()
		if err != nil {
			return groupID
		}
		s.accountGroupNames = make(map[string]string, len(groups))
		for _, group := range groups {
			name := strings.TrimSpace(group.Name)
			if name == "" {
				name = group.ID
			}
			s.accountGroupNames[group.ID] = name
		}
	}
	if name, ok := s.accountGroupNames[groupID]; ok {
		return name
	}
	return groupID
}

func clampAccountConcurrency(value int) int {
	if value < 1 {
		return 1
	}
	if value > 10 {
		return 10
	}
	return value
}

func effectiveAccountConcurrency(account UpstreamAccount, fallback int) int {
	raw := account.Data["concurrency"]
	if raw == nil {
		return clampAccountConcurrency(fallback)
	}
	if text, ok := raw.(string); ok {
		text = strings.TrimSpace(text)
		if text == "" {
			return clampAccountConcurrency(fallback)
		}
		parsed, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return clampAccountConcurrency(fallback)
		}
		return clampAccountConcurrency(int(parsed))
	}
	return clampAccountConcurrency(toInt(raw, fallback))
}

func accountProjection(account UpstreamAccount) map[string]any {
	return accountProjectionWithConcurrency(account, 1)
}

func (s *Store) accountProjection(account UpstreamAccount) map[string]any {
	projection := accountProjectionWithConcurrency(account, s.ImageAccountConcurrency())
	projection["image_inflight"] = s.imageAccountInflight(account.ManagementID)
	if groupID := textValue(projection["group_id"]); groupID != "" {
		projection["group_name"] = s.accountGroupName(groupID)
	}
	return projection
}

func accountDashboardStatusCategory(account UpstreamAccount) string {
	backendCategory, _, _ := accountStatusPresentation(accountText(account.Data, "status"))
	if backendCategory == "disabled" || backendCategory == "abnormal" {
		return backendCategory
	}
	_, expiresAt := accountTokenTimestamps(account.AccessToken)
	accessInvalid := strings.TrimSpace(account.AccessToken) == "" ||
		strings.EqualFold(accountText(account.Data, "last_remote_check_result"), "invalid") ||
		(expiresAt > 0 && expiresAt <= time.Now().Unix())
	refreshValid := strings.TrimSpace(account.RefreshToken) != "" &&
		!accountTimestampPresent(account.Data, "refresh_token_invalid_at")
	if accessInvalid && !refreshValid {
		return "abnormal"
	}
	return backendCategory
}

func accountStatusPresentation(status string) (category, label, tone string) {
	switch status {
	case "限流":
		return "limited", "限流", "warning"
	case "异常":
		return "abnormal", "异常", "error"
	case "禁用":
		return "disabled", "禁用", "neutral"
	default:
		return "normal", "正常", "success"
	}
}

func accountPlanLabel(raw string) string {
	key := strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.TrimSpace(raw)))
	labels := map[string]string{
		"free": "Free", "plus": "Plus", "pro": "Pro", "prolite": "ProLite",
		"team": "Team", "business": "Team", "enterprise": "Enterprise",
	}
	if label := labels[key]; label != "" {
		return label
	}
	if strings.TrimSpace(raw) == "" {
		return "未知"
	}
	return strings.TrimSpace(raw)
}

func customProxyDisplay(value string) string {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return "自定义代理"
	}
	candidate := raw
	hasScheme := strings.Contains(raw, "://")
	if !hasScheme {
		candidate = "http://" + raw
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		return "自定义代理"
	}
	host := parsed.Hostname()
	if host == "" {
		return "自定义代理"
	}
	displayHost := host
	if strings.Contains(host, ":") {
		displayHost = "[" + host + "]"
	}
	port := parsed.Port()
	if port != "" {
		displayHost += ":" + port
	}
	if hasScheme {
		return parsed.Scheme + "://" + displayHost
	}
	return displayHost
}

func projectAccountProxy(d map[string]any) (reference, mode, groupID, label string) {
	raw := accountText(d, "proxy")
	if strings.EqualFold(raw, "global") {
		raw = ""
	}
	if raw == "" {
		legacyGroup := accountText(d, "proxy_group_id")
		if strings.HasPrefix(strings.ToLower(legacyGroup), "group:") {
			legacyGroup = strings.TrimSpace(legacyGroup[len("group:"):])
		}
		if legacyGroup != "" {
			raw = "group:" + legacyGroup
		}
	}
	lowered := strings.ToLower(raw)
	switch {
	case raw == "":
		return "", "inherit", "", "使用默认出口"
	case lowered == "direct":
		return raw, "direct", "", "强制直连"
	case strings.HasPrefix(lowered, "group:"):
		groupID = strings.TrimSpace(raw[len("group:"):])
		name := groupID
		if name == "" {
			name = "-"
		}
		return raw, "group", groupID, "代理组：" + name
	case strings.HasPrefix(lowered, "profile:"):
		profileID := strings.TrimSpace(raw[len("profile:"):])
		if profileID == "" {
			profileID = "-"
		}
		return raw, "custom", "", "历史代理：" + profileID
	default:
		return "custom", "custom", "", customProxyDisplay(raw)
	}
}

func accountProjectionWithConcurrency(account UpstreamAccount, fallbackConcurrency int) map[string]any {
	d := account.Data
	backendRaw := accountText(d, "status")
	backendCategory, backendLabel, backendTone := accountStatusPresentation(backendRaw)
	issuedAt, expiresAt := accountTokenTimestamps(account.AccessToken)
	now := time.Now().Unix()
	accessStatus, accessLabel, accessTone := "valid", "AT 有效", "success"
	confirmedInvalid := strings.EqualFold(accountText(d, "last_remote_check_result"), "invalid")
	if strings.TrimSpace(account.AccessToken) == "" || confirmedInvalid || (expiresAt > 0 && expiresAt <= now) {
		accessStatus, accessLabel, accessTone = "invalid", "AT 失效", "error"
	} else if expiresAt > 0 && expiresAt-now <= 86400 {
		accessStatus, accessLabel, accessTone = "expiring", "AT 临期", "warning"
	}
	refreshStatus, refreshLabel, refreshTone := "missing", "RT 缺失", "neutral"
	if strings.TrimSpace(account.RefreshToken) != "" {
		refreshStatus, refreshLabel, refreshTone = "valid", "RT 有效", "success"
		if accountTimestampPresent(d, "refresh_token_invalid_at") {
			refreshStatus, refreshLabel, refreshTone = "invalid", "RT 失效", "error"
		}
	}
	availability, availabilityLabel, availabilityTone := "usable", "可用", "success"
	if accessStatus == "invalid" {
		if refreshStatus == "valid" {
			availability, availabilityLabel, availabilityTone = "recoverable", "可恢复", "warning"
		} else {
			availability, availabilityLabel, availabilityTone = "unavailable", "不可用", "error"
		}
	}
	category, statusLabel, tone := backendCategory, backendLabel, backendTone
	if backendCategory != "disabled" && backendCategory != "abnormal" && availability == "unavailable" {
		category, statusLabel, tone = "abnormal", "异常", "error"
	}
	remoteResult := strings.ToLower(accountText(d, "last_remote_check_result"))
	rawError := accountText(d, "last_remote_check_error")
	if rawError == "" {
		rawError = accountText(d, "last_token_refresh_error")
	}
	if rawError == "" {
		rawError = accountText(d, "last_refresh_error")
	}
	rawError = truncateText(rawError, 2000)
	reasonCode, reason := "", "账号已启用，当前凭据可调用"
	switch {
	case backendCategory == "disabled":
		reasonCode, reason = "disabled", "账号已手动禁用"
	case backendCategory == "abnormal":
		reasonCode, reason = "auth_invalid", "远程确认账号登录态已失效，账号已停用"
	case category == "abnormal":
		reasonCode, reason = "credentials_unavailable", "AT 已失效，且没有可用 RT，账号无法参与调度"
	case backendCategory == "limited":
		switch accountText(d, "last_remote_check_event") {
		case "image_quota_local_exhausted":
			reasonCode, reason = "image_quota_exhausted", "图片额度已在本地扣减至 0，等待恢复时间后同步"
		case "image_rate_limited":
			reasonCode, reason = "upstream_rate_limited", "上游图片生成触发限流，预计恢复时间到达后核验；对话仍可使用"
		case "image_quota_exhausted":
			reasonCode, reason = "image_quota_exhausted", "上游已确认图片额度用完，等待恢复时间后同步"
		default:
			reasonCode, reason = "image_quota_exhausted", "远程确认图片额度已用完"
		}
	case remoteResult == "pending":
		reasonCode, reason = "verification_pending", "正在核验账号状态"
	case remoteResult == "error" || rawError != "":
		reasonCode, reason = "remote_check_failed", "最近一次账号检测失败，尚未确认账号失效"
	case availability == "recoverable":
		reasonCode, reason = "access_token_refresh_required", "AT 已失效，将使用 RT 自动刷新"
	}
	enabled := backendCategory != "disabled" && backendCategory != "abnormal"
	available := backendCategory == "normal" && availability != "unavailable" && remoteResult != "pending"
	memoryState := "unknown"
	memoryLabel, memoryTone := "未确认", "neutral"
	if value, exists := d["memory_enabled"].(bool); exists {
		if value {
			memoryState, memoryLabel, memoryTone = "enabled", "开启", "success"
		} else {
			memoryState, memoryLabel, memoryTone = "disabled", "关闭", "neutral"
		}
	}
	memoryOperation := accountText(d, "memory_operation_status")
	if memoryOperation != "verified" && memoryOperation != "pending" && memoryOperation != "failed" {
		memoryOperation = ""
	}
	operationLabel, operationTone := "", "neutral"
	switch memoryOperation {
	case "verified":
		operationTone = "success"
	case "pending":
		operationLabel, operationTone = "待验证", "warning"
	case "failed":
		operationLabel, operationTone = "操作失败", "error"
	}
	clearStatus := accountText(d, "memory_clear_status")
	if clearStatus != "verified" && clearStatus != "pending" && clearStatus != "failed" {
		clearStatus = "never"
	}
	clearLabel, clearTone := "未操作", "neutral"
	switch clearStatus {
	case "verified":
		clearLabel, clearTone = "清空成功", "success"
	case "pending":
		clearLabel, clearTone = "待验证", "warning"
	case "failed":
		clearLabel, clearTone = "清空失败", "error"
	}
	memoryActions := []map[string]string{}
	if availability != "unavailable" {
		if memoryState != "enabled" {
			memoryActions = append(memoryActions, map[string]string{"key": "enable_memory", "label": "开启记忆"})
		}
		if memoryState != "disabled" {
			memoryActions = append(memoryActions, map[string]string{"key": "disable_memory", "label": "关闭记忆"})
		}
		memoryActions = append(memoryActions, map[string]string{"key": "refresh_memory", "label": "刷新记忆状态"}, map[string]string{"key": "clear_memory", "label": "清空记忆"})
	}
	quota := max(int64(0), int64(accountInt(d, "quota", 0)))
	quotaUnknown := accountBool(d, "image_quota_unknown", true)
	if _, exists := d["image_quota_unknown"]; !exists && quota > 0 {
		quotaUnknown = false
	}
	if quotaUnknown && quota == 0 && accountText(d, "last_quota_estimated_empty_at") != "" {
		quotaUnknown = false
	}
	plan := accountText(d, "type")
	planType := normalizeAccountType(plan)
	quotaUnlimited := quotaUnknown && (planType == "Pro" || planType == "ProLite")
	quotaState, quotaLabel := "available", fmt.Sprint(quota)
	if quotaUnlimited {
		quotaState, quotaLabel = "unlimited", "无限"
	} else if quotaUnknown {
		quotaState, quotaLabel = "unknown", "未知"
	} else if quota <= 0 {
		quotaState, quotaLabel = "exhausted", "0"
	}
	proxyReference, proxyMode, proxyGroupID, proxyLabel := projectAccountProxy(d)
	groupID := accountText(d, "group_id")
	email, userID := accountText(d, "email"), accountText(d, "user_id")
	displayName := email
	if displayName == "" {
		displayName = userID
	}
	if displayName == "" {
		displayName = account.ManagementID
	}
	source := strings.ToLower(accountText(d, "source_type"))
	if source != "codex" {
		source = "web"
	}
	sourceLabel := "Web"
	if source == "codex" {
		sourceLabel = "Codex"
	}
	planLabel := accountPlanLabel(plan)
	createdAt := accountNumericTimestamp(d, "created_at")
	if createdAt == 0 {
		createdAt = timestampSeconds(account.CreatedAt)
	}
	fileUploadRestoreAt := accountNumericTimestamp(d, "file_upload_restore_at")
	fileUploadLimitedAt := accountNumericTimestamp(d, "file_upload_limited_at")
	fileUploadLimited := fileUploadLimitedAt > 0 && (fileUploadRestoreAt == 0 || fileUploadRestoreAt > now)
	var lastTokenRefreshError any
	if value := truncateText(accountText(d, "last_token_refresh_error"), 2000); value != "" {
		lastTokenRefreshError = value
	}
	return map[string]any{
		"id": account.ManagementID, "email": email, "user_id": userID, "display_name": displayName,
		"plan": plan, "plan_label": planLabel, "source": source, "source_label": sourceLabel,
		"source_plan_label": sourceLabel + " / " + planLabel,
		"memory_state":      memoryState, "memory_label": memoryLabel, "memory_tone": memoryTone,
		"memory_checked_at": nullableAccountTimestamp(accountNumericTimestamp(d, "memory_checked_at")), "memory_operation_status": memoryOperation,
		"memory_operation_label": operationLabel, "memory_operation_tone": operationTone,
		"memory_operation_error": truncateText(accountText(d, "memory_operation_error"), 2000), "memory_operation_at": nullableAccountTimestamp(accountNumericTimestamp(d, "memory_operation_at")),
		"memory_clear_status": clearStatus, "memory_clear_label": clearLabel, "memory_clear_tone": clearTone,
		"memory_clear_at": nullableAccountTimestamp(accountNumericTimestamp(d, "memory_clear_at")), "memory_cleared_at": nullableAccountTimestamp(accountNumericTimestamp(d, "memory_cleared_at")),
		"memory_clear_error": truncateText(accountText(d, "memory_clear_error"), 2000), "memory_actions": memoryActions,
		"backend_status": backendLabel, "status_category": category, "status_label": statusLabel, "status_tone": tone,
		"status_reason_code": reasonCode, "status_reason": reason,
		"status_raw_error": rawError, "enabled": enabled,
		"enabled_action":       map[bool]string{true: "disable", false: "enable"}[enabled],
		"enabled_action_label": map[bool]string{true: "停用账号", false: "恢复启用"}[enabled], "available": available,
		"access_token_status": accessStatus, "access_token_label": accessLabel, "access_token_tone": accessTone,
		"access_token_issued_at": nullableAccountTimestamp(issuedAt), "access_token_expires_at": nullableAccountTimestamp(expiresAt),
		"refresh_token_status": refreshStatus, "refresh_token_label": refreshLabel, "refresh_token_tone": refreshTone,
		"can_refresh_access_token": refreshStatus == "valid", "credential_availability": availability,
		"credential_availability_label": availabilityLabel, "credential_availability_tone": availabilityTone,
		"refresh_token_invalid_at": nullableAccountTimestamp(accountNumericTimestamp(d, "refresh_token_invalid_at")), "last_token_refresh_at": nullableAccountTimestamp(accountNumericTimestamp(d, "last_token_refresh_at")),
		"last_token_refresh_error": lastTokenRefreshError, "last_token_refresh_error_at": nullableAccountTimestamp(accountNumericTimestamp(d, "last_token_refresh_error_at")),
		"quota_remaining": quota, "quota_unknown": quotaUnknown, "quota_unlimited": quotaUnlimited,
		"quota_state": quotaState, "quota_label": quotaLabel, "quota_reset_at": nullableAccountTimestamp(accountNumericTimestamp(d, "restore_at")),
		"file_upload_limited": fileUploadLimited, "file_upload_restore_at": nullableAccountTimestamp(fileUploadRestoreAt),
		"concurrency": effectiveAccountConcurrency(account, fallbackConcurrency), "group_id": groupID, "group_name": accountText(d, "group_name"),
		"proxy": proxyReference, "proxy_mode": proxyMode, "proxy_group_id": proxyGroupID,
		"proxy_label": proxyLabel, "success_count": max(0, accountInt(d, "success", 0)), "failure_count": max(0, accountInt(d, "fail", 0)),
		"image_inflight": max(0, accountInt(d, "image_inflight", 0)), "last_remote_check_result": accountText(d, "last_remote_check_result"),
		"last_remote_check_attempt_at": nullableAccountTimestamp(accountNumericTimestamp(d, "last_remote_check_attempt_at")), "last_remote_checked_at": nullableAccountTimestamp(accountNumericTimestamp(d, "last_remote_checked_at")),
		"created_at": nullableAccountTimestamp(createdAt), "last_used_at": nullableAccountTimestamp(accountNumericTimestamp(d, "last_used_at")),
	}
}

func nullableAccountTimestamp(value int64) any {
	if value <= 0 {
		return nil
	}
	return value
}

// UpstreamAccount 保存本地账号原始业务数据。凭据只用于 Go 服务本地调度，
// 不直接作为管理列表响应的一部分。
type UpstreamAccount struct {
	RowID        int64          `json:"-"`
	ManagementID string         `json:"management_id"`
	AccessToken  string         `json:"access_token"`
	RefreshToken string         `json:"refresh_token,omitempty"`
	Data         map[string]any `json:"data"`
	CreatedAt    string         `json:"created_at"`
	UpdatedAt    string         `json:"updated_at"`
}

func managementIDForToken(token string) string {
	digest := sha256.Sum256([]byte(token))
	return "acct_" + hex.EncodeToString(digest[:])[:24]
}

func (s *Store) SaveUpstreamAccount(token string, data map[string]any) (UpstreamAccount, bool, error) {
	account, inserted, err := saveUpstreamAccount(s.db, token, data)
	if err == nil {
		s.clearDeletedImageAccountQuotaMarker(account.ManagementID)
	}
	return account, inserted, err
}

func saveUpstreamAccount(db upstreamAccountSQLExecutor, token string, data map[string]any) (UpstreamAccount, bool, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return UpstreamAccount{}, false, errors.New("Access Token 不能为空")
	}
	if data == nil {
		data = map[string]any{}
	}
	copyData := make(map[string]any, len(data)+3)
	for key, value := range data {
		copyData[key] = value
	}
	// 导入更新只覆盖本次提供的字段，保留已有的额度、状态和运行时诊断。
	// 这样普通 JSON、完整备份和远程导入都不会因为字段缺失而清空账号生命周期。
	managementID := managementIDForToken(token)
	var existingData map[string]any
	var existingCreatedAt string
	encodedExisting := ""
	lookupErr := db.QueryRow(`SELECT data,created_at FROM upstream_accounts WHERE management_id=?`, managementID).Scan(&encodedExisting, &existingCreatedAt)
	if lookupErr == nil {
		_ = json.Unmarshal([]byte(encodedExisting), &existingData)
		if existingData != nil {
			merged := make(map[string]any, len(existingData)+len(copyData))
			for key, value := range existingData {
				merged[key] = value
			}
			for key, value := range copyData {
				merged[key] = value
			}
			copyData = merged
		}
	} else if !errors.Is(lookupErr, sql.ErrNoRows) {
		return UpstreamAccount{}, false, fmt.Errorf("读取已有账号失败：%w", lookupErr)
	}
	copyData["access_token"] = token
	if _, exists := copyData["status"]; !exists {
		copyData["status"] = "正常"
	}
	if _, exists := copyData["source_type"]; !exists {
		copyData["source_type"] = "web"
	}
	if raw, exists := copyData["concurrency"]; exists {
		if raw == nil || strings.TrimSpace(fmt.Sprint(raw)) == "" {
			delete(copyData, "concurrency")
		} else {
			copyData["concurrency"] = effectiveAccountConcurrency(UpstreamAccount{Data: copyData}, 1)
		}
	}
	encoded, err := json.Marshal(copyData)
	if err != nil {
		return UpstreamAccount{}, false, fmt.Errorf("账号数据编码失败：%w", err)
	}
	refreshToken, _ := copyData["refresh_token"].(string)
	now := time.Now().UTC().Format(time.RFC3339)
	if lookupErr == nil {
		updated, err := db.Exec(`UPDATE upstream_accounts SET access_token=?,refresh_token=?,data=?,updated_at=? WHERE management_id=?`, token, refreshToken, string(encoded), now, managementID)
		if err != nil {
			return UpstreamAccount{}, false, fmt.Errorf("保存账号失败：%w", err)
		}
		updatedCount, err := updated.RowsAffected()
		if err != nil {
			return UpstreamAccount{}, false, err
		}
		if updatedCount != 1 {
			return UpstreamAccount{}, false, sql.ErrNoRows
		}
		return UpstreamAccount{ManagementID: managementID, AccessToken: token, RefreshToken: refreshToken, Data: copyData, CreatedAt: existingCreatedAt, UpdatedAt: now}, false, nil
	}
	result, err := db.Exec(`INSERT OR IGNORE INTO upstream_accounts(management_id,access_token,refresh_token,data,created_at,updated_at) VALUES(?,?,?,?,?,?)`, managementID, token, refreshToken, string(encoded), now, now)
	if err != nil {
		return UpstreamAccount{}, false, fmt.Errorf("保存账号失败：%w", err)
	}
	insertedCount, err := result.RowsAffected()
	if err != nil {
		return UpstreamAccount{}, false, err
	}
	if insertedCount == 1 {
		return UpstreamAccount{ManagementID: managementID, AccessToken: token, RefreshToken: refreshToken, Data: copyData, CreatedAt: now, UpdatedAt: now}, true, nil
	}
	updated, err := db.Exec(`UPDATE upstream_accounts SET access_token=?,refresh_token=?,data=?,updated_at=? WHERE management_id=?`, token, refreshToken, string(encoded), now, managementID)
	if err != nil {
		return UpstreamAccount{}, false, fmt.Errorf("保存账号失败：%w", err)
	}
	updatedCount, err := updated.RowsAffected()
	if err != nil {
		return UpstreamAccount{}, false, err
	}
	if updatedCount != 1 {
		return UpstreamAccount{}, false, sql.ErrNoRows
	}
	createdAt := existingCreatedAt
	if createdAt == "" {
		if err := db.QueryRow(`SELECT created_at FROM upstream_accounts WHERE management_id=?`, managementID).Scan(&createdAt); err != nil {
			return UpstreamAccount{}, false, err
		}
	}
	return UpstreamAccount{ManagementID: managementID, AccessToken: token, RefreshToken: refreshToken, Data: copyData, CreatedAt: createdAt, UpdatedAt: now}, false, nil
}

// SaveUpstreamAccountBatch 在一个小事务中保存一批导入账号，避免逐条提交造成写入高峰。
func (s *Store) SaveUpstreamAccountBatch(inputs []upstreamAccountImportInput) ([]upstreamAccountSaveResult, error) {
	if len(inputs) == 0 || len(inputs) > upstreamAccountBatchSize {
		return nil, errors.New("账号导入批次大小无效")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	results := make([]upstreamAccountSaveResult, 0, len(inputs))
	for _, input := range inputs {
		account, inserted, err := saveUpstreamAccount(tx, input.Token, input.Data)
		if err != nil {
			return nil, err
		}
		results = append(results, upstreamAccountSaveResult{Account: account, Inserted: inserted})
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.imageAccountQuotaMu.Lock()
	for _, result := range results {
		delete(s.imageAccountQuotaDeleted, result.Account.ManagementID)
	}
	s.imageAccountQuotaMu.Unlock()
	return results, nil
}

func (s *Store) ListUpstreamAccounts() ([]UpstreamAccount, error) {
	rows, err := s.db.Query(`SELECT rowid,management_id,access_token,refresh_token,data,created_at,updated_at FROM upstream_accounts ORDER BY created_at ASC,rowid ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := make([]UpstreamAccount, 0)
	for rows.Next() {
		var account UpstreamAccount
		var encoded string
		if err := rows.Scan(&account.RowID, &account.ManagementID, &account.AccessToken, &account.RefreshToken, &encoded, &account.CreatedAt, &account.UpdatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(encoded), &account.Data); err != nil {
			return nil, fmt.Errorf("账号 %s 数据损坏：%w", account.ManagementID, err)
		}
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
}

// ListUpstreamAccountIDs 只读取账号标识，供后台巡检等需要逐条加载详情的任务使用。
func (s *Store) ListUpstreamAccountIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT management_id FROM upstream_accounts ORDER BY created_at ASC,rowid ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// FindUpstreamAccountByScope 按来源和套餐查找第一个匹配账号，只保留当前扫描行。
func (s *Store) FindUpstreamAccountByScope(source, plan string) (UpstreamAccount, bool, error) {
	rows, err := s.db.Query(`SELECT rowid,management_id,access_token,refresh_token,data,created_at,updated_at FROM upstream_accounts ORDER BY created_at ASC,rowid ASC`)
	if err != nil {
		return UpstreamAccount{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var account UpstreamAccount
		var encoded string
		if err := rows.Scan(&account.RowID, &account.ManagementID, &account.AccessToken, &account.RefreshToken, &encoded, &account.CreatedAt, &account.UpdatedAt); err != nil {
			return UpstreamAccount{}, false, err
		}
		if err := json.Unmarshal([]byte(encoded), &account.Data); err != nil {
			return UpstreamAccount{}, false, fmt.Errorf("账号 %s 数据损坏：%w", account.ManagementID, err)
		}
		accountSource := accountText(account.Data, "source_type")
		if accountSource == "" {
			accountSource = "web"
		}
		accountPlan := accountText(account.Data, "type")
		if accountPlan == "" {
			accountPlan = "unknown"
		}
		if strings.EqualFold(accountSource, source) && strings.EqualFold(accountPlan, plan) {
			return account, true, nil
		}
	}
	return UpstreamAccount{}, false, rows.Err()
}

// ListUpstreamAccountBatch 按创建时间和编号游标读取一页账号，供长任务分批遍历。
func (s *Store) ListUpstreamAccountBatch(ctx context.Context, afterCreatedAt string, afterRowID int64, limit int) ([]UpstreamAccount, error) {
	if limit < 1 || limit > upstreamAccountBatchSize {
		limit = upstreamAccountBatchSize
	}
	query := `SELECT rowid,management_id,access_token,refresh_token,data,created_at,updated_at FROM upstream_accounts`
	args := []any{}
	if afterCreatedAt != "" || afterRowID > 0 {
		query += ` WHERE created_at>? OR (created_at=? AND rowid>?)`
		args = append(args, afterCreatedAt, afterCreatedAt, afterRowID)
	}
	query += ` ORDER BY created_at ASC,rowid ASC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := make([]UpstreamAccount, 0, limit)
	for rows.Next() {
		var account UpstreamAccount
		var encoded string
		if err := rows.Scan(&account.RowID, &account.ManagementID, &account.AccessToken, &account.RefreshToken, &encoded, &account.CreatedAt, &account.UpdatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(encoded), &account.Data); err != nil {
			return nil, fmt.Errorf("账号 %s 数据损坏：%w", account.ManagementID, err)
		}
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
}

// ForEachUpstreamAccount 每批读取有限账号并在读取结束后再调用处理器，避免长时间占用数据库游标。
func (s *Store) ForEachUpstreamAccount(ctx context.Context, visit func(UpstreamAccount) error) error {
	afterCreatedAt := ""
	var afterRowID int64
	for {
		accounts, err := s.ListUpstreamAccountBatch(ctx, afterCreatedAt, afterRowID, upstreamAccountBatchSize)
		if err != nil {
			return err
		}
		if len(accounts) == 0 {
			return nil
		}
		for _, account := range accounts {
			if err := visit(account); err != nil {
				return err
			}
		}
		last := accounts[len(accounts)-1]
		afterCreatedAt, afterRowID = last.CreatedAt, last.RowID
		if len(accounts) < upstreamAccountBatchSize {
			return nil
		}
	}
}

func (s *Store) GetUpstreamAccount(id string) (UpstreamAccount, error) {
	var account UpstreamAccount
	var encoded string
	err := s.db.QueryRow(`SELECT management_id,access_token,refresh_token,data,created_at,updated_at FROM upstream_accounts WHERE management_id=?`, strings.ToLower(strings.TrimSpace(id))).Scan(&account.ManagementID, &account.AccessToken, &account.RefreshToken, &encoded, &account.CreatedAt, &account.UpdatedAt)
	if err != nil {
		return UpstreamAccount{}, err
	}
	if err := json.Unmarshal([]byte(encoded), &account.Data); err != nil {
		return UpstreamAccount{}, fmt.Errorf("账号数据损坏：%w", err)
	}
	return account, nil
}

// GetUpstreamAccountsByIDs 按编号一次读取有限数量账号，避免导入结果逐个查询。
func (s *Store) GetUpstreamAccountsByIDs(ids []string) (map[string]UpstreamAccount, error) {
	accounts := make(map[string]UpstreamAccount, len(ids))
	if len(ids) == 0 {
		return accounts, nil
	}
	if len(ids) > upstreamAccountBatchSize {
		return nil, errors.New("账号读取批次大小无效")
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for index, id := range ids {
		args[index] = strings.ToLower(strings.TrimSpace(id))
	}
	rows, err := s.db.Query(`SELECT rowid,management_id,access_token,refresh_token,data,created_at,updated_at FROM upstream_accounts WHERE management_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var account UpstreamAccount
		var encoded string
		if err := rows.Scan(&account.RowID, &account.ManagementID, &account.AccessToken, &account.RefreshToken, &encoded, &account.CreatedAt, &account.UpdatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(encoded), &account.Data); err != nil {
			return nil, fmt.Errorf("账号 %s 数据损坏：%w", account.ManagementID, err)
		}
		accounts[account.ManagementID] = account
	}
	return accounts, rows.Err()
}

func (s *Store) GetUpstreamAccountByToken(token string) (UpstreamAccount, error) {
	var account UpstreamAccount
	var encoded string
	err := s.db.QueryRow(`SELECT management_id,access_token,refresh_token,data,created_at,updated_at FROM upstream_accounts WHERE access_token=?`, strings.TrimSpace(token)).Scan(&account.ManagementID, &account.AccessToken, &account.RefreshToken, &encoded, &account.CreatedAt, &account.UpdatedAt)
	if err != nil {
		return UpstreamAccount{}, err
	}
	if err := json.Unmarshal([]byte(encoded), &account.Data); err != nil {
		return UpstreamAccount{}, fmt.Errorf("账号数据损坏：%w", err)
	}
	return account, nil
}

func (s *Store) DeleteUpstreamAccount(id string) error {
	id = strings.ToLower(strings.TrimSpace(id))
	s.imageAccountQuotaMu.Lock()
	if s.imageAccountQuotaDeleted == nil {
		s.imageAccountQuotaDeleted = make(map[string]bool)
	}
	s.imageAccountQuotaDeleted[id] = false
	s.imageAccountQuotaMu.Unlock()
	result, err := s.db.Exec(`DELETE FROM upstream_accounts WHERE management_id=?`, id)
	if err != nil {
		s.clearDeletedImageAccountQuotaMarker(id)
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		s.clearDeletedImageAccountQuotaMarker(id)
		return err
	}
	if count == 0 {
		s.clearDeletedImageAccountQuotaMarker(id)
		return sql.ErrNoRows
	}
	s.imageAccountQuotaMu.Lock()
	s.markImageAccountQuotaDeletedLocked(id)
	s.imageAccountQuotaMu.Unlock()
	s.accountSyncLocks.Delete(id)
	return nil
}

// DeleteUpstreamAccountBatch 在单个短事务中删除有限数量的账号。
func (s *Store) DeleteUpstreamAccountBatch(ids []string) ([]string, error) {
	uniqueIDs := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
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
		return []string{}, nil
	}
	s.imageAccountQuotaMu.Lock()
	if s.imageAccountQuotaDeleted == nil {
		s.imageAccountQuotaDeleted = make(map[string]bool)
	}
	for _, id := range uniqueIDs {
		s.imageAccountQuotaDeleted[id] = false
	}
	s.imageAccountQuotaMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		for _, id := range uniqueIDs {
			s.clearDeletedImageAccountQuotaMarker(id)
		}
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			for _, id := range uniqueIDs {
				s.clearDeletedImageAccountQuotaMarker(id)
			}
		}
	}()
	defer tx.Rollback()
	deleted := make([]string, 0, len(uniqueIDs))
	for _, id := range uniqueIDs {
		result, err := tx.Exec(`DELETE FROM upstream_accounts WHERE management_id=?`, id)
		if err != nil {
			return nil, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if count > 0 {
			deleted = append(deleted, id)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	deletedSet := make(map[string]struct{}, len(deleted))
	for _, id := range deleted {
		deletedSet[id] = struct{}{}
	}
	for _, id := range uniqueIDs {
		s.imageAccountQuotaMu.Lock()
		if _, ok := deletedSet[id]; ok {
			s.markImageAccountQuotaDeletedLocked(id)
		} else {
			delete(s.imageAccountQuotaDeleted, id)
		}
		s.imageAccountQuotaMu.Unlock()
	}
	for _, id := range deleted {
		s.accountSyncLocks.Delete(id)
		s.imageAccountSlots.Delete(id)
	}
	return deleted, nil
}

// BatchUpdateUpstreamAccountGroup 在一个短事务中更新一批账号的分组。
func (s *Store) BatchUpdateUpstreamAccountGroup(ids []string, groupID string) ([]string, []string, error) {
	uniqueIDs := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	updated, missing := make([]string, 0, len(uniqueIDs)), make([]string, 0)
	now := time.Now().UTC().Format(time.RFC3339)
	for _, id := range uniqueIDs {
		result, err := tx.Exec(`UPDATE upstream_accounts SET data=json_set(data,'$.group_id',?),updated_at=? WHERE management_id=?`, groupID, now, id)
		if err != nil {
			return nil, nil, fmt.Errorf("更新账号 %s 分组失败：%w", id, err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, nil, err
		}
		if count == 0 {
			missing = append(missing, id)
			continue
		}
		updated = append(updated, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return updated, missing, nil
}

func (s *Store) BatchUpdateUpstreamAccountStatus(ids []string, status string) ([]string, []string, error) {
	if status != "正常" && status != "限流" && status != "异常" && status != "禁用" {
		return nil, nil, errors.New("账号状态无效")
	}
	uniqueIDs := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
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
		return nil, nil, errors.New("请先选择要修改的账号")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	updated := make([]string, 0, len(uniqueIDs))
	missing := make([]string, 0)
	now := time.Now().UTC().Format(time.RFC3339)
	for _, id := range uniqueIDs {
		result, err := tx.Exec(`UPDATE upstream_accounts SET data=json_set(data,'$.status',?),updated_at=? WHERE management_id=?`, status, now, id)
		if err != nil {
			return nil, nil, fmt.Errorf("更新账号 %s 状态失败：%w", id, err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, nil, err
		}
		if count == 0 {
			missing = append(missing, id)
			continue
		}
		updated = append(updated, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return updated, missing, nil
}
