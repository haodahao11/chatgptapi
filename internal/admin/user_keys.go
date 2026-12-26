package admin

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type UserKeyInput struct {
	Name                 string `json:"name"`
	Count                int    `json:"count"`
	AllowChat            bool   `json:"allow_chat"`
	AllowImage           bool   `json:"allow_image"`
	ChatLimit            int64  `json:"chat_limit"`
	ImageLimit           int64  `json:"image_limit"`
	ConcurrencyLimit     int64  `json:"concurrency_limit"`
	ImageCooldownEnabled bool   `json:"image_cooldown_enabled"`
}

type ManagedUserKey struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Role             string              `json:"role"`
	Enabled          bool                `json:"enabled"`
	AllowChat        bool                `json:"allow_chat"`
	AllowImage       bool                `json:"allow_image"`
	ChatLimit        int64               `json:"chat_limit"`
	ImageLimit       int64               `json:"image_limit"`
	ChatUsed         int64               `json:"chat_used"`
	ImageUsed        int64               `json:"image_used"`
	ChatReserved     int64               `json:"chat_reserved"`
	ImageReserved    int64               `json:"image_reserved"`
	ChatNeedsReview  int64               `json:"chat_needs_review"`
	ImageNeedsReview int64               `json:"image_needs_review"`
	ChatAvailable    int64               `json:"chat_available"`
	ImageAvailable   int64               `json:"image_available"`
	ConcurrencyLimit int64               `json:"concurrency_limit"`
	Concurrency      *UserKeyConcurrency `json:"concurrency"`
	ImageCooldown    any                 `json:"image_cooldown,omitempty"`
	KeyValue         string              `json:"key_value,omitempty"`
	CreatedAt        string              `json:"created_at"`
	FirstUsedAt      *string             `json:"first_used_at"`
	Status           string              `json:"status"`
}

type CreatedManagedUserKeys struct {
	Items   []ManagedUserKey `json:"items"`
	RawKeys []string         `json:"raw_keys"`
}

type userKeyBackupRow struct {
	Key, Name, CreatedAt, FirstUsedAt, Status                    string
	AllowChat, AllowImage                                        bool
	ChatLimit, ChatUsed, ImageLimit, ImageUsed, ConcurrencyLimit int64
}

func parseUserKeyBackup(content string) ([]userKeyBackupRow, error) {
	reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(content, "\ufeff")))
	reader.Comma = '|'
	reader.FieldsPerRecord = 12
	reader.TrimLeadingSpace = true
	header, err := reader.Read()
	if err != nil {
		return nil, errors.New("备份文件格式无效")
	}
	expected := []string{"key", "name", "created_at", "first_used_at", "status", "allow_chat", "allow_image", "chat_limit", "chat_used", "image_limit", "image_used", "concurrency_limit"}
	if len(header) != len(expected) {
		return nil, errors.New("文件格式不正确，请使用用户密钥备份 TXT")
	}
	for i := range expected {
		if header[i] != expected[i] {
			return nil, errors.New("文件格式不正确，请使用用户密钥备份 TXT")
		}
	}
	rows := make([]userKeyBackupRow, 0)
	for {
		record, readErr := reader.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, errors.New("备份文件格式无效")
		}
		if len(rows) >= 2000 {
			return nil, errors.New("单次最多导入 2000 条用户密钥")
		}
		parseBool := func(value string) (bool, error) {
			switch strings.TrimSpace(value) {
			case "true":
				return true, nil
			case "false":
				return false, nil
			default:
				return false, errors.New("布尔值无效")
			}
		}
		parseInt := func(value string) (int64, error) {
			v, e := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if v < 0 && e == nil {
				e = errors.New("负数无效")
			}
			return v, e
		}
		chat, err1 := parseBool(record[5])
		image, err2 := parseBool(record[6])
		cl, err3 := parseInt(record[7])
		cu, err4 := parseInt(record[8])
		il, err5 := parseInt(record[9])
		iu, err6 := parseInt(record[10])
		concurrency, err7 := parseInt(record[11])
		status := strings.TrimSpace(record[4])
		if status != "正常" && status != "失效" {
			return nil, errors.New("备份文件中的状态值无效")
		}
		if !validUserKeyBackupTime(strings.TrimSpace(record[2]), false) || !validUserKeyBackupTime(strings.TrimSpace(record[3]), true) {
			return nil, errors.New("备份文件包含无效的时间字段")
		}
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || err6 != nil || err7 != nil || concurrency > 100 {
			return nil, errors.New("备份文件中有无效的权限或额度字段")
		}
		rows = append(rows, userKeyBackupRow{Key: strings.TrimSpace(record[0]), Name: strings.TrimSpace(record[1]), CreatedAt: strings.TrimSpace(record[2]), FirstUsedAt: strings.TrimSpace(record[3]), Status: status, AllowChat: chat, AllowImage: image, ChatLimit: cl, ChatUsed: cu, ImageLimit: il, ImageUsed: iu, ConcurrencyLimit: concurrency})
	}
	if len(rows) == 0 {
		return nil, errors.New("导入文件必须包含 1 到 2000 条密钥")
	}
	seen := map[string]struct{}{}
	for _, row := range rows {
		if row.Key == "" {
			return nil, errors.New("导入文件包含空 Key")
		}
		sum := sha256.Sum256([]byte(row.Key))
		hash := hex.EncodeToString(sum[:])
		if _, ok := seen[hash]; ok {
			return nil, errors.New("导入文件包含重复 Key")
		}
		seen[hash] = struct{}{}
	}
	return rows, nil
}

