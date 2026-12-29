package admin

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"chatgptapi/internal/chatgpt"
)

type accountSelection struct {
	Mode        string   `json:"mode"`
	AccountIDs  []string `json:"account_ids"`
	Excluded    []string `json:"excluded_account_ids"`
	Keyword     string   `json:"keyword"`
	Status      string   `json:"status"`
	GroupID     string   `json:"group_id"`
	MemoryState string   `json:"memory_state"`
}
type accountTarget struct {
	Account    UpstreamAccount
	Projection map[string]any
}

func (h *Handler) serveAccountsV2(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	switch {
	case r.URL.Path == "/api/accounts" && r.Method == http.MethodGet:
		h.listAccountsV2(w, r)
		return
	case r.URL.Path == "/api/accounts" && r.Method == http.MethodPost:
		h.importAccounts(w, r)
		return
	case r.URL.Path == "/api/accounts" && r.Method == http.MethodDelete:
		h.deleteAccounts(w, r)
		return
	case r.URL.Path == "/api/accounts/selection-preview" && r.Method == http.MethodPost:
		h.previewAccountSelection(w, r)
		return
	case r.URL.Path == "/api/accounts/session-json-auto-import":
		h.sessionAutoImport(w, r)
		return
	case r.URL.Path == "/api/accounts/import-cleanup" && r.Method == http.MethodPost:
		h.importCleanup(w, r)
		return
	case (r.URL.Path == "/api/accounts/refresh-access-token" || r.URL.Path == "/api/accounts/sync" || r.URL.Path == "/api/accounts/refresh") && r.Method == http.MethodPost:
		h.accountRemoteOperation(w, r)
		return
	case strings.HasPrefix(r.URL.Path, "/api/accounts/operations/") || strings.HasPrefix(r.URL.Path, "/api/accounts/refresh/progress/"):
		h.accountProgress(w, r)
		return
	case r.URL.Path == "/api/accounts/export" && r.Method == http.MethodPost:
		h.exportAccounts(w, r)
		return
	case r.URL.Path == "/api/accounts/update" && r.Method == http.MethodPost:
		h.updateAccount(w, r)
		return
	case r.URL.Path == "/api/accounts/batch-update" && r.Method == http.MethodPost:
		h.batchUpdateAccounts(w, r)
		return
	case r.URL.Path == "/api/accounts/memory" && r.Method == http.MethodPost:
		h.manageAccountMemory(w, r)
		return
	case r.URL.Path == "/api/accounts/group" && r.Method == http.MethodPost:
		h.bindAccountsGroup(w, r)
		return
	case r.URL.Path == "/api/accounts/oauth/start" && r.Method == http.MethodPost:
		h.startOAuth(w, r)
		return
	case r.URL.Path == "/api/accounts/oauth/finish" && r.Method == http.MethodPost:
		h.finishOAuth(w, r)
		return
	case strings.HasPrefix(r.URL.Path, "/api/accounts/"):
		h.accountByIDV2(w, r)
		return
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
	}
}

func (h *Handler) listAccountsV2(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if size < 1 {
		size = 500
	}
	if size > 500 {
		size = 500
	}
	keyword := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("keyword")))
	status := r.URL.Query().Get("status")
	groupID := r.URL.Query().Get("group_id")
	memory := r.URL.Query().Get("memory_state")
	start := int(^uint(0) >> 1)
	if page-1 <= start/size {
		start = (page - 1) * size
	}
	// 先读取投影依赖，避免遍历期间再次占用 SQLite 连接。
	fallbackConcurrency := h.store.ImageAccountConcurrency()
	groups, err := h.store.ListAccountGroupsWithoutCounts()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	groupNames := make(map[string]string, len(groups))
	for _, group := range groups {
		name := strings.TrimSpace(group.Name)
		if name == "" {
			name = group.ID
		}
		groupNames[group.ID] = name
	}
	filtered := make([]map[string]any, 0, size)
	candidates := make([]accountTarget, 0)
	allTotal := 0
	err = h.store.ForEachUpstreamAccount(r.Context(), func(item UpstreamAccount) error {
		projection := accountProjectionWithConcurrency(item, fallbackConcurrency)
		projection["image_inflight"] = h.store.imageAccountInflight(item.ManagementID)
		if id := textValue(projection["group_id"]); id != "" {
			name, ok := groupNames[id]
			if !ok {
				name = id
			}
			projection["group_name"] = name
		}
		allTotal++
		if keyword != "" && !strings.Contains(strings.ToLower(fmt.Sprint(projection["email"])+" "+fmt.Sprint(projection["user_id"])+" "+fmt.Sprint(projection["display_name"])), keyword) {
			return nil
		}
		if status != "" && status != "all" && projection["status_category"] != status {
			return nil
		}
		if groupID != "" && groupID != "all" && projection["group_id"] != groupID {
			return nil
		}
		if memory != "" && memory != "all" && projection["memory_state"] != memory {
			return nil
		}
		candidates = append(candidates, accountTarget{Account: item, Projection: projection})
		return nil
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	groupPriorities := make(map[string]int, len(groups))
	for _, group := range groups {
		groupPriorities[group.ID] = group.Priority
	}
	maxPriority := int(^uint(0) >> 1)
	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := candidates[i].Account, candidates[j].Account
		leftGroup, rightGroup := textValue(candidates[i].Projection["group_id"]), textValue(candidates[j].Projection["group_id"])
		if leftGroup == "" { leftGroup = "__ungrouped__" }
		if rightGroup == "" { rightGroup = "__ungrouped__" }
		leftPriority, leftOK := groupPriorities[leftGroup]
		rightPriority, rightOK := groupPriorities[rightGroup]
		if !leftOK { leftPriority = maxPriority }
		if !rightOK { rightPriority = maxPriority }
		if leftPriority != rightPriority { return leftPriority < rightPriority }
		if left.CreatedAt != right.CreatedAt { return left.CreatedAt < right.CreatedAt }
		if left.RowID != right.RowID { return left.RowID < right.RowID }
		return left.ManagementID < right.ManagementID
	})
	matched := len(candidates)
	if start < matched {
		end := start + size
		if end > matched { end = matched }
		for _, item := range candidates[start:end] { filtered = append(filtered, item.Projection) }
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": filtered, "total": matched, "all_total": allTotal, "page": page, "page_size": size})
}

