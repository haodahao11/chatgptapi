package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"chatgptapi/internal/logging"
)

func (s *Store) loadRemoteList(name string) ([]map[string]any, error) {
	stored, err := s.loadStoredSettings()
	if err != nil {
		return nil, err
	}
	raw, _ := stored[name].([]any)
	items := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		if item, ok := entry.(map[string]any); ok {
			items = append(items, item)
		}
	}
	return items, nil
}
func (s *Store) saveRemoteList(name string, items []map[string]any) error {
	stored, err := s.loadStoredSettings()
	if err != nil {
		return err
	}
	stored[name] = items
	return s.saveStoredSettings(stored)
}
func (s *Store) getRemoteItem(name, id string) (map[string]any, bool, error) {
	items, err := s.loadRemoteList(name)
	if err != nil {
		return nil, false, err
	}
	for _, item := range items {
		if textValue(item["id"]) == id {
			return item, true, nil
		}
	}
	return nil, false, nil
}
func (s *Store) saveRemoteJob(key string, job map[string]any) error {
	stored, err := s.loadStoredSettings()
	if err != nil {
		return err
	}
	jobs, _ := stored["remote_import_jobs"].(map[string]any)
	if jobs == nil {
		jobs = map[string]any{}
	}
	if _, exists := jobs[key]; !exists && len(jobs) >= 128 {
		oldestKey := ""
		var oldest time.Time
		for currentKey, raw := range jobs {
			item, _ := raw.(map[string]any)
			updated, _ := time.Parse(time.RFC3339Nano, textValue(item["updated_at"]))
			if oldestKey == "" || updated.Before(oldest) {
				oldestKey = currentKey
				oldest = updated
			}
		}
		if oldestKey != "" {
			delete(jobs, oldestKey)
		}
	}
	jobs[key] = job
	stored["remote_import_jobs"] = jobs
	return s.saveStoredSettings(stored)
}
func (s *Store) getRemoteJob(key string) map[string]any {
	stored, _ := s.loadStoredSettings()
	jobs, _ := stored["remote_import_jobs"].(map[string]any)
	job, _ := jobs[key].(map[string]any)
	return job
}