func validUserKeyBackupTime(value string, optional bool) bool {
	if value == "" {
		return optional
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
		if _, err := time.Parse(layout, value); err == nil {
			return true
		}
	}
	return false
}

func (s *Store) userKeyCipher() (cipher.AEAD, error) {
	s.keyOnce.Do(func() { s.keyAEAD, s.keyErr = s.loadUserKeyCipher() })
	return s.keyAEAD, s.keyErr
}

func (s *Store) loadUserKeyCipher() (cipher.AEAD, error) {
	secret := strings.TrimSpace(os.Getenv("CHATGPT2API_KEY_ENCRYPTION_SECRET"))
	if secret == "" {
		secretPath := filepath.Join(s.dataDirectory, "key_encryption_secret")
		if raw, err := os.ReadFile(secretPath); err == nil {
			secret = strings.TrimSpace(string(raw))
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("读取 User Key 加密密钥失败：%w", err)
		} else {
			generated := make([]byte, 32)
			if _, err := io.ReadFull(rand.Reader, generated); err != nil {
				return nil, err
			}
			secret = hex.EncodeToString(generated)
			if err := os.MkdirAll(filepath.Dir(secretPath), 0700); err != nil {
				return nil, err
			}
			temporary, err := os.CreateTemp(s.dataDirectory, ".key-secret-*")
			if err != nil {
				return nil, err
			}
			defer os.Remove(temporary.Name())
			if err := temporary.Chmod(0600); err != nil {
				temporary.Close()
				return nil, err
			}
			if _, err := temporary.WriteString(secret); err != nil {
				temporary.Close()
				return nil, err
			}
			if err := temporary.Sync(); err != nil {
				temporary.Close()
				return nil, err
			}
			if err := temporary.Close(); err != nil {
				return nil, err
			}
			if err := os.Link(temporary.Name(), secretPath); err != nil {
				if !errors.Is(err, os.ErrExist) {
					return nil, fmt.Errorf("创建 User Key 加密密钥失败：%w", err)
				}
				raw, err := os.ReadFile(secretPath)
				if err != nil {
					return nil, err
				}
				secret = strings.TrimSpace(string(raw))
			}
		}
	}
	if len(secret) < 32 {
		return nil, errors.New("CHATGPT2API_KEY_ENCRYPTION_SECRET 至少需要 32 个字符")
	}
	key := sha256.Sum256([]byte("chatgpt2api-go-user-key-v1\x00" + secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (s *Store) encryptUserKey(value string) (string, error) {
	aead, err := s.userKeyCipher()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	return "go-v1:" + base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(value), nil)), nil
}

func (s *Store) decryptUserKey(value string) (string, error) {
	aead, err := s.userKeyCipher()
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(value, "go-v1:") {
		return "", errors.New("密钥加密格式无效")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, "go-v1:"))
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errors.New("密钥加密数据无效")
	}
	nonce, ciphertext := raw[:aead.NonceSize()], raw[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", errors.New("密钥解密失败，请检查加密密钥配置")
	}
	return string(plain), nil
}