func (h *Handler) resolveSelection(body map[string]any) ([]accountTarget, []map[string]string, error) {
	scope := accountSelection{}
	if raw, ok := body["selection"].(map[string]any); ok {
		encoded, _ := json.Marshal(raw)
		_ = json.Unmarshal(encoded, &scope)
	}
	if raw, ok := body["account_ids"].([]any); ok {
		for _, v := range raw {
			scope.AccountIDs = append(scope.AccountIDs, textValue(v))
		}
	}
	if raw, ok := body["access_tokens"].([]any); ok {
		for _, v := range raw {
			scope.AccountIDs = append(scope.AccountIDs, managementIDForToken(textValue(v)))
		}
	}
	if raw, ok := body["tokens"].([]any); ok {
		for _, v := range raw {
			if token := textValue(v); token != "" {
				scope.AccountIDs = append(scope.AccountIDs, managementIDForToken(token))
			}
		}
	}
	if scope.Mode == "" {
		if len(scope.AccountIDs) > 0 {
			scope.Mode = "explicit"
		} else {
			scope.Mode = "all"
		}
	}
	selected := map[string]bool{}
	for _, id := range scope.AccountIDs {
		selected[id] = true
	}
	excluded := map[string]bool{}
	for _, id := range scope.Excluded {
		excluded[id] = true
	}
	targets := []accountTarget{}
	found := map[string]bool{}
	err := h.store.ForEachUpstreamAccount(context.Background(), func(item UpstreamAccount) error {
		projection := h.store.accountProjection(item)
		include := false
		switch scope.Mode {
		case "all":
			include = true
		case "explicit":
			include = selected[item.ManagementID]
		case "filter":
			include = true
			if scope.Keyword != "" && !strings.Contains(strings.ToLower(fmt.Sprint(projection["email"])+" "+fmt.Sprint(projection["user_id"])+" "+fmt.Sprint(projection["display_name"])), strings.ToLower(scope.Keyword)) {
				include = false
			}
			if scope.Status != "" && scope.Status != "all" && projection["status_category"] != scope.Status {
				include = false
			}
			if scope.GroupID != "" && scope.GroupID != "all" && projection["group_id"] != scope.GroupID {
				include = false
			}
			if scope.MemoryState != "" && scope.MemoryState != "all" && projection["memory_state"] != scope.MemoryState {
				include = false
			}
		}
		if excluded[item.ManagementID] {
			include = false
		}
		if include {
			targets = append(targets, accountTarget{Account: item, Projection: projection})
			found[item.ManagementID] = true
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	missing := []map[string]string{}
	for _, id := range scope.AccountIDs {
		if !found[id] {
			missing = append(missing, map[string]string{"id": id, "code": "account_not_found", "message": "账号不存在"})
		}
	}
	return targets, missing, nil
}

func (h *Handler) previewAccountSelection(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	targets, missing, err := h.resolveSelection(body)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	ids := make([]string, 0, len(targets))
	for _, target := range targets {
		ids = append(ids, target.Account.ManagementID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"matching_count": len(targets), "selected_count": len(targets), "selected_ids": ids, "excluded_account_ids": []string{}, "errors": missing})
}

func (h *Handler) importAccounts(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Tokens          []string         `json:"tokens"`
		Accounts        []map[string]any `json:"accounts"`
		SyncAfterImport *bool            `json:"sync_after_import"`
		Refresh         *bool            `json:"refresh"`
		Restore         bool             `json:"restore"`
		TargetGroupID   *string          `json:"target_group_id"`
		ReturnItems     bool             `json:"return_items"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	syncAfter := true
	if input.SyncAfterImport != nil {
		syncAfter = *input.SyncAfterImport
	} else if input.Refresh != nil {
		syncAfter = *input.Refresh
	}
	type target struct {
		token string
		data  map[string]any
	}
	targets := []target{}
	seen := map[string]bool{}
	for _, account := range input.Accounts {
		account = normalizeImportedAccountData(account, input.Restore)
		token := firstText(account, "access_token", "accessToken", "token")
		if token == "" || seen[token] {
			continue
		}
		seen[token] = true
		targets = append(targets, target{token: token, data: account})
	}
	for _, token := range input.Tokens {
		token = strings.TrimSpace(token)
		if token != "" && !seen[token] {
			seen[token] = true
			targets = append(targets, target{token: token, data: normalizeImportedAccountData(map[string]any{"access_token": token}, input.Restore)})
		}
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "没有可导入的 Access Token"})
		return
	}
	items := []map[string]any{}
	added, skipped, synced := 0, 0, 0
	errorsList := []map[string]string{}
	updatedIDs := []string{}
	savedAccounts := []UpstreamAccount{}
	effective, _, _, _ := h.store.settingsSnapshot()
	concurrency := toInt(effective["account_processing_concurrency"], 30)
	if concurrency < 1 {
		concurrency = 1
	}
	for start := 0; start < len(targets); start += upstreamAccountBatchSize {
		end := min(start+upstreamAccountBatchSize, len(targets))
		batch := make([]upstreamAccountImportInput, 0, end-start)
		for _, target := range targets[start:end] {
			if input.TargetGroupID != nil {
				groupID := strings.TrimSpace(*input.TargetGroupID)
				if groupID == "__ungrouped__" {
					groupID = ""
				}
				target.data["group_id"] = groupID
			}
			batch = append(batch, upstreamAccountImportInput{Token: target.token, Data: target.data})
		}
		results, err := h.store.SaveUpstreamAccountBatch(batch)
		if err != nil {
			for _, target := range targets[start:end] {
				errorsList = append(errorsList, map[string]string{"id": managementIDForToken(target.token), "code": "import_failed", "message": err.Error()})
			}
			continue
		}
		for _, result := range results {
			if result.Inserted {
				added++
			} else {
				skipped++
			}
			savedAccounts = append(savedAccounts, result.Account)
			updatedIDs = append(updatedIDs, result.Account.ManagementID)
		}
	}
	if syncAfter && len(savedAccounts) > 0 {
		batchConcurrency := min(concurrency, len(savedAccounts))
		sem := make(chan struct{}, batchConcurrency)
		var waitGroup sync.WaitGroup
		var resultMu sync.Mutex
		for _, account := range savedAccounts {
			waitGroup.Add(1)
			sem <- struct{}{}
			go func(account UpstreamAccount) {
				defer waitGroup.Done()
				defer func() { <-sem }()
				syncErr := h.syncAccount(&account)
				resultMu.Lock()
				defer resultMu.Unlock()
				if syncErr != nil {
					errorsList = append(errorsList, map[string]string{"id": account.ManagementID, "code": "sync_failed", "message": syncErr.Error()})
				} else {
					synced++
				}
			}(account)
		}
		waitGroup.Wait()
	}
	if input.ReturnItems {
		for start := 0; start < len(savedAccounts); start += upstreamAccountBatchSize {
			end := min(start+upstreamAccountBatchSize, len(savedAccounts))
			ids := make([]string, 0, end-start)
			for _, account := range savedAccounts[start:end] {
				ids = append(ids, account.ManagementID)
			}
			updated, err := h.store.GetUpstreamAccountsByIDs(ids)
			for _, account := range savedAccounts[start:end] {
				if err == nil {
					if current, ok := updated[account.ManagementID]; ok {
						account = current
					}
				}
				items = append(items, h.store.accountProjection(account))
			}
		}
	}
	payload := accountMutationPayload(added, skipped, synced, 0, 0, len(errorsList), items, updatedIDs, errorsList, "导入完成", "账号导入完成")
	if !input.ReturnItems {
		delete(payload, "items")
	}
	writeJSON(w, http.StatusOK, payload)
}

func firstText(source map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := textValue(source[key]); value != "" {
			return value
		}
	}
	return ""
}
func accountMutationPayload(added, skipped, synced, refreshed, updated, removed int, items []map[string]any, updatedIDs []string, errorsList []map[string]string, label, message string) map[string]any {
	if updatedIDs == nil {
		updatedIDs = []string{}
	}
	tone := "success"
	if len(errorsList) > 0 {
		tone = "warning"
	}
	if len(errorsList) > 0 && added == 0 && updated == 0 && synced == 0 {
		tone = "danger"
	}
	events := make([]map[string]any, 0, len(items))
	for index, item := range items {
		events = append(events, map[string]any{"sequence": index + 1, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "account_id": item["id"], "account_label": item["display_name"], "action": "mutation", "status": "success", "tone": "success", "message": message})
	}
	return map[string]any{"added": added, "skipped": skipped, "synced": synced, "refreshed": refreshed, "updated": updated, "removed": removed, "updated_ids": updatedIDs, "removed_ids": []string{}, "errors": errorsList, "events": events, "status_label": label, "tone": tone, "message": message, "summary_items": []any{map[string]any{"key": "updated", "label": "已处理", "value": updated + added + synced + refreshed, "tone": "success"}, map[string]any{"key": "failed", "label": "失败", "value": len(errorsList), "tone": "danger"}}, "items": items}
}

func (h *Handler) deleteAccounts(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	targets, _, err := h.resolveSelection(body)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "没有找到可删除的账号"})
		return
	}
	removedIDs := make([]string, 0, len(targets))
	for start := 0; start < len(targets); start += upstreamAccountBatchSize {
		end := min(start+upstreamAccountBatchSize, len(targets))
		ids := make([]string, 0, end-start)
		for _, target := range targets[start:end] {
			ids = append(ids, target.Account.ManagementID)
		}
		deleted, err := h.store.DeleteUpstreamAccountBatch(ids)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		removedIDs = append(removedIDs, deleted...)
	}
	payload := accountMutationPayload(0, 0, 0, 0, 0, len(removedIDs), nil, []string{}, []map[string]string{}, "删除完成", "账号已删除")
	payload["removed_ids"] = removedIDs
	writeJSON(w, http.StatusOK, payload)
}

func (h *Handler) accountByIDV2(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/accounts/"), "/")
	if len(parts) == 2 && (parts[1] == "access-token" || parts[1] == "refresh-token") && r.Method == http.MethodGet {
		account, err := h.store.GetUpstreamAccount(parts[0])
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
			return
		}
		if err != nil {
			writeStoreError(w, err)
			return
		}
		field, value := "access_token", account.AccessToken
		if parts[1] == "refresh-token" {
			field, value = "refresh_token", account.RefreshToken
		}
		if value == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "token not found"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]string{field: value})
		return
	}
	if len(parts) == 2 && parts[1] == "test" && r.Method == http.MethodPost {
		h.testAccount(w, r, parts[0])
		return
	}
	if len(parts) != 1 || r.Method != http.MethodGet {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
		return
	}
	account, err := h.store.GetUpstreamAccount(parts[0])
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	projection := h.store.accountProjection(account)
	projection["configuration"] = map[string]any{"type": accountText(account.Data, "type"), "source_type": accountText(account.Data, "source_type"), "quota": max(0, accountInt(account.Data, "quota", 0)), "concurrency": effectiveAccountConcurrency(account, h.store.ImageAccountConcurrency()), "proxy": accountText(account.Data, "proxy"), "group_id": accountText(account.Data, "group_id")}
	projection["diagnostics"] = map[string]any{"remote_check_error": truncateText(accountText(account.Data, "last_remote_check_error"), 2000), "refresh_error": truncateText(accountText(account.Data, "last_refresh_error"), 2000), "token_refresh_error": truncateText(accountText(account.Data, "last_token_refresh_error"), 2000), "last_invalid_at": nullableAccountTimestamp(accountNumericTimestamp(account.Data, "last_invalid_at")), "last_refresh_error_at": nullableAccountTimestamp(accountNumericTimestamp(account.Data, "last_refresh_error_at")), "last_token_refresh_at": nullableAccountTimestamp(accountNumericTimestamp(account.Data, "last_token_refresh_at"))}
	writeJSON(w, http.StatusOK, map[string]any{"item": projection})
}

func (s *Store) rekeyUpstreamAccount(oldID, newToken, refresh string, data map[string]any) error {
	newID := managementIDForToken(newToken)
	if newID == oldID {
		return s.updateUpstreamAccount(oldID, newToken, refresh, data)
	}
	s.imageAccountQuotaMu.Lock()
	if s.imageAccountQuotaDeleted == nil {
		s.imageAccountQuotaDeleted = make(map[string]bool)
	}
	s.imageAccountQuotaDeleted[oldID] = false
	delete(s.imageAccountQuotaDeleted, newID)
	s.imageAccountQuotaMu.Unlock()
	committed := false
	defer func() {
		if !committed {
			s.clearDeletedImageAccountQuotaMarker(oldID)
		}
	}()
	data["access_token"] = newToken
	if refresh != "" {
		data["refresh_token"] = refresh
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`UPDATE upstream_accounts SET management_id=?, access_token=?, refresh_token=?, data=?, updated_at=? WHERE management_id=?`, newID, newToken, refresh, string(encoded), time.Now().UTC().Format(time.RFC3339), oldID)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated != 1 {
		return sql.ErrNoRows
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	s.imageAccountQuotaMu.Lock()
	s.markImageAccountQuotaDeletedLocked(oldID)
	s.imageAccountQuotaMu.Unlock()
	s.accountSyncLocks.Delete(oldID)
	return nil
}

func (s *Store) updateUpstreamAccount(id, token, refresh string, data map[string]any) error {
	if data == nil {
		data = map[string]any{}
	}
	data["access_token"] = token
	if refresh != "" {
		data["refresh_token"] = refresh
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	result, err := s.db.Exec(`UPDATE upstream_accounts SET access_token=?,refresh_token=?,data=?,updated_at=? WHERE management_id=?`, token, refresh, string(encoded), time.Now().UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (h *Handler) updateAccount(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	id := textValue(body["id"])
	if id == "" {
		token := textValue(body["access_token"])
		if token != "" {
			id = managementIDForToken(token)
		}
	}
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account id is required"})
		return
	}
	account, err := h.store.GetUpstreamAccount(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	token, refresh := account.AccessToken, account.RefreshToken
	if replacement := textValue(body["access_token"]); replacement != "" {
		token = replacement
	}
	if replacement := textValue(body["refresh_token"]); replacement != "" {
		refresh = replacement
	}
	for _, key := range []string{"type", "source_type", "proxy", "group_id", "status"} {
		if value, ok := body[key]; ok {
			account.Data[key] = value
		}
	}
	for _, key := range []string{"quota", "concurrency"} {
		if value, ok := body[key]; ok {
			if key == "concurrency" {
				if value == nil || strings.TrimSpace(fmt.Sprint(value)) == "" {
					delete(account.Data, key)
				} else {
					account.Data[key] = effectiveAccountConcurrency(UpstreamAccount{Data: map[string]any{key: value}}, 1)
				}
				continue
			}
			account.Data[key] = value
		}
	}
	if groupID := accountText(account.Data, "group_id"); groupID == "__ungrouped__" {
		account.Data["group_id"] = ""
	}
	var updated UpstreamAccount
	if token != account.AccessToken {
		saved, _, err := h.store.SaveUpstreamAccount(token, account.Data)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if saved.ManagementID != id {
			_ = h.store.DeleteUpstreamAccount(id)
		}
		updated = saved
	} else {
		if err := h.store.updateUpstreamAccount(id, token, refresh, account.Data); err != nil {
			writeStoreError(w, err)
			return
		}
		updated, err = h.store.GetUpstreamAccount(id)
		if err != nil {
			writeStoreError(w, err)
			return
		}
	}
	item := h.store.accountProjection(updated)
	writeJSON(w, http.StatusOK, map[string]any{"item": item, "updated": 1, "updated_ids": []string{id}, "errors": []any{}, "status_label": "保存成功", "tone": "success", "message": "账号配置已保存"})
}

func (h *Handler) batchUpdateAccounts(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	status := textValue(body["status"])
	if status == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no updates provided"})
		return
	}
	if status != "正常" && status != "限流" && status != "异常" && status != "禁用" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号状态无效"})
		return
	}
	targets, _, err := h.resolveSelection(body)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no valid accounts selected"})
		return
	}
	ids := make([]string, 0, len(targets))
	for _, target := range targets {
		ids = append(ids, target.Account.ManagementID)
	}
	updatedIDs := make([]string, 0, len(ids))
	for start := 0; start < len(ids); start += upstreamAccountBatchSize {
		end := min(start+upstreamAccountBatchSize, len(ids))
		updated, _, err := h.store.BatchUpdateUpstreamAccountStatus(ids[start:end], status)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		updatedIDs = append(updatedIDs, updated...)
	}
	payload := accountMutationPayload(0, 0, 0, 0, len(updatedIDs), 0, nil, updatedIDs, []map[string]string{}, "更新完成", "账号状态已更新")
	payload["status"] = status
	writeJSON(w, http.StatusOK, payload)
}

func (h *Handler) bindAccountsGroup(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	targets, _, err := h.resolveSelection(body)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no valid accounts selected"})
		return
	}
	groupID := textValue(body["group_id"])
	if groupID == "__ungrouped__" {
		groupID = ""
	}
	if groupID != "" {
		groups, _ := h.store.ListAccountGroups()
		found := false
		for _, g := range groups {
			if g.ID == groupID {
				found = true
			}
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "account group not found"})
			return
		}
	}
	ids := make([]string, 0, len(targets))
	for _, target := range targets {
		ids = append(ids, target.Account.ManagementID)
	}
	updatedIDs := make([]string, 0, len(ids))
	for start := 0; start < len(ids); start += upstreamAccountBatchSize {
		end := min(start+upstreamAccountBatchSize, len(ids))
		updated, _, err := h.store.BatchUpdateUpstreamAccountGroup(ids[start:end], groupID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		updatedIDs = append(updatedIDs, updated...)
	}
	groups, _ := h.store.ListAccountGroups()
	payload := accountMutationPayload(0, 0, 0, 0, len(updatedIDs), 0, nil, updatedIDs, []map[string]string{}, "分组已更新", "账号分组已更新")
	payload["group_id"] = groupID
	payload["groups"] = groups
	writeJSON(w, http.StatusOK, payload)
}

func (h *Handler) importCleanup(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	effective, _, _, _ := h.store.settingsSnapshot()
	removeInvalid := effective["auto_remove_invalid_accounts"] == true
	removeRate := effective["auto_remove_rate_limited_accounts"] == true
	if value, ok := body["auto_remove_invalid_accounts"].(bool); ok {
		removeInvalid = value
	}
	if value, ok := body["auto_remove_rate_limited_accounts"].(bool); ok {
		removeRate = value
	}
	removeIDs := make([]string, 0)
	scanErr := h.store.ForEachUpstreamAccount(r.Context(), func(account UpstreamAccount) error {
		projection := h.store.accountProjection(account)
		category := projection["status_category"]
		if category == "abnormal" && removeInvalid || category == "limited" && removeRate {
			removeIDs = append(removeIDs, account.ManagementID)
		}
		return nil
	})
	if scanErr != nil {
		writeStoreError(w, scanErr)
		return
	}
	removedIDs := make([]string, 0, len(removeIDs))
	for start := 0; start < len(removeIDs); start += upstreamAccountBatchSize {
		end := min(start+upstreamAccountBatchSize, len(removeIDs))
		deleted, err := h.store.DeleteUpstreamAccountBatch(removeIDs[start:end])
		if err == nil {
			removedIDs = append(removedIDs, deleted...)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": len(removedIDs), "removed_ids": removedIDs, "errors": []any{}, "status_label": "清理完成", "tone": "success", "message": "账号清理完成"})
}

func (h *Handler) accountRemoteOperation(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	targets, missing, err := h.resolveSelection(body)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "没有有效账号", "errors": missing})
		return
	}
	operationPath := r.URL.Path
	progressID := newID("op_")
	total := len(targets) + len(missing)
	initialErrors := append([]map[string]string(nil), missing...)
	initial := accountMutationPayload(0, 0, 0, 0, 0, 0, nil, nil, initialErrors, "等待处理", "账号同步任务已进入队列")
	initial["progress_id"] = progressID
	initial["total"] = total
	initial["processed"] = len(missing)
	initial["done"] = false
	initial["stage"] = "sync_accounts"
	initial["stage_label"] = "同步账号与额度"
	initial["poll_timeout_seconds"] = 300
	initial["summary_items"] = []any{
		map[string]any{"key": "success", "label": "成功", "value": 0, "tone": "success"},
		map[string]any{"key": "pending", "label": "待处理", "value": len(targets)},
		map[string]any{"key": "failed", "label": "失败", "value": len(missing), "tone": "danger"},
	}
	h.storeAccountProgress(progressID, initial)

	go func() {
		synced, refreshed := 0, 0
		errorsList := append([]map[string]string(nil), missing...)
		updatedIDs := []string{}
		processed := len(missing)
		effective, _, _, _ := h.store.settingsSnapshot()
		concurrency := toInt(effective["account_processing_concurrency"], 30)
		if concurrency < 1 {
			concurrency = 1
		}
		if concurrency > len(targets) {
			concurrency = len(targets)
		}
		sem := make(chan struct{}, concurrency)
		var waitGroup sync.WaitGroup
		var resultMu sync.Mutex
		lastPublished := time.Now()
		completedSincePublish := 0
		events := make([]map[string]any, 0, min(total, 500))
		publish := func(force, done bool) {
			resultMu.Lock()
			defer resultMu.Unlock()
			if !force && completedSincePublish < 20 && time.Since(lastPublished) < 250*time.Millisecond {
				return
			}
			label := "同步账号与额度"
			message := fmt.Sprintf("已完成 %d / %d，待处理 %d", processed, total, max(0, total-processed))
			if done {
				label = "操作完成"
				message = fmt.Sprintf("已同步 %d 个账号，刷新令牌 %d 个", synced, refreshed)
			}
			payload := accountMutationPayload(0, 0, synced, refreshed, 0, 0, nil,
				append([]string(nil), updatedIDs...), append([]map[string]string(nil), errorsList...), label, message)
			payload["progress_id"] = progressID
			payload["total"] = total
			payload["processed"] = processed
			payload["done"] = done
			payload["stage"] = map[bool]string{true: "completed", false: "sync_accounts"}[done]
			payload["stage_label"] = map[bool]string{true: "完成", false: "同步账号与额度"}[done]
			payload["poll_timeout_seconds"] = 300
			successCount := synced
			if operationPath == "/api/accounts/refresh-access-token" {
				successCount = refreshed
			}
			payload["status_label"] = fmt.Sprintf("成功 %d，待处理 %d", successCount, max(0, total-processed))
			if done {
				payload["status_label"] = "操作完成"
			}
			payload["summary_items"] = []any{
				map[string]any{"key": "success", "label": "成功", "value": successCount, "tone": "success"},
				map[string]any{"key": "pending", "label": "待处理", "value": max(0, total-processed)},
				map[string]any{"key": "failed", "label": "失败", "value": len(errorsList), "tone": "danger"},
			}
			progressEvents := make([]map[string]any, len(events))
			copy(progressEvents, events)
			payload["events"] = progressEvents
			if done {
				payload["result"] = map[string]any{
					"done": true, "synced": synced, "refreshed": refreshed,
					"updated_ids": append([]string(nil), updatedIDs...), "removed_ids": []string{},
					"errors": append([]map[string]string(nil), errorsList...), "events": progressEvents,
				}
			}
			h.storeAccountProgress(progressID, payload)
			completedSincePublish = 0
			lastPublished = time.Now()
		}

		for start := 0; start < len(targets); start += upstreamAccountBatchSize {
			end := min(start+upstreamAccountBatchSize, len(targets))
			for _, target := range targets[start:end] {
				waitGroup.Add(1)
				sem <- struct{}{}
				go func(item accountTarget) {
					defer waitGroup.Done()
					defer func() { <-sem }()
					account := item.Account
					var opErr error
					if operationPath == "/api/accounts/refresh-access-token" {
						opErr = h.refreshAccountToken(&account)
					} else {
						opErr = h.syncAccount(&account)
					}
					resultMu.Lock()
					if opErr != nil {
						errorsList = append(errorsList, map[string]string{"id": account.ManagementID, "code": "remote_failed", "message": opErr.Error()})
						events = append(events, map[string]any{"sequence": processed + 1, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "account_id": account.ManagementID, "account_label": textValue(item.Projection["display_name"]), "action": "sync_account", "status": "failed", "tone": "danger", "message": opErr.Error()})
					} else if operationPath == "/api/accounts/refresh-access-token" {
						refreshed++
						updatedIDs = append(updatedIDs, account.ManagementID)
						events = append(events, map[string]any{"sequence": processed + 1, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "account_id": account.ManagementID, "account_label": textValue(item.Projection["display_name"]), "action": "refresh_access_token", "status": "success", "tone": "success", "message": "Access Token 刷新成功"})
					} else {
						synced++
						updatedIDs = append(updatedIDs, account.ManagementID)
						events = append(events, map[string]any{"sequence": processed + 1, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "account_id": account.ManagementID, "account_label": textValue(item.Projection["display_name"]), "action": "sync_account", "status": "success", "tone": "success", "message": "账号与额度同步成功"})
					}
					if len(events) > 500 {
						events = append([]map[string]any(nil), events[len(events)-500:]...)
					}
					processed++
					completedSincePublish++
					resultMu.Unlock()
					publish(false, false)
				}(target)
			}
			waitGroup.Wait()
		}
		publish(true, true)
	}()
	writeJSON(w, http.StatusOK, initial)
}

func (h *Handler) storeAccountProgress(id string, payload map[string]any) {
	const retention = 10 * time.Minute
	const maxEntries = 256
	now := time.Now()
	h.progressMu.Lock()
	defer h.progressMu.Unlock()
	for existingID, createdAt := range h.progressAt {
		if now.Sub(createdAt) >= retention {
			delete(h.progressAt, existingID)
			delete(h.progress, existingID)
		}
	}
	for len(h.progress) >= maxEntries {
		oldestID := ""
		var oldestAt time.Time
		for existingID, createdAt := range h.progressAt {
			if oldestID == "" || createdAt.Before(oldestAt) {
				oldestID, oldestAt = existingID, createdAt
			}
		}
		if oldestID == "" {
			break
		}
		delete(h.progressAt, oldestID)
		delete(h.progress, oldestID)
	}
	h.progress[id] = payload
	h.progressAt[id] = now
}

func (h *Handler) accountProgress(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	h.progressMu.Lock()
	item := h.progress[id]
	if createdAt, ok := h.progressAt[id]; ok && time.Since(createdAt) >= 10*time.Minute {
		delete(h.progressAt, id)
		delete(h.progress, id)
		item = nil
	}
	h.progressMu.Unlock()
	if item == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "progress not found"})
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) exportAccounts(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	targets, _, err := h.resolveSelection(body)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	format := textValue(body["format"])
	if format == "" {
		format = "json"
	}
	exported := []map[string]any{}
	for _, target := range targets {
		exported = append(exported, map[string]any{"access_token": target.Account.AccessToken, "refresh_token": target.Account.RefreshToken, "data": target.Account.Data})
	}
	w.Header().Set("X-Export-Requested", strconv.Itoa(len(targets)))
	w.Header().Set("X-Exported", strconv.Itoa(len(exported)))
	w.Header().Set("X-Skipped", "0")
	if format == "zip" {
		var archive bytes.Buffer
		writer := zip.NewWriter(&archive)
		for index, item := range exported {
			entry, err := writer.Create(fmt.Sprintf("account-%d.json", index+1))
			if err == nil {
				encodedItem, _ := json.MarshalIndent(item, "", "  ")
				_, _ = entry.Write(encodedItem)
			}
		}
		_ = writer.Close()
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="accounts.zip"`)
		_, _ = w.Write(archive.Bytes())
		return
	}
	if format == "txt" {
		lines := make([]string, 0, len(exported))
		for _, item := range exported {
			lines = append(lines, textValue(item["access_token"]))
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="accounts.txt"`)
		_, _ = io.WriteString(w, strings.Join(lines, "\n"))
		return
	}
	encoded, _ := json.MarshalIndent(exported, "", "  ")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="accounts.json"`)
	_, _ = w.Write(encoded)
}

func (h *Handler) testAccount(w http.ResponseWriter, r *http.Request, id string) {
	account, err := h.store.GetUpstreamAccount(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var input struct {
		Mode   string `json:"mode"`
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	start := time.Now()
	projection := h.store.accountProjection(account)
	result := map[string]any{"status": "failed", "status_label": "测试失败", "tone": "danger", "account_id": id, "account_label": projection["display_name"], "mode": input.Mode, "mode_label": map[string]string{"chat": "账号对话测试", "image": "账号画图测试"}[input.Mode], "model": input.Model, "duration_ms": 0, "content": "", "quota_before_label": projection["quota_label"], "quota_after_label": projection["quota_label"], "quota_deducted": false, "error_code": "", "error_message": ""}
	callContext, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	content, imageURLs, callMeta, err := h.callAccountUpstream(callContext, account, input.Mode, input.Model, input.Prompt)
	result["duration_ms"] = int(time.Since(start).Milliseconds())
	if err != nil {
		result["error_code"] = "upstream_request_failed"
		result["error_message"] = err.Error()
	} else {
		result["status"] = "success"
		result["status_label"] = "测试成功"
		result["tone"] = "success"
		result["content"] = content
		if len(imageURLs) > 0 {
			result["image_urls"] = imageURLs
		}
		if updated, getErr := h.store.GetUpstreamAccount(id); getErr == nil {
			afterProjection := h.store.accountProjection(updated)
			beforeLabel := fmt.Sprint(projection["quota_label"])
			afterLabel := fmt.Sprint(afterProjection["quota_label"])
			result["quota_after_label"] = afterProjection["quota_label"]
			result["quota_deducted"] = beforeLabel != afterLabel && afterLabel != "未知" && afterLabel != "无限"
		}
	}
	// 账号管理测试与公开 /v1 接口使用同一份 Call Record，保证测试结果也能在日志
	// 页面按对话/生图查看；这里不记录凭据原文和完整用户密钥。
	statusCode := http.StatusOK
	outcome := "success"
	publicError := ""
	if err != nil {
		statusCode = http.StatusBadGateway
		outcome = "failed"
		publicError = sanitizeDiagnosticText(err.Error())
	}
	endpoint := "/v1/chat/completions"
	business := "chat"
	if input.Mode == "image" {
		endpoint = "/v1/images/generations"
		business = "image_generation"
	}
	requestText := input.Prompt
	if input.Model != "" {
		requestText = fmt.Sprintf("model=%s\nprompt=%s", input.Model, input.Prompt)
	}
	requestMeta := map[string]any{}
	if input.Mode == "image" {
		requestMeta = map[string]any{
			"size": "auto", "quality": "auto", "output_format": "png",
			"response_format": "url", "n": 1, "stream": false,
		}
	}
	_ = h.store.RecordCall(map[string]any{
		"id":         fmt.Sprintf("call_account_test_%d", time.Now().UnixNano()),
		"started_at": beijingTimestamp(start), "ended_at": beijingTimestamp(time.Now()),
		"duration_ms": time.Since(start).Milliseconds(), "endpoint": endpoint, "model": input.Model,
		"key_id": "admin", "key_name": "管理员", "role": "admin", "account_email": textValue(account.Data["email"]),
		"status_code": statusCode, "outcome": outcome, "business": business, "public_error": publicError,
		"summary":      map[string]string{"success": "账号测试完成", "failed": "账号测试失败"}[outcome],
		"request_text": truncateText(requestText, 8192), "request_text_full": truncateText(requestText, 65536),
		"response_text": truncateText(content, 65536), "image_urls": imageURLs,
		"conversation_id": textValue(callMeta["conversation_id"]), "timings_ms": callMeta["timings_ms"], "metrics": callMeta["timings_ms"],
		"request_meta": requestMeta,
		"image_requested_count": func() int {
			if input.Mode == "image" {
				return 1
			}
			return 0
		}(),
		"image_succeeded_count": len(imageURLs), "account_test": true,
		"attempts": []any{map[string]any{"slot": 1, "attempt": 1, "account_email": textValue(account.Data["email"]), "conversation_id": textValue(callMeta["conversation_id"]), "status": outcome, "outcome": outcome, "duration_ms": time.Since(start).Milliseconds(), "status_code": statusCode, "public_error": publicError, "timings_ms": callMeta["timings_ms"]}},
	})
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) callAccountUpstream(ctx context.Context, account UpstreamAccount, mode, model, prompt string) (string, []string, map[string]any, error) {
	base := upstreamOpenAIBase(account)
	if base == "" {
		chatBase := chatGPTBase(account)
		client := h.store.HTTPClientForAccount(&account, 5*time.Minute, false)
		chatClient := chatgpt.NewClient(chatBase, account.AccessToken, account.Data, client)
		cookie, userAgent := h.store.ProxyClearanceForTarget(chatBase)
		chatClient.ClearanceCookie = cookie
		chatClient.ClearanceUserAgent = userAgent
		effective, _, _, _ := h.store.settingsSnapshot()
		chatClient.ImageSettleEnabled = effective["image_settle_enabled"] != false
		chatClient.ImageSettleSecs = toFloat(effective["image_settle_secs"])
		if chatClient.ImageSettleSecs <= 0 {
			chatClient.ImageSettleSecs = 5
		}
		chatClient.ImageCheckBeforeHitEnabled = effective["image_check_before_hit_enabled"] != false
		if mode == "image" {
			results, err := chatClient.GenerateImage(ctx, prompt, model, nil)
			if err != nil {
				return "", nil, nil, err
			}
			if len(results) == 0 {
				return "", nil, nil, errors.New("ChatGPT 后端未返回图片")
			}
			urls := make([]string, 0, len(results))
			contents := make([]string, 0, len(results))
			for _, image := range results {
				extension := "png"
				if strings.Contains(strings.ToLower(image.Mime), "jpeg") {
					extension = "jpeg"
				} else if strings.Contains(strings.ToLower(image.Mime), "webp") {
					extension = "webp"
				}
				saved, saveErr := h.store.SaveImageBytes(image.Data, extension, map[string]any{"prompt": prompt, "model": model, "source": "account_test"})
				if saveErr != nil {
					return "", nil, nil, saveErr
				}
				urlPath := h.store.ImageAssetURL(saved)
				urls = append(urls, urlPath)
				contents = append(contents, fmt.Sprintf("![生成图片](%s)", urlPath))
			}
			return strings.Join(contents, "\n\n"), urls, map[string]any{"conversation_id": chatClient.LastImageConversationID, "timings_ms": chatClient.LastImageTimings}, nil
		}
		text, _, err := chatClient.CollectConversation(ctx, []chatgpt.Message{{Role: "user", Content: prompt}}, model, "")
		return text, nil, map[string]any{"timings_ms": map[string]int{"total_ms": 0}}, err
	}
	endpoint := base + "/chat/completions"
	payload := map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": prompt}}}
	if mode == "image" {
		endpoint = base + "/images/generations"
		payload = map[string]any{"model": model, "prompt": prompt, "n": 1}
	}
	encoded, _ := json.Marshal(payload)
	request, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return "", nil, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+account.AccessToken)
	request.Header.Set("Content-Type", "application/json")
	client := h.store.HTTPClientForAccount(&account, 120*time.Second, false)
	request = request.WithContext(ctx)
	response, err := client.Do(request)
	if err != nil {
		return "", nil, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return "", nil, nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", nil, nil, fmt.Errorf("上游返回 HTTP %d: %s", response.StatusCode, truncateText(string(data), 300))
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return "", nil, nil, err
	}
	if mode == "image" {
		if list, ok := result["data"].([]any); ok && len(list) > 0 {
			if item, ok := list[0].(map[string]any); ok {
				if link := firstText(item, "url"); link != "" {
					imageData, downloadErr := downloadAccountImage(h.store.HTTPClientForAccount(&account, 60*time.Second, false), link)
					if downloadErr != nil {
						return "", nil, nil, downloadErr
					}
					saved, saveErr := h.store.SaveImageBytes(imageData, ImageExtensionFromBytes(imageData), map[string]any{"prompt": prompt, "model": model, "source": "account_test"})
					if saveErr != nil {
						return "", nil, nil, saveErr
					}
					storedURL := h.store.ImageAssetURL(saved)
					return fmt.Sprintf("![生成图片](%s)", storedURL), []string{storedURL}, map[string]any{"timings_ms": map[string]int{"total_ms": 0}}, nil
				}
				if encoded := firstText(item, "b64_json"); encoded != "" {
					data, decodeErr := base64.StdEncoding.DecodeString(encoded)
					if decodeErr != nil {
						return "", nil, nil, decodeErr
					}
					saved, saveErr := h.store.SaveImageBytes(data, "png", map[string]any{"prompt": prompt, "model": model, "source": "account_test"})
					if saveErr != nil {
						return "", nil, nil, saveErr
					}
					link := h.store.ImageAssetURL(saved)
					return fmt.Sprintf("![生成图片](%s)", link), []string{link}, map[string]any{"timings_ms": map[string]int{"total_ms": 0}}, nil
				}
			}
		}
	}
	if choices, ok := result["choices"].([]any); ok && len(choices) > 0 {
		if first, ok := choices[0].(map[string]any); ok {
			if message, ok := first["message"].(map[string]any); ok {
				return textValue(message["content"]), nil, map[string]any{"timings_ms": map[string]int{"total_ms": 0}}, nil
			}
		}
	}
	return string(data), nil, map[string]any{"timings_ms": map[string]int{"total_ms": 0}}, nil
}

func downloadAccountImage(client *http.Client, address string) ([]byte, error) {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("上游图片地址无效")
	}
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		return nil
	}
	response, err := client.Get(parsed.String())
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("下载图片失败：HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (64<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > 64<<20 {
		return nil, errors.New("上游图片响应为空或超过 64MB 限制")
	}
	return data, nil
}

func upstreamOpenAIBase(account UpstreamAccount) string {
	base := strings.TrimSpace(accountText(account.Data, "base_url"))
	if base == "" {
		base = strings.TrimSpace(os.Getenv("CHATGPT2API_GO_UPSTREAM_BASE_URL"))
	}
	if base == "" {
		return ""
	}
	base = strings.TrimRight(base, "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	return base
}
func truncateText(value string, limit int) string {
	value = sanitizeDiagnosticText(value)
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

func normalizeAccountType(value string) string {
	key := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(value), "-", "_"), " ", "_"))
	compact := strings.ReplaceAll(key, "_", "")
	switch compact {
	case "free":
		return "free"
	case "plus":
		return "Plus"
	case "pro":
		return "Pro"
	case "prolite":
		return "ProLite"
	case "team", "business":
		return "Team"
	case "enterprise":
		return "Enterprise"
	default:
		return ""
	}
}