// persistRemoteImportJob 同时保存轮询记录和来源条目中的快照。
// 前端列表页只请求来源列表，因此不能只保存到独立的 job 表。
func (s *Store) persistRemoteImportJob(listName, id, jobKey string, job map[string]any) error {
	if err := s.saveRemoteJob(jobKey, job); err != nil {
		return err
	}
	items, err := s.loadRemoteList(listName)
	if err != nil {
		return err
	}
	found := false
	for _, item := range items {
		if textValue(item["id"]) == id {
			item["import_job"] = cloneMap(job)
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("远程导入来源不存在")
	}
	return s.saveRemoteList(listName, items)
}

func remoteImportJobActive(job map[string]any) bool {
	status := strings.ToLower(strings.TrimSpace(textValue(job["status"])))
	return status == "pending" || status == "running"
}

func appendImportError(job map[string]any, stage, name string, err error) {
	if err == nil {
		return
	}
	errorsList, _ := job["errors"].([]map[string]any)
	errorsList = append(errorsList, map[string]any{"stage": stage, "name": name, "error": err.Error()})
	job["errors"] = errorsList
	job["failed"] = toInt(job["failed"], 0) + 1
}

func advanceImportJob(job map[string]any, completed int) {
	job["completed"] = completed
	job["stage_completed"] = completed
	job["progress_completed"] = completed
	job["updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
}

func (h *Handler) serveRemoteImports(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/cpa/pools") {
		h.serveCPAPools(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/sub2api/servers") {
		h.serveSub2Servers(w, r)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
}

func (h *Handler) serveCPAPools(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/cpa/pools"), "/"), "/")
	if r.URL.Path == "/api/cpa/pools" {
		if r.Method == http.MethodGet {
			items, err := h.store.loadRemoteList("cpa_pools")
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"pools": sanitizeCPAPools(items)})
			return
		}
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		var input map[string]any
		if !decodeJSON(w, r, &input) {
			return
		}
		item, err := saveRemoteConnection(h.store, "cpa_pools", "pool_", input, []string{"name", "base_url", "secret_key"})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		items, err := h.store.loadRemoteList("cpa_pools")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"pool": sanitizeCPA(item), "pools": sanitizeCPAPools(items)})
		return
	}
	if len(parts) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "pool not found"})
		return
	}
	id := parts[0]
	if len(parts) == 1 && r.Method == http.MethodPost {
		if remoteImportJobActive(h.store.getRemoteJob("cpa:" + id)) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "CPA 导入任务正在执行"})
			return
		}
		var input map[string]any
		if !decodeJSON(w, r, &input) {
			return
		}
		items, err := h.store.loadRemoteList("cpa_pools")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		found := false
		for i, item := range items {
			if textValue(item["id"]) == id {
				for _, key := range []string{"name", "base_url", "secret_key"} {
					if value, ok := input[key]; ok && textValue(value) != "" {
						item[key] = value
					}
				}
				items[i] = item
				found = true
			}
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "pool not found"})
			return
		}
		if err := h.store.saveRemoteList("cpa_pools", items); err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"pools": sanitizeCPAPools(items)})
		return
	}
	if len(parts) == 1 && r.Method == http.MethodDelete {
		if remoteImportJobActive(h.store.getRemoteJob("cpa:" + id)) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "CPA 导入任务正在执行"})
			return
		}
		items, err := h.store.loadRemoteList("cpa_pools")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		next := []map[string]any{}
		for _, item := range items {
			if textValue(item["id"]) != id {
				next = append(next, item)
			}
		}
		if len(next) == len(items) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "pool not found"})
			return
		}
		if err := h.store.saveRemoteList("cpa_pools", next); err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"pools": sanitizeCPAPools(next)})
		return
	}
	pool, ok, err := h.store.getRemoteItem("cpa_pools", id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "pool not found"})
		return
	}
	if len(parts) == 2 && parts[1] == "files" && r.Method == http.MethodGet {
		files, err := h.listCPAFiles(pool)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"pool_id": id, "files": files})
		return
	}
	if len(parts) == 2 && parts[1] == "import" {
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, map[string]any{"import_job": h.store.getRemoteJob("cpa:" + id)})
			return
		}
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		var input struct {
			Names         []string `json:"names"`
			TargetGroupID *string  `json:"target_group_id"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		if len(input.Names) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "names is required"})
			return
		}
		if current := h.store.getRemoteJob("cpa:" + id); remoteImportJobActive(current) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "CPA 导入任务正在执行"})
			return
		}
		job := newImportJob(len(input.Names))
		if err := h.store.persistRemoteImportJob("cpa_pools", id, "cpa:"+id, job); err != nil {
			writeStoreError(w, err)
			return
		}
		names := append([]string(nil), input.Names...)
		var targetGroupID string
		if input.TargetGroupID != nil {
			targetGroupID = *input.TargetGroupID
		}
		go h.runCPAImport(id, pool, names, targetGroupID, job)
		writeJSON(w, http.StatusOK, map[string]any{"import_job": job})
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
}

func sanitizeCPA(item map[string]any) map[string]any {
	return map[string]any{"id": item["id"], "name": item["name"], "base_url": item["base_url"], "import_job": item["import_job"]}
}
func sanitizeCPAPools(items []map[string]any) []map[string]any {
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		result = append(result, sanitizeCPA(item))
	}
	return result
}
func saveRemoteConnection(store *Store, key, prefix string, input map[string]any, allowed []string) (map[string]any, error) {
	items, err := store.loadRemoteList(key)
	if err != nil {
		return nil, err
	}
	item := map[string]any{"id": prefix + newID("")[len(prefix):]}
	existingItem := false
	if existing := textValue(input["id"]); existing != "" {
		item["id"] = existing
		for _, current := range items {
			if textValue(current["id"]) == existing {
				item = cloneMap(current)
				existingItem = true
				break
			}
		}
	}
	for _, field := range allowed {
		if value, ok := input[field]; ok {
			// 前端脱敏编辑时会省略密钥；空字符串也不能覆盖已有凭据。
			if field == "secret_key" || field == "password" || field == "api_key" {
				if textValue(value) == "" {
					continue
				}
			}
			item[field] = strings.TrimSpace(textValue(value))
		}
	}
	baseURL := strings.TrimRight(strings.TrimSpace(textValue(item["base_url"])), "/")
	parsedBase, parseErr := url.Parse(baseURL)
	if parseErr != nil || parsedBase.Hostname() == "" || parsedBase.User != nil || (parsedBase.Scheme != "http" && parsedBase.Scheme != "https") {
		return nil, errors.New("base_url is required")
	}
	item["base_url"] = baseURL
	if prefix == "pool_" {
		if textValue(item["name"]) == "" {
			item["name"] = "CPA 账号池"
		}
	} else {
		if textValue(item["name"]) == "" {
			item["name"] = "Sub2API 服务"
		}
	}
	if !existingItem && prefix == "pool_" && textValue(item["secret_key"]) == "" {
		return nil, errors.New("secret_key is required")
	}
	if !existingItem && prefix == "sub_" && (textValue(item["api_key"]) == "" && (textValue(item["email"]) == "" || textValue(item["password"]) == "")) {
		return nil, errors.New("email+password or api_key is required")
	}
	found := false
	for i, current := range items {
		if current["id"] == item["id"] {
			items[i] = item
			found = true
		}
	}
	if !found {
		items = append(items, item)
	}
	return item, store.saveRemoteList(key, items)
}

func newImportJob(total int) map[string]any {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return map[string]any{"job_id": newID("job_"), "status": "running", "stage": "read_credentials", "stage_label": "读取远程凭据", "stage_total": total, "stage_completed": 0, "terminal": false, "progress_total": total, "progress_completed": 0, "status_label": "导入中", "tone": "info", "error": "", "summary_items": []any{}, "result_message": "", "result_tone": "info", "created_at": now, "updated_at": now, "total": total, "completed": 0, "added": 0, "skipped": 0, "synced": 0, "failed": 0, "failed_total": 0, "errors": []map[string]any{}, "events": []any{}}
}
func finishImportJob(job map[string]any) {
	failed := toInt(job["failed"], 0)
	job["status"] = "completed"
	job["stage"] = "completed"
	job["stage_label"] = "导入完成"
	job["stage_completed"] = job["progress_total"]
	job["progress_completed"] = job["progress_total"]
	job["terminal"] = true
	job["status_label"] = "导入完成"
	job["tone"] = "success"
	job["result_tone"] = "success"
	if failed > 0 {
		job["tone"] = "warning"
		job["result_tone"] = "warning"
	}
	job["result_message"] = fmt.Sprintf("已添加 %d，跳过 %d，同步 %d，失败 %d", toInt(job["added"], 0), toInt(job["skipped"], 0), toInt(job["synced"], 0), failed)
	job["updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	job["failed_total"] = toInt(job["failed"], 0)
}

type remoteAccountImportItem struct {
	Name string
	Data upstreamAccountImportInput
}

func (h *Handler) saveAndSyncRemoteAccountBatch(batch []remoteAccountImportItem, job map[string]any) {
	if len(batch) == 0 {
		return
	}
	inputs := make([]upstreamAccountImportInput, 0, len(batch))
	for _, item := range batch {
		inputs = append(inputs, item.Data)
	}
	results, err := h.store.SaveUpstreamAccountBatch(inputs)
	if err != nil {
		for _, item := range batch {
			appendImportError(job, "save", item.Name, err)
		}
		return
	}
	for index, result := range results {
		if result.Inserted {
			job["added"] = toInt(job["added"], 0) + 1
		} else {
			job["skipped"] = toInt(job["skipped"], 0) + 1
		}
		if syncErr := h.syncAccount(&result.Account); syncErr == nil {
			job["synced"] = toInt(job["synced"], 0) + 1
		} else {
			appendImportError(job, "sync", batch[index].Name, syncErr)
		}
	}
}

func (h *Handler) runCPAImport(id string, pool map[string]any, names []string, targetGroupID string, job map[string]any) {
	batch := make([]remoteAccountImportItem, 0, upstreamAccountBatchSize)
	for index, name := range names {
		advanceImportJob(job, index+1)
		payload, err := h.fetchCPAAccount(pool, name)
		if err != nil {
			appendImportError(job, "fetch", name, err)
			continue
		}
		credentials := importCredentials(payload)
		token, refresh := credentials["access_token"], credentials["refresh_token"]
		if token == "" {
			appendImportError(job, "fetch", name, errors.New("远程凭据缺少 access_token"))
			continue
		}
		data := normalizeImportedAccountData(payload, false)
		data["source_type"] = "web"
		if refresh != "" {
			data["refresh_token"] = refresh
		}
		if targetGroupID != "" {
			data["group_id"] = targetGroupID
		}
		batch = append(batch, remoteAccountImportItem{Name: name, Data: upstreamAccountImportInput{Token: token, Data: data}})
		if len(batch) == upstreamAccountBatchSize {
			h.saveAndSyncRemoteAccountBatch(batch, job)
			batch = batch[:0]
		}
	}
	h.saveAndSyncRemoteAccountBatch(batch, job)
	finishImportJob(job)
	if err := h.store.persistRemoteImportJob("cpa_pools", id, "cpa:"+id, job); err != nil {
		logging.Errorf("保存 CPA 导入任务失败：%v", err)
	}
}

func (h *Handler) remoteRequest(method, address string, headers map[string]string, body []byte) (map[string]any, error) {
	request, err := http.NewRequest(method, address, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	client := h.store.HTTPClientDefault(30*time.Second, true)
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		return nil
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 2<<20 {
		return nil, errors.New("远程服务响应超过 2MB 限制")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("远程服务返回 HTTP %d", response.StatusCode)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	return payload, nil
}
func (h *Handler) listCPAFiles(pool map[string]any) ([]map[string]any, error) {
	payload, err := h.remoteRequest(http.MethodGet, strings.TrimRight(textValue(pool["base_url"]), "/")+"/v0/management/auth-files", map[string]string{"Authorization": "Bearer " + textValue(pool["secret_key"]), "Accept": "application/json"}, nil)
	if err != nil {
		return nil, err
	}
	raw, _ := payload["files"].([]any)
	result := []map[string]any{}
	for _, entry := range raw {
		item, _ := entry.(map[string]any)
		name := textValue(item["name"])
		if name == "" {
			continue
		}
		result = append(result, map[string]any{"name": name, "email": firstText(item, "email", "account")})
	}
	return result, nil
}
func (h *Handler) fetchCPAAccount(pool map[string]any, name string) (map[string]any, error) {
	endpoint := strings.TrimRight(textValue(pool["base_url"]), "/") + "/v0/management/auth-files/download?name=" + url.QueryEscape(name)
	return h.remoteRequest(http.MethodGet, endpoint, map[string]string{"Authorization": "Bearer " + textValue(pool["secret_key"]), "Accept": "application/json"}, nil)
}

func (h *Handler) serveSub2Servers(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/sub2api/servers"), "/"), "/")
	if r.URL.Path == "/api/sub2api/servers" {
		if r.Method == http.MethodGet {
			items, err := h.store.loadRemoteList("sub2api_servers")
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"servers": sanitizeSub2Servers(items)})
			return
		}
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		var input map[string]any
		if !decodeJSON(w, r, &input) {
			return
		}
		item, err := saveRemoteConnection(h.store, "sub2api_servers", "sub_", input, []string{"name", "base_url", "email", "password", "api_key", "group_id"})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		items, err := h.store.loadRemoteList("sub2api_servers")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"server": sanitizeSub2(item), "servers": sanitizeSub2Servers(items)})
		return
	}
	if len(parts) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "server not found"})
		return
	}
	id := parts[0]
	if len(parts) == 1 && r.Method == http.MethodPost {
		if remoteImportJobActive(h.store.getRemoteJob("sub2:" + id)) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "Sub2API 导入任务正在执行"})
			return
		}
		var input map[string]any
		if !decodeJSON(w, r, &input) {
			return
		}
		items, err := h.store.loadRemoteList("sub2api_servers")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		found := false
		for i, item := range items {
			if textValue(item["id"]) == id {
				for _, key := range []string{"name", "base_url", "email", "password", "api_key", "group_id"} {
					if value, ok := input[key]; ok && textValue(value) != "" {
						item[key] = value
					}
				}
				items[i] = item
				found = true
			}
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "server not found"})
			return
		}
		if err := h.store.saveRemoteList("sub2api_servers", items); err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"servers": sanitizeSub2Servers(items)})
		return
	}
	if len(parts) == 1 && r.Method == http.MethodDelete {
		if remoteImportJobActive(h.store.getRemoteJob("sub2:" + id)) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "Sub2API 导入任务正在执行"})
			return
		}
		items, err := h.store.loadRemoteList("sub2api_servers")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		next := []map[string]any{}
		for _, item := range items {
			if textValue(item["id"]) != id {
				next = append(next, item)
			}
		}
		if len(next) == len(items) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "server not found"})
			return
		}
		if err := h.store.saveRemoteList("sub2api_servers", next); err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"servers": sanitizeSub2Servers(next)})
		return
	}
	server, ok, err := h.store.getRemoteItem("sub2api_servers", id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "server not found"})
		return
	}
	if len(parts) != 2 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
		return
	}
	switch parts[1] {
	case "groups":
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		groups, err := h.listSub2Groups(server)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"server_id": id, "groups": groups})
		return
	case "accounts":
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		accounts, err := h.listSub2Accounts(server, r.URL.Query().Get("group_id"))
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"server_id": id, "accounts": accounts})
		return
	case "import":
		h.serveSub2Import(w, r, id, server)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "接口不存在"})
}

func sanitizeSub2(item map[string]any) map[string]any {
	return map[string]any{"id": item["id"], "name": item["name"], "base_url": item["base_url"], "email": item["email"], "has_api_key": textValue(item["api_key"]) != "", "group_id": item["group_id"], "import_job": item["import_job"]}
}
func sanitizeSub2Servers(items []map[string]any) []map[string]any {
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		result = append(result, sanitizeSub2(item))
	}
	return result
}
func (h *Handler) sub2Headers(server map[string]any) (map[string]string, error) {
	if apiKey := textValue(server["api_key"]); apiKey != "" {
		return map[string]string{"x-api-key": apiKey, "Accept": "application/json"}, nil
	}
	email, password := textValue(server["email"]), textValue(server["password"])
	if email == "" || password == "" {
		return nil, errors.New("sub2api server requires email+password or api_key")
	}
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	payload, err := h.remoteRequest(http.MethodPost, strings.TrimRight(textValue(server["base_url"]), "/")+"/api/v1/auth/login", map[string]string{"Content-Type": "application/json", "Accept": "application/json"}, body)
	if err != nil {
		return nil, err
	}
	token := findToken(payload)
	if token == "" {
		return nil, errors.New("sub2api 登录响应缺少 token")
	}
	return map[string]string{"Authorization": "Bearer " + token, "Accept": "application/json"}, nil
}
func findToken(value any) string {
	switch current := value.(type) {
	case map[string]any:
		for _, key := range []string{"access_token", "accessToken", "token"} {
			if token := textValue(current[key]); token != "" {
				return token
			}
		}
		for _, child := range current {
			if token := findToken(child); token != "" {
				return token
			}
		}
	case []any:
		for _, child := range current {
			if token := findToken(child); token != "" {
				return token
			}
		}
	}
	return ""
}
func extractRemoteList(payload map[string]any, keys ...string) []map[string]any {
	for _, key := range keys {
		if raw, ok := payload[key].([]any); ok {
			result := []map[string]any{}
			for _, entry := range raw {
				if item, ok := entry.(map[string]any); ok {
					result = append(result, item)
				}
			}
			return result
		}
	}
	if data, ok := payload["data"].(map[string]any); ok {
		return extractRemoteList(data, keys...)
	}
	if data, ok := payload["data"].([]any); ok {
		result := []map[string]any{}
		for _, entry := range data {
			if item, ok := entry.(map[string]any); ok {
				result = append(result, item)
			}
		}
		return result
	}
	return nil
}
func (h *Handler) listSub2Groups(server map[string]any) ([]map[string]any, error) {
	headers, err := h.sub2Headers(server)
	if err != nil {
		return nil, err
	}
	payload, err := h.remoteRequest(http.MethodGet, strings.TrimRight(textValue(server["base_url"]), "/")+"/api/v1/admin/groups?page=1&page_size=200", headers, nil)
	if err != nil {
		return nil, err
	}
	raw := extractRemoteList(payload, "items", "groups", "list")
	result := []map[string]any{}
	for _, item := range raw {
		result = append(result, map[string]any{"id": textValue(item["id"]), "name": textValue(item["name"]), "description": textValue(item["description"]), "platform": textValue(item["platform"]), "status": textValue(item["status"]), "account_count": toInt(item["account_count"], 0), "active_account_count": toInt(item["active_account_count"], 0)})
	}
	return result, nil
}
func (h *Handler) listSub2Accounts(server map[string]any, groupID string) ([]map[string]any, error) {
	headers, err := h.sub2Headers(server)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(textValue(server["base_url"]), "/") + "/api/v1/admin/accounts?page=1&page_size=200"
	if groupID != "" {
		endpoint += "&group_id=" + url.QueryEscape(groupID)
	}
	payload, err := h.remoteRequest(http.MethodGet, endpoint, headers, nil)
	if err != nil {
		return nil, err
	}
	raw := extractRemoteList(payload, "items", "accounts", "list")
	result := []map[string]any{}
	for _, item := range raw {
		result = append(result, map[string]any{"id": textValue(item["id"]), "name": textValue(item["name"]), "email": firstText(item, "email", "name"), "plan_type": firstText(item, "plan_type", "planType", "type"), "status": textValue(item["status"]), "expires_at": textValue(item["expires_at"]), "remote_group_id": textValue(item["group_id"]), "remote_group_name": textValue(item["group_name"]), "has_access_token": findToken(item) != ""})
	}
	return result, nil
}

type sub2GroupBinding struct {
	RemoteGroupID string   `json:"remote_group_id"`
	Name          string   `json:"name"`
	AccountIDs    []string `json:"account_ids"`
}

func (h *Handler) fetchSub2AccountToken(server map[string]any, id string) (string, map[string]any, error) {
	headers, err := h.sub2Headers(server)
	if err != nil {
		return "", nil, err
	}
	endpoint := strings.TrimRight(textValue(server["base_url"]), "/") + "/api/v1/admin/accounts/" + url.PathEscape(id)
	payload, err := h.remoteRequest(http.MethodGet, endpoint, headers, nil)
	if err != nil {
		return "", nil, err
	}
	token := findToken(payload)
	if token == "" {
		return "", nil, errors.New("远程账号缺少 access_token")
	}
	account := payload
	if data, ok := payload["data"].(map[string]any); ok {
		account = data
	}
	meta := map[string]any{"email": firstText(account, "email", "name"), "type": firstText(account, "plan_type", "planType", "type")}
	for key, value := range importCredentials(account) {
		meta[key] = value
	}
	return token, meta, nil
}

func (h *Handler) serveSub2Import(w http.ResponseWriter, r *http.Request, id string, server map[string]any) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"import_job": h.store.getRemoteJob("sub2:" + id)})
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var input struct {
		AccountIDs          []string           `json:"account_ids"`
		TargetGroupID       *string            `json:"target_group_id"`
		CreateAccountGroups *bool              `json:"create_account_groups"`
		GroupBindings       []sub2GroupBinding `json:"group_bindings"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if len(input.AccountIDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account ids is required"})
		return
	}
	if current := h.store.getRemoteJob("sub2:" + id); remoteImportJobActive(current) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Sub2API 导入任务正在执行"})
		return
	}
	job := newImportJob(len(input.AccountIDs))
	if err := h.store.persistRemoteImportJob("sub2api_servers", id, "sub2:"+id, job); err != nil {
		writeStoreError(w, err)
		return
	}
	accountIDs := append([]string(nil), input.AccountIDs...)
	var targetGroupID string
	if input.TargetGroupID != nil {
		targetGroupID = *input.TargetGroupID
	}
	accountGroupIDs := map[string]string{}
	createGroups := input.CreateAccountGroups == nil || *input.CreateAccountGroups
	if targetGroupID == "" && createGroups {
		var err error
		accountGroupIDs, err = h.ensureSub2AccountGroups(input.GroupBindings)
		if err != nil {
			job["error"] = err.Error()
			appendImportError(job, "save", "local account groups", err)
			finishImportJob(job)
			_ = h.store.persistRemoteImportJob("sub2api_servers", id, "sub2:"+id, job)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	go h.runSub2Import(id, server, accountIDs, targetGroupID, accountGroupIDs, job)
	writeJSON(w, http.StatusOK, map[string]any{"import_job": job})
}

func (h *Handler) ensureSub2AccountGroups(bindings []sub2GroupBinding) (map[string]string, error) {
	groups, err := h.store.ListAccountGroups()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]string, len(groups))
	for _, group := range groups {
		byName[strings.ToLower(strings.TrimSpace(group.Name))] = group.ID
	}
	result := map[string]string{}
	for _, binding := range bindings {
		name := strings.TrimSpace(binding.Name)
		if name == "" {
			name = strings.TrimSpace(binding.RemoteGroupID)
		}
		if name == "" || len(binding.AccountIDs) == 0 {
			continue
		}
		groupID := byName[strings.ToLower(name)]
		if groupID == "" {
			group, saveErr := h.store.SaveAccountGroup(AccountGroupInput{Name: name, Priority: 1, Enabled: true})
			if saveErr != nil {
				return nil, saveErr
			}
			groupID = group.ID
			byName[strings.ToLower(name)] = groupID
		}
		for _, accountID := range binding.AccountIDs {
			if accountID = strings.TrimSpace(accountID); accountID != "" {
				result[accountID] = groupID
			}
		}
	}
	return result, nil
}