func (s *Store) ListManagedUserKeys(keyword string) ([]ManagedUserKey, error) {
	rows, err := s.db.Query(`SELECT id,name,key_prefix,enabled,allow_chat,allow_image,chat_limit,image_limit,chat_used,image_used,concurrency_limit,key_encrypted,created_at,first_used_at FROM user_keys ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]ManagedUserKey, 0)
	query := strings.ToLower(strings.TrimSpace(keyword))
	for rows.Next() {
		var item ManagedUserKey
		var enabled, allowChat, allowImage int
		var prefix, encrypted string
		if err := rows.Scan(&item.ID, &item.Name, &prefix, &enabled, &allowChat, &allowImage, &item.ChatLimit, &item.ImageLimit, &item.ChatUsed, &item.ImageUsed, &item.ConcurrencyLimit, &encrypted, &item.CreatedAt, &item.FirstUsedAt); err != nil {
			return nil, err
		}
		item.Role = "user"
		item.Enabled = enabled != 0
		item.AllowChat = allowChat != 0
		item.AllowImage = allowImage != 0
		item.Status = "normal"
		if !item.Enabled || (item.ChatLimit > 0 && item.ChatUsed >= item.ChatLimit && item.ImageLimit > 0 && item.ImageUsed >= item.ImageLimit) {
			item.Status = "invalid"
		}
		if encrypted != "" {
			item.KeyValue, err = s.decryptUserKey(encrypted)
			if err != nil {
				return nil, err
			}
		}
		if query != "" && !strings.Contains(strings.ToLower(item.Name), query) && !strings.Contains(strings.ToLower(item.ID), query) && !strings.Contains(strings.ToLower(prefix), query) && !strings.Contains(strings.ToLower(item.KeyValue), query) {
			continue
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 先关闭结果集再读取冷却状态，避免单连接 SQLite 在 rows 占用连接时再次查询导致死锁。
	rows.Close()
	reservationTotals, err := s.loadUserKeyReservationTotals()
	if err != nil {
		return nil, err
	}
	for index := range items {
		applyUserKeyReservationTotals(&items[index], reservationTotals[items[index].ID])
	}
	effective, _, _, err := s.settingsSnapshot()
	if err != nil {
		return nil, err
	}
	states, err := s.userKeyCooldownStates(items)
	if err != nil {
		return nil, err
	}
	enabled := effective["image_policy_cooldown_enabled"] == true
	for index := range items {
		s.applyUserKeyCooldownState(&items[index], enabled, states[items[index].ID])
	}
	s.applyUserKeyConcurrency(items)
	return items, nil
}

// ListManagedUserKeysPage 为管理列表按需解密当前页；关键词搜索保留完整 Key 搜索语义。
func (s *Store) ListManagedUserKeysPage(keyword, status, createdDate string, timezoneOffset, page, size int) ([]ManagedUserKey, int, int64, int64, error) {
	page = max(1, page)
	size = max(1, min(size, 200))
	start := int(^uint(0) >> 1)
	if page-1 <= start/size {
		start = (page - 1) * size
	}
	query := strings.ToLower(strings.TrimSpace(keyword))
	if query != "" {
		items, err := s.ListManagedUserKeys(query)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		return filterManagedUserKeyPage(items, status, createdDate, timezoneOffset, start, size)
	}
	reservationTotals, err := s.loadUserKeyReservationTotals()
	if err != nil {
		return nil, 0, 0, 0, err
	}

	rows, err := s.db.Query(`SELECT id,name,key_prefix,enabled,allow_chat,allow_image,chat_limit,image_limit,chat_used,image_used,concurrency_limit,key_encrypted,created_at,first_used_at FROM user_keys ORDER BY id DESC`)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	type pageItem struct {
		item      ManagedUserKey
		prefix    string
		encrypted string
	}
	selected := make([]pageItem, 0, size)
	var total int
	var chatRemaining, imageRemaining int64
	for rows.Next() {
		var item ManagedUserKey
		var enabled, allowChat, allowImage int
		var entry pageItem
		if err := rows.Scan(&item.ID, &item.Name, &entry.prefix, &enabled, &allowChat, &allowImage, &item.ChatLimit, &item.ImageLimit, &item.ChatUsed, &item.ImageUsed, &item.ConcurrencyLimit, &entry.encrypted, &item.CreatedAt, &item.FirstUsedAt); err != nil {
			_ = rows.Close()
			return nil, 0, 0, 0, err
		}
		item.Role = "user"
		item.Enabled = enabled != 0
		item.AllowChat = allowChat != 0
		item.AllowImage = allowImage != 0
		item.Status = "normal"
		applyUserKeyReservationTotals(&item, reservationTotals[item.ID])
		invalid := !item.Enabled || (item.ChatLimit > 0 && item.ChatUsed >= item.ChatLimit && item.ImageLimit > 0 && item.ImageUsed >= item.ImageLimit)
		if invalid {
			item.Status = "invalid"
		}
		if !managedUserKeyMatchesFilters(item, status, createdDate, timezoneOffset) {
			continue
		}
		if item.ChatLimit > 0 {
			chatRemaining += item.ChatAvailable
		}
		if item.ImageLimit > 0 {
			imageRemaining += item.ImageAvailable
		}
		if total >= start && len(selected) < size {
			entry.item = item
			selected = append(selected, entry)
		}
		total++
	}
	rowsErr := rows.Err()
	closeErr := rows.Close()
	if rowsErr != nil {
		return nil, 0, 0, 0, rowsErr
	}
	if closeErr != nil {
		return nil, 0, 0, 0, closeErr
	}
	items := make([]ManagedUserKey, 0, len(selected))
	for _, entry := range selected {
		if entry.encrypted != "" {
			entry.item.KeyValue, err = s.decryptUserKey(entry.encrypted)
			if err != nil {
				return nil, 0, 0, 0, err
			}
		}
		items = append(items, entry.item)
	}
	effective, _, _, err := s.settingsSnapshot()
	if err != nil {
		return nil, 0, 0, 0, err
	}
	states, err := s.userKeyCooldownStates(items)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	enabled := effective["image_policy_cooldown_enabled"] == true
	for index := range items {
		s.applyUserKeyCooldownState(&items[index], enabled, states[items[index].ID])
	}
	s.applyUserKeyConcurrency(items)
	return items, total, chatRemaining, imageRemaining, nil
}

func filterManagedUserKeyPage(items []ManagedUserKey, status, createdDate string, timezoneOffset, start, size int) ([]ManagedUserKey, int, int64, int64, error) {
	filtered := make([]ManagedUserKey, 0, len(items))
	for _, item := range items {
		if managedUserKeyMatchesFilters(item, status, createdDate, timezoneOffset) {
			filtered = append(filtered, item)
		}
	}
	total := len(filtered)
	chatRemaining, imageRemaining := int64(0), int64(0)
	for _, item := range filtered {
		if item.ChatLimit > 0 {
			chatRemaining += item.ChatAvailable
		}
		if item.ImageLimit > 0 {
			imageRemaining += item.ImageAvailable
		}
	}
	start = min(start, total)
	end := min(start+size, total)
	return filtered[start:end], total, chatRemaining, imageRemaining, nil
}

func managedUserKeyMatchesFilters(item ManagedUserKey, status, createdDate string, timezoneOffset int) bool {
	invalid := !item.Enabled || (item.ChatLimit > 0 && item.ChatUsed >= item.ChatLimit && item.ImageLimit > 0 && item.ImageUsed >= item.ImageLimit)
	if status == "normal" && invalid || status == "invalid" && !invalid {
		return false
	}
	if createdDate != "" {
		created, createdErr := time.Parse(time.RFC3339Nano, item.CreatedAt)
		target, targetErr := time.Parse("2006-01-02", createdDate)
		if createdErr != nil || targetErr != nil || created.Add(time.Duration(-timezoneOffset)*time.Minute).Format("2006-01-02") != target.Format("2006-01-02") {
			return false
		}
	}
	return true
}

func (s *Store) CreateManagedUserKeys(input UserKeyInput) (CreatedManagedUserKeys, error) {
	input.Name = strings.TrimSpace(input.Name)
	if input.Count < 1 {
		input.Count = 1
	}
	if input.Count > 100 {
		return CreatedManagedUserKeys{}, errors.New("单次最多创建 100 条用户密钥")
	}
	if input.ChatLimit < 0 || input.ImageLimit < 0 || input.ConcurrencyLimit < 0 {
		return CreatedManagedUserKeys{}, errors.New("额度和并发限制不能小于零")
	}
	result := CreatedManagedUserKeys{Items: make([]ManagedUserKey, 0, input.Count), RawKeys: make([]string, 0, input.Count)}
	tx, err := s.db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	for i := 0; i < input.Count; i++ {
		secret := make([]byte, 24)
		if _, err := rand.Read(secret); err != nil {
			return result, err
		}
		key := "sk-" + base64.RawURLEncoding.EncodeToString(secret)
		hash := sha256.Sum256([]byte(key))
		encrypted, err := s.encryptUserKey(key)
		if err != nil {
			return result, err
		}
		name := input.Name
		if name == "" {
			name = key[:12] + "..."
		}
		if input.Count > 1 && input.Name != "" {
			name = fmt.Sprintf("%s %d", input.Name, i+1)
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		r, err := tx.Exec(`INSERT INTO user_keys(name,key_hash,key_prefix,enabled,quota,created_at,key_encrypted,allow_chat,allow_image,chat_limit,image_limit,chat_used,image_used,concurrency_limit) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, name, hex.EncodeToString(hash[:]), key[:12]+"...", 1, 0, now, encrypted, input.AllowChat, input.AllowImage, input.ChatLimit, input.ImageLimit, 0, 0, input.ConcurrencyLimit)
		if err != nil {
			return result, err
		}
		id, err := r.LastInsertId()
		if err != nil {
			return result, err
		}
		result.Items = append(result.Items, ManagedUserKey{ID: fmt.Sprint(id), Name: name, Role: "user", Enabled: true, AllowChat: input.AllowChat, AllowImage: input.AllowImage, ChatLimit: input.ChatLimit, ImageLimit: input.ImageLimit, ConcurrencyLimit: input.ConcurrencyLimit, KeyValue: key, CreatedAt: now, Status: "normal"})
		result.RawKeys = append(result.RawKeys, key)
	}
	if err := tx.Commit(); err != nil {
		return CreatedManagedUserKeys{}, err
	}
	reservationTotals, err := s.loadUserKeyReservationTotals()
	if err != nil {
		return CreatedManagedUserKeys{}, err
	}
	for index := range result.Items {
		applyUserKeyReservationTotals(&result.Items[index], reservationTotals[result.Items[index].ID])
	}
	return result, nil
}