type accountSyncAuthError struct {
	err error
}

func (e *accountSyncAuthError) Error() string { return e.err.Error() }
func (e *accountSyncAuthError) Unwrap() error { return e.err }

// syncAccount 按 Python 账号服务规则执行：认证失败时先尝试 RT 换取新 AT，再只重试一次额度同步。
func (h *Handler) syncAccount(account *UpstreamAccount) error {
	if account == nil || strings.TrimSpace(account.ManagementID) == "" {
		return errors.New("账号同步目标无效")
	}
	lockValue, _ := h.store.accountSyncLocks.LoadOrStore(account.ManagementID, &sync.Mutex{})
	accountLock := lockValue.(*sync.Mutex)
	accountLock.Lock()
	defer accountLock.Unlock()
	releaseAccountSlot := h.acquireAccountProcessingSlot()
	defer releaseAccountSlot()
	if err := h.syncAccountOnce(account); err != nil {
		var authErr *accountSyncAuthError
		if !errors.As(err, &authErr) {
			return err
		}
		if account.RefreshToken == "" {
			h.markAccountSyncAuthFailure(account, authErr.Error())
			return err
		}
		if refreshErr := h.refreshAccountToken(account); refreshErr != nil {
			h.markAccountSyncAuthFailure(account, "上游认证失败，Refresh Token 刷新失败："+truncateText(refreshErr.Error(), 300))
			return refreshErr
		}
		retryErr := h.syncAccountOnce(account)
		var retryAuthErr *accountSyncAuthError
		if errors.As(retryErr, &retryAuthErr) {
			h.markAccountSyncAuthFailure(account, retryAuthErr.Error())
		}
		return retryErr
	}
	return nil
}