func (h *Handler) runSub2Import(id string, server map[string]any, accountIDs []string, targetGroupID string, accountGroupIDs map[string]string, job map[string]any) {
	batch := make([]remoteAccountImportItem, 0, upstreamAccountBatchSize)
	for index, accountID := range accountIDs {
		advanceImportJob(job, index+1)
		token, meta, err := h.fetchSub2AccountToken(server, accountID)
		if err != nil {
			appendImportError(job, "fetch", accountID, err)
			continue
		}
		data := normalizeImportedAccountData(meta, false)
		data["source_type"] = "codex"
		for key, value := range meta {
			data[key] = value
		}
		if targetGroupID != "" {
			data["group_id"] = targetGroupID
		} else if localGroupID := accountGroupIDs[accountID]; localGroupID != "" {
			data["group_id"] = localGroupID
		}
		batch = append(batch, remoteAccountImportItem{Name: accountID, Data: upstreamAccountImportInput{Token: token, Data: data}})
		if len(batch) == upstreamAccountBatchSize {
			h.saveAndSyncRemoteAccountBatch(batch, job)
			batch = batch[:0]
		}
	}
	h.saveAndSyncRemoteAccountBatch(batch, job)
	finishImportJob(job)
	if err := h.store.persistRemoteImportJob("sub2api_servers", id, "sub2:"+id, job); err != nil {
		logging.Errorf("保存 Sub2API 导入任务失败：%v", err)
	}
}