func (s *Store) ImportManagedUserKeys(rows []userKeyBackupRow) ([]ManagedUserKey, error) {
	if len(rows) == 0 || len(rows) > 2000 {
		return nil, errors.New("导入文件必须包含 1 到 2000 条密钥")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, row := range rows {
		sum := sha256.Sum256([]byte(row.Key))
		encrypted, err := s.encryptUserKey(row.Key)
		if err != nil {
			return nil, err
		}
		created := row.CreatedAt
		if created == "" {
			created = time.Now().UTC().Format(time.RFC3339Nano)
		}
		enabled := row.Status != "失效"
		name := row.Name
		if name == "" {
			name = row.Key[:min(12, len(row.Key))]
			if len(row.Key) > 12 {
				name += "..."
			}
		}
		_, err = tx.Exec(`INSERT INTO user_keys(name,key_hash,key_prefix,enabled,quota,created_at,key_encrypted,allow_chat,allow_image,chat_limit,image_limit,chat_used,image_used,concurrency_limit,first_used_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(key_hash) DO UPDATE SET name=excluded.name,enabled=excluded.enabled,key_prefix=excluded.key_prefix,key_encrypted=excluded.key_encrypted,allow_chat=excluded.allow_chat,allow_image=excluded.allow_image,chat_limit=excluded.chat_limit,chat_used=excluded.chat_used,image_limit=excluded.image_limit,image_used=excluded.image_used,concurrency_limit=excluded.concurrency_limit,created_at=excluded.created_at,first_used_at=excluded.first_used_at`, name, hex.EncodeToString(sum[:]), row.Key[:min(12, len(row.Key))]+"...", enabled, 0, created, encrypted, row.AllowChat, row.AllowImage, row.ChatLimit, row.ImageLimit, row.ChatUsed, row.ImageUsed, row.ConcurrencyLimit, nullIfEmpty(row.FirstUsedAt))
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	allItems, err := s.ListManagedUserKeys("")
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]ManagedUserKey, len(allItems))
	for _, item := range allItems {
		byKey[item.KeyValue] = item
	}
	imported := make([]ManagedUserKey, 0, len(rows))
	for _, row := range rows {
		if item, ok := byKey[row.Key]; ok {
			imported = append(imported, item)
		}
	}
	return imported, nil
}

func nullIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (s *Store) UpdateManagedUserKey(id string, updates map[string]any) (ManagedUserKey, error) {
	items, err := s.BatchUpdateManagedUserKeys([]string{id}, updates)
	if err != nil {
		return ManagedUserKey{}, err
	}
	if len(items) == 0 {
		return ManagedUserKey{}, sql.ErrNoRows
	}
	return items[0], nil
}

func (s *Store) getManagedUserKey(id string) (ManagedUserKey, error) {
	var item ManagedUserKey
	var enabled, allowChat, allowImage int
	var encrypted string
	err := s.db.QueryRow(`SELECT id,name,enabled,allow_chat,allow_image,chat_limit,image_limit,chat_used,image_used,concurrency_limit,key_encrypted,created_at,first_used_at FROM user_keys WHERE id=?`, id).Scan(&item.ID, &item.Name, &enabled, &allowChat, &allowImage, &item.ChatLimit, &item.ImageLimit, &item.ChatUsed, &item.ImageUsed, &item.ConcurrencyLimit, &encrypted, &item.CreatedAt, &item.FirstUsedAt)
	if err != nil {
		return item, err
	}
	item.Role = "user"
	item.Enabled = enabled != 0
	item.AllowChat = allowChat != 0
	item.AllowImage = allowImage != 0
	reservationTotals, err := s.loadUserKeyReservationTotals()
	if err != nil {
		return item, err
	}
	applyUserKeyReservationTotals(&item, reservationTotals[item.ID])
	item.Status = "normal"
	if !item.Enabled || (item.ChatLimit > 0 && item.ChatUsed >= item.ChatLimit && item.ImageLimit > 0 && item.ImageUsed >= item.ImageLimit) {
		item.Status = "invalid"
	}
	if encrypted != "" {
		item.KeyValue, err = s.decryptUserKey(encrypted)
	}
	s.applyUserKeyCooldown(&item)
	return item, err
}