func (h *Handler) markAccountSyncAuthFailure(account *UpstreamAccount, message string) {
	account.Data["status"] = "异常"
	account.Data["last_remote_check_result"] = "invalid"
	account.Data["last_remote_check_error"] = message
	account.Data["last_remote_check_attempt_at"] = time.Now().Unix()
	_ = h.store.updateUpstreamAccount(account.ManagementID, account.AccessToken, account.RefreshToken, account.Data)
}

func (h *Handler) syncAccountOnce(account *UpstreamAccount) error {
	base := chatGPTBase(*account)
	client := h.store.HTTPClientForAccount(account, 20*time.Second, false)
	type accountInfoResult struct {
		index   int
		status  int
		payload map[string]any
		err     error
	}
	requests := []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodGet, path: "/backend-api/me"},
		{method: http.MethodPost, path: "/backend-api/conversation/init", body: `{"gizmo_id":null,"requested_default_model":null,"conversation_id":null,"timezone_offset_min":-480}`},
		{method: http.MethodGet, path: "/backend-api/accounts/check/v4-2023-04-27?timezone_offset_min=-480"},
	}
	results := make([]accountInfoResult, len(requests))
	resultCh := make(chan accountInfoResult, len(requests))
	for index, requestSpec := range requests {
		go func(index int, spec struct{ method, path, body string }) {
			var requestBody io.Reader
			if spec.body != "" {
				requestBody = strings.NewReader(spec.body)
			}
			request, err := http.NewRequest(spec.method, base+spec.path, requestBody)
			if err != nil {
				resultCh <- accountInfoResult{index: index, err: err}
				return
			}
			request.Header.Set("Authorization", "Bearer "+account.AccessToken)
			request.Header.Set("Accept", "application/json")
			if spec.body != "" {
				request.Header.Set("Content-Type", "application/json")
			}
			response, err := client.Do(request)
			if err != nil {
				resultCh <- accountInfoResult{index: index, err: err}
				return
			}
			defer response.Body.Close()
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				resultCh <- accountInfoResult{index: index, status: response.StatusCode, err: fmt.Errorf("上游账号接口返回 HTTP %d", response.StatusCode)}
				return
			}
			data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
			if err != nil {
				resultCh <- accountInfoResult{index: index, err: err}
				return
			}
			var payload map[string]any
			if err := json.Unmarshal(data, &payload); err != nil {
				resultCh <- accountInfoResult{index: index, err: err}
				return
			}
			resultCh <- accountInfoResult{index: index, payload: payload}
		}(index, requestSpec)
	}
	for range requests {
		result := <-resultCh
		results[result.index] = result
	}
	// 同一账号的并发请求可能同时返回错误，认证失败必须优先于一般网络错误。
	for _, result := range results {
		if result.status == http.StatusUnauthorized {
			return &accountSyncAuthError{err: errors.New("上游认证失败 (HTTP 401)")}
		}
	}
	for _, result := range results {
		if result.err == nil {
			continue
		}
		// 旧版 ChatGPT 后端没有账号检查接口时，仍保留 me/init 的账号同步结果；
		// 额度投影按未知处理，不能因为兼容接口缺失而丢弃整个账号。
		if result.index == 2 && result.status == http.StatusNotFound {
			continue
		}
		attemptedAt := time.Now().Unix()
		account.Data["last_remote_check_attempt_at"] = attemptedAt
		account.Data["last_remote_check_error_at"] = attemptedAt
		account.Data["last_remote_check_error"] = sanitizeDiagnosticText(result.err.Error())
		if accountText(account.Data, "last_remote_check_result") != "invalid" {
			account.Data["last_remote_check_result"] = "error"
		}
		account.Data["last_remote_check_event"] = "sync_accounts_and_quota"
		_ = h.store.updateUpstreamAccount(account.ManagementID, account.AccessToken, account.RefreshToken, account.Data)
		return result.err
	}
	mePayload, quotaPayload, accountCheckPayload := results[0].payload, results[1].payload, results[2].payload
	if id := firstText(mePayload, "id"); id != "" {
		account.Data["user_id"] = id
	}
	defaultAccount := map[string]any{}
	if accounts, ok := accountCheckPayload["accounts"].(map[string]any); ok {
		if defaultEntry, ok := accounts["default"].(map[string]any); ok {
			defaultAccount, _ = defaultEntry["account"].(map[string]any)
		}
	}
	if accountID := firstText(defaultAccount, "account_id"); accountID != "" {
		account.Data["account_id"] = accountID
	}
	if plan := firstText(defaultAccount, "plan_type"); plan != "" {
		if normalized := normalizeAccountType(plan); normalized != "" {
			account.Data["type"] = normalized
		}
	}
	if defaultModel := firstText(quotaPayload, "default_model_slug"); defaultModel != "" {
		account.Data["default_model_slug"] = defaultModel
	}
	if email := firstText(mePayload, "email"); email != "" {
		account.Data["email"] = email
	}
	quotaKnown := false
	quota := float64(0)
	var quotaRestoreAt string
	if limits, ok := quotaPayload["limits_progress"].([]any); ok {
		for _, raw := range limits {
			item, _ := raw.(map[string]any)
			if remaining, reset, matched := imageQuotaLimit(item); matched {
				quotaKnown = true
				quota = remaining
				if reset != "" {
					quotaRestoreAt = reset
				}
			}
		}
		account.Data["limits_progress"] = limits
	} else {
		account.Data["limits_progress"] = []any{}
	}
	account.Data["quota"] = quota
	account.Data["image_quota_unknown"] = !quotaKnown
	if quotaRestoreAt != "" {
		account.Data["restore_at"] = quotaRestoreAt
	} else if quotaKnown && quota > 0 {
		account.Data["restore_at"] = nil
	}
	delete(account.Data, "last_quota_estimated_empty_at")
	quotaSyncRequired := accountBool(account.Data, "image_quota_sync_required", false)
	accountDisabled := accountText(account.Data, "status") == "禁用" || accountBool(account.Data, "auto_disabled", false)
	if enabled, exists := account.Data["enabled"].(bool); exists && !enabled {
		accountDisabled = true
	}
	if !accountDisabled {
		account.Data["status"] = "正常"
		if quotaKnown && quota <= 0 {
			account.Data["status"] = "限流"
		} else if quotaKnown && quota > 0 {
			// 额度同步已确认恢复时，清除旧的冷却截止时间，避免状态正常后仍被候选过滤。
			delete(account.Data, "cooldown_until")
			delete(account.Data, "cooldown_reason")
			delete(account.Data, "status_reason_code")
			delete(account.Data, "status_reason")
		} else if quotaSyncRequired {
			// 恢复核验没有拿到额度数据时，不能把已确认耗尽的账号重新放回候选池。
			account.Data["status"] = "限流"
		}
	}
	account.Data["last_remote_check_result"] = "ok"
	account.Data["last_remote_check_error"] = ""
	checkedAt := time.Now().Unix()
	account.Data["last_remote_check_attempt_at"] = checkedAt
	account.Data["last_remote_checked_at"] = checkedAt
	account.Data["last_remote_check_error_at"] = nil
	account.Data["last_remote_check_event"] = "sync_accounts_and_quota"
	account.Data["image_quota_sync_required"] = quotaSyncRequired && !quotaKnown
	return h.store.updateUpstreamAccount(account.ManagementID, account.AccessToken, account.RefreshToken, account.Data)
}
func chatGPTBase(account UpstreamAccount) string {
	base := strings.TrimSpace(accountText(account.Data, "chatgpt_base_url"))
	if base == "" {
		base = strings.TrimSpace(os.Getenv("CHATGPT2API_GO_CHATGPT_BASE_URL"))
	}
	if base == "" {
		base = "https://chatgpt.com"
	}
	return strings.TrimRight(base, "/")
}

func (h *Handler) refreshAccountToken(account *UpstreamAccount) error {
	if account.RefreshToken == "" {
		return errors.New("账号缺少 Refresh Token")
	}
	tokenURL := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_OAUTH_TOKEN_URL"))
	if tokenURL == "" {
		tokenURL = "https://auth.openai.com/oauth/token"
	}
	payload := map[string]any{"client_id": "app_2SKx67EdpoN0G6j64rFvigXD", "grant_type": "refresh_token", "refresh_token": account.RefreshToken}
	encoded, _ := json.Marshal(payload)
	request, err := http.NewRequest(http.MethodPost, tokenURL, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	client := h.store.HTTPClientForAccount(account, 30*time.Second, false)
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		account.Data["last_token_refresh_error"] = truncateText(string(data), 300)
		account.Data["last_token_refresh_error_at"] = time.Now().Unix()
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusBadRequest {
			account.Data["refresh_token_invalid_at"] = time.Now().Unix()
		}
		_ = h.store.updateUpstreamAccount(account.ManagementID, account.AccessToken, account.RefreshToken, account.Data)
		return fmt.Errorf("刷新 Access Token 失败：HTTP %d", response.StatusCode)
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	access := firstText(result, "access_token")
	refresh := firstText(result, "refresh_token")
	if access == "" {
		return errors.New("OAuth 响应缺少 access_token")
	}
	if refresh == "" {
		refresh = account.RefreshToken
	}
	account.AccessToken = access
	account.RefreshToken = refresh
	account.Data["last_token_refresh_at"] = time.Now().Unix()
	account.Data["last_token_refresh_error"] = ""
	delete(account.Data, "refresh_token_invalid_at")
	if err := h.store.rekeyUpstreamAccount(account.ManagementID, access, refresh, account.Data); err != nil {
		return err
	}
	account.ManagementID = managementIDForToken(access)
	return nil
}

func (h *Handler) manageAccountMemory(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !decodeJSON(w, r, &body) {
		return
	}
	targets, missing, err := h.resolveSelection(body)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "未选择有效账号", "errors": missing})
		return
	}
	action := textValue(body["action"])
	confirmed, pending := 0, 0
	updatedIDs := []string{}
	errorsList := []map[string]string{}
	for _, target := range targets {
		account := target.Account
		accountID := firstText(account.Data, "account_id", "user_id", "id")
		opErr := h.memoryAction(&account, accountID, action)
		if opErr != nil {
			account.Data["memory_operation_status"] = "failed"
			account.Data["memory_operation_error"] = opErr.Error()
			errorsList = append(errorsList, map[string]string{"id": account.ManagementID, "code": "memory_failed", "message": opErr.Error()})
			pending++
		} else {
			confirmed++
			updatedIDs = append(updatedIDs, account.ManagementID)
		}
		_ = h.store.updateUpstreamAccount(account.ManagementID, account.AccessToken, account.RefreshToken, account.Data)
	}
	writeJSON(w, http.StatusOK, map[string]any{"confirmed": confirmed, "pending": pending, "skipped": 0, "updated_ids": updatedIDs, "removed_ids": []string{}, "errors": errorsList, "events": []any{}, "status_label": "记忆操作完成", "tone": "success", "message": "账号记忆操作完成"})
}
func (h *Handler) memoryAction(account *UpstreamAccount, accountID, action string) error {
	if action != "refresh_memory" && action != "clear_memory" && accountID == "" {
		return errors.New("缺少上游账号 ID，无法操作记忆")
	}
	base := chatGPTBase(*account)
	method, path := "GET", "/backend-api/settings/user"
	body := ""
	switch action {
	case "enable_memory":
		method = "PATCH"
		path = "/backend-api/settings/account_user_setting?feature=m3m&value=true"
		account.Data["memory_enabled"] = true
	case "disable_memory":
		method = "PATCH"
		path = "/backend-api/settings/account_user_setting?feature=m3m&value=false"
		account.Data["memory_enabled"] = false
	case "clear_memory":
		method = "DELETE"
		path = "/backend-api/settings/clear_account_user_memory"
		body = "{}"
		account.Data["memory_clear_status"] = "pending"
	case "refresh_memory":
		method = "GET"
		path = "/backend-api/settings/user"
	default:
		return errors.New("不支持的记忆操作")
	}
	request, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+account.AccessToken)
	request.Header.Set("Accept", "application/json")
	if accountID != "" {
		request.Header.Set("ChatGPT-Account-ID", accountID)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := h.store.HTTPClientForAccount(account, 20*time.Second, false).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("上游记忆接口返回 HTTP %d", response.StatusCode)
	}
	now := time.Now().Unix()
	account.Data["memory_checked_at"] = now
	account.Data["memory_operation_status"] = "verified"
	account.Data["memory_operation_at"] = now
	account.Data["memory_operation_error"] = ""
	if action == "clear_memory" {
		account.Data["memory_clear_status"] = "verified"
		account.Data["memory_clear_at"] = now
		account.Data["memory_cleared_at"] = now
	}
	return nil
}