// userKeyLogName 仅读取可展示名称与已保存的脱敏前缀，避免日志路径解密或记录原始 Key。
func (s *Store) userKeyLogName(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "用户密钥"
	}
	var name, prefix string
	err := s.db.QueryRow(`SELECT name,key_prefix FROM user_keys WHERE id=?`, id).Scan(&name, &prefix)
	if err != nil {
		return "用户密钥"
	}
	name = strings.TrimSpace(name)
	if name != "" {
		return name
	}
	if prefix = strings.TrimSpace(prefix); prefix != "" {
		return prefix
	}
	return "用户密钥"
}

func (s *Store) normalizeLegacyUserKeyLogName(data map[string]any) {
	if data == nil || textValue(data["role"]) != "user" {
		return
	}
	id := textValue(data["key_id"])
	keyName := textValue(data["key_name"])
	if id != "" && (keyName == "" || keyName == id) {
		data["key_name"] = s.userKeyLogName(id)
	}
}

func (s *Store) DeleteUserKeyString(id string) error {
	result, err := s.db.Exec(`DELETE FROM user_keys WHERE id=?`, id)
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
	return nil
}

func (s *Store) BatchUpdateManagedUserKeys(ids []string, updates map[string]any) ([]ManagedUserKey, error) {
	if len(ids) == 0 {
		return []ManagedUserKey{}, nil
	}
	if len(updates) == 0 {
		return nil, errors.New("还没有检测到改动，请修改后再保存")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	updated := make([]string, 0, len(ids))
	seen := map[string]struct{}{}
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		sets := []string{"updated_at=?"}
		args := []any{time.Now().UTC().Format(time.RFC3339Nano)}
		for field, column := range map[string]string{"name": "name", "enabled": "enabled", "allow_chat": "allow_chat", "allow_image": "allow_image", "chat_limit": "chat_limit", "image_limit": "image_limit", "concurrency_limit": "concurrency_limit"} {
			if value, ok := updates[field]; ok {
				switch field {
				case "name":
					text, valid := value.(string)
					if !valid || strings.TrimSpace(text) == "" {
						return nil, errors.New("名称不能为空")
					}
					value = strings.TrimSpace(text)
				case "enabled", "allow_chat", "allow_image":
					if _, valid := value.(bool); !valid {
						return nil, errors.New("用户密钥状态或权限字段无效")
					}
				default:
					number, valid := value.(float64)
					if !valid || number < 0 || number != float64(int64(number)) {
						return nil, errors.New("额度和并发限制必须为非负整数")
					}
					value = int64(number)
				}
				sets = append(sets, column+"=?")
				args = append(args, value)
			}
		}
		if raw, ok := updates["key"].(string); ok {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				return nil, errors.New("密钥不能为空")
			}
			hash := sha256.Sum256([]byte(raw))
			encrypted, encryptErr := s.encryptUserKey(raw)
			if encryptErr != nil {
				return nil, encryptErr
			}
			sets = append(sets, "key_hash=?", "key_prefix=?", "key_encrypted=?")
			args = append(args, hex.EncodeToString(hash[:]), raw[:min(12, len(raw))]+"...", encrypted)
		}
		args = append(args, id)
		if clear, _ := updates["clear_image_cooldown"].(bool); clear {
			_, _ = tx.Exec(`DELETE FROM settings WHERE name=?`, "user_key_cooldown:"+id)
		}
		result, execErr := tx.Exec(`UPDATE user_keys SET `+strings.Join(sets, ",")+` WHERE id=?`, args...)
		if execErr != nil {
			return nil, execErr
		}
		count, _ := result.RowsAffected()
		if count > 0 {
			updated = append(updated, id)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	items := make([]ManagedUserKey, 0, len(updated))
	for _, id := range updated {
		item, err := s.getManagedUserKey(id)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func (s *Store) BatchDeleteManagedUserKeys(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	deleted := make([]string, 0, len(ids))
	seen := map[string]struct{}{}
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		result, err := tx.Exec(`DELETE FROM user_keys WHERE id=?`, id)
		if err != nil {
			return nil, err
		}
		count, _ := result.RowsAffected()
		if count > 0 {
			deleted = append(deleted, id)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return deleted, nil
}

func (s *Store) userKeyCooldownState(id string) map[string]any {
	state := map[string]any{}
	var raw string
	if s.db.QueryRow(`SELECT value FROM settings WHERE name=?`, "user_key_cooldown:"+id).Scan(&raw) == nil {
		_ = json.Unmarshal([]byte(raw), &state)
	}
	if state == nil {
		state = map[string]any{}
	}
	return state
}

func (s *Store) userKeyCooldownStates(items []ManagedUserKey) (map[string]map[string]any, error) {
	states := make(map[string]map[string]any, len(items))
	const batchSize = 256
	for start := 0; start < len(items); start += batchSize {
		end := min(start+batchSize, len(items))
		placeholders := make([]string, end-start)
		args := make([]any, 0, end-start)
		for index, item := range items[start:end] {
			placeholders[index] = "?"
			args = append(args, "user_key_cooldown:"+item.ID)
		}
		query := `SELECT name,value FROM settings WHERE name IN (` + strings.Join(placeholders, ",") + `)`
		rows, err := s.db.Query(query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name, raw string
			if err := rows.Scan(&name, &raw); err != nil {
				_ = rows.Close()
				return nil, err
			}
			state := map[string]any{}
			if err := json.Unmarshal([]byte(raw), &state); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("解析用户密钥冷却状态失败：%w", err)
			}
			id := strings.TrimPrefix(name, "user_key_cooldown:")
			states[id] = state
		}
		rowsErr := rows.Err()
		closeErr := rows.Close()
		if rowsErr != nil {
			return nil, rowsErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return states, nil
}

func (s *Store) saveUserKeyCooldownState(id string, state map[string]any) error {
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO settings(name,value,updated_at) VALUES(?,?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, "user_key_cooldown:"+id, string(encoded), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}
func (s *Store) applyUserKeyCooldown(item *ManagedUserKey) {
	effective, _, _, _ := s.settingsSnapshot()
	enabled := effective["image_policy_cooldown_enabled"] == true
	s.applyUserKeyCooldownState(item, enabled, s.userKeyCooldownState(item.ID))
}

func (s *Store) applyUserKeyCooldownState(item *ManagedUserKey, enabled bool, state map[string]any) {
	until := int64(toInt(state["blocked_until"], 0))
	now := time.Now().Unix()
	cooling := enabled && until > now
	expired := until > 0 && !cooling
	violations := toInt(state["violations"], 0)
	if !enabled || expired {
		violations = 0
	}
	view := map[string]any{"status": "normal", "label": "未违规", "tone": "muted", "violations": violations, "blocked_until": nil, "last_failure_code": textValue(state["last_failure_code"]), "last_failure_reason": textValue(state["last_failure_reason"]), "last_request_id": textValue(state["last_request_id"]), "triggered_at": nil, "can_clear": enabled && (cooling || (!expired && violations > 0))}
	if cooling {
		view["status"] = "violating"
		view["label"] = "违规中"
		view["tone"] = "danger"
		view["blocked_until"] = time.Unix(until, 0).UTC().Format(time.RFC3339Nano)
		if textValue(state["triggered_at"]) != "" {
			view["triggered_at"] = textValue(state["triggered_at"])
		}
	}
	item.ImageCooldown = view
}
func (s *Store) CheckUserKeyImageCooldown(id string) error {
	effective, _, _, _ := s.settingsSnapshot()
	if effective["image_policy_cooldown_enabled"] != true {
		return nil
	}
	state := s.userKeyCooldownState(id)
	until := int64(toInt(state["blocked_until"], 0))
	if until > time.Now().Unix() {
		if notice := s.UserKeyPolicyNotice(id); notice != "" {
			return fmt.Errorf("%w: %s", ErrUserKeyImageCooldown, notice)
		}
		return fmt.Errorf("%w: 内容策略违规冷却中，请稍后重试", ErrUserKeyImageCooldown)
	}
	return nil
}

// UserKeyPolicyNotice 返回用户密钥违规冷却期间应直接返回给调用方的提示。
// 该方法只读取状态，不申请并发、额度或任务槽位。
func (s *Store) UserKeyPolicyNotice(id string) string {
	effective, _, _, _ := s.settingsSnapshot()
	if effective["image_policy_cooldown_enabled"] != true {
		return ""
	}
	state := s.userKeyCooldownState(id)
	now := time.Now().Unix()
	until := int64(toInt(state["blocked_until"], 0))
	if until <= now {
		return ""
	}
	threshold := toInt(effective["image_policy_violation_threshold"], 3)
	if threshold < 1 {
		threshold = 3
	}
	minutes := toInt(effective["image_policy_cooldown_minutes"], 10)
	if minutes < 1 {
		minutes = 1
	}
	return fmt.Sprintf("您已连续累计违规%d次，将限制调用%d分钟", threshold, minutes)
}
func (s *Store) ClearUserKeyCooldown(id string) error {
	_, err := s.db.Exec(`DELETE FROM settings WHERE name=?`, "user_key_cooldown:"+id)
	return err
}
func (s *Store) RecordUserKeyImageResult(id string, success bool, reason, requestID string) error {
	if id == "" {
		return nil
	}
	effective, _, _, _ := s.settingsSnapshot()
	if effective["image_policy_cooldown_enabled"] != true {
		return nil
	}
	state := s.userKeyCooldownState(id)
	if success {
		state = map[string]any{}
		return s.saveUserKeyCooldownState(id, state)
	}
	now := time.Now().Unix()
	state["violations"] = toInt(state["violations"], 0) + 1
	state["last_failure_code"] = "content_policy_violation"
	state["last_failure_reason"] = truncateText(reason, 500)
	state["last_request_id"] = requestID
	threshold := toInt(effective["image_policy_violation_threshold"], 3)
	if threshold < 1 {
		threshold = 3
	}
	if toInt(state["violations"], 0) >= threshold {
		minutes := toInt(effective["image_policy_cooldown_minutes"], 10)
		if minutes < 1 {
			minutes = 1
		}
		state["triggered_at"] = time.Now().UTC().Format(time.RFC3339Nano)
		state["blocked_until"] = now + int64(minutes*60)
	}
	return s.saveUserKeyCooldownState(id, state)
}