func (h *Handler) sessionAutoImport(w http.ResponseWriter, r *http.Request) {
	stored, err := h.store.loadStoredSettings()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	current, _ := stored["session_json_auto_import"].(map[string]any)
	if current == nil {
		current = map[string]any{"enabled": false, "limit": 10, "interval_seconds": 300, "base_url": "http://127.0.0.1:5000"}
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"base_url": current["base_url"], "enabled": current["enabled"], "limit": current["limit"], "interval_seconds": current["interval_seconds"], "running": false, "last_run": stored["session_json_auto_import_last_run"]})
		return
	}
	if r.Method != http.MethodPatch {
		methodNotAllowed(w)
		return
	}
	var input map[string]any
	if !decodeJSON(w, r, &input) {
		return
	}
	for _, key := range []string{"base_url", "enabled", "limit", "interval_seconds"} {
		if value, ok := input[key]; ok {
			current[key] = value
		}
	}
	if base := textValue(current["base_url"]); base != "" {
		parsed, err := url.Parse(base)
		if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost" && parsed.Hostname() != "::1" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Session JSON 账号池地址必须是本机 HTTP 地址"})
			return
		}
	}
	stored["session_json_auto_import"] = current
	if err := h.store.saveStoredSettings(stored); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"base_url": current["base_url"], "enabled": current["enabled"], "limit": current["limit"], "interval_seconds": current["interval_seconds"], "running": false, "last_run": stored["session_json_auto_import_last_run"]})
}

func (h *Handler) StartBackground(ctx context.Context) error {
	if err := h.store.RecoverStaleTasks(ctx); err != nil {
		return err
	}
	h.imageTaskMu.Lock()
	h.imageTaskContext = ctx
	h.imageTaskMu.Unlock()
	h.startBackgroundMaintenance(ctx)
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				stored, _ := h.store.loadStoredSettings()
				settings, _ := stored["session_json_auto_import"].(map[string]any)
				if settings == nil || settings["enabled"] != true {
					continue
				}
				interval := toInt(settings["interval_seconds"], 300)
				if interval < 1 {
					interval = 300
				}
				if last, ok := stored["session_json_auto_import_last_run"].(map[string]any); ok {
					if ended, err := time.Parse(time.RFC3339Nano, textValue(last["ended_at"])); err == nil && time.Since(ended) < time.Duration(interval)*time.Second {
						continue
					}
				}
				_ = h.runSessionAutoImport(stored, settings)
			}
		}
	}()
	return nil
}

func (h *Handler) Shutdown(ctx context.Context) error {
	done := h.closeImageTaskQueue()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Handler) runSessionAutoImport(stored, settings map[string]any) error {
	base := strings.TrimRight(textValue(settings["base_url"]), " /")
	limit := toInt(settings["limit"], 10)
	if limit < 1 {
		limit = 1
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(fmt.Sprintf("%s/api/pool/accounts?limit=%d", base, limit))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return fmt.Errorf("账号池 API 返回 HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 5<<20))
	if err != nil {
		return err
	}
	var payload struct {
		OK       bool             `json:"ok"`
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || !payload.OK {
		return errors.New("账号池 API 响应无效")
	}
	added, skipped, synced, failed := 0, 0, 0, 0
	imports := make([]upstreamAccountImportInput, 0, len(payload.Accounts))
	for _, raw := range payload.Accounts {
		credentials := importCredentials(raw)
		token := credentials["access_token"]
		if token == "" {
			failed++
			continue
		}
		imports = append(imports, upstreamAccountImportInput{Token: token, Data: normalizeImportedAccountData(raw, false)})
	}
	for start := 0; start < len(imports); start += upstreamAccountBatchSize {
		end := min(start+upstreamAccountBatchSize, len(imports))
		results, err := h.store.SaveUpstreamAccountBatch(imports[start:end])
		if err != nil {
			failed += end - start
			continue
		}
		for _, result := range results {
			if result.Inserted {
				added++
			} else {
				skipped++
			}
			if h.syncAccount(&result.Account) == nil {
				synced++
			} else {
				failed++
			}
		}
	}
	errorMessage := ""
	if failed > 0 {
		errorMessage = "部分账号导入或同步失败"
	}
	lastRun := map[string]any{"started_at": time.Now().UTC().Format(time.RFC3339Nano), "ended_at": time.Now().UTC().Format(time.RFC3339Nano), "fetched": len(payload.Accounts), "added": added, "skipped": skipped, "synced": synced, "failed": failed, "error": errorMessage}
	stored["session_json_auto_import_last_run"] = lastRun
	return h.store.saveStoredSettings(stored)
}
