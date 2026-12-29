package admin

import (
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db                       *sql.DB
	dataDirectory            string
	keyOnce                  sync.Once
	keyAEAD                  cipher.AEAD
	keyErr                   error
	proxyRoundRobin          sync.Map
	proxyRoundRobinCount     atomic.Int64
	proxyRoundRobinFallback  atomic.Uint64
	proxyTransports          map[string]proxyTransportEntry
	proxyTransportMu         sync.Mutex
	imageAccountSlots        sync.Map
	imageAccountSlotsMu      sync.Mutex
	imageAccountQuotaMu      sync.Mutex
	imageAccountQuotaHeld    map[string]int64
	imageAccountQuotaBudget  map[string]imageAccountQuotaBudget
	imageAccountQuotaDeleted map[string]bool
	imageSlotWaitMu          sync.Mutex
	imageSlotWaitCh          chan struct{}
	imageResponseProcessingMu      sync.Mutex
	imageResponseProcessingChanged chan struct{}
	imageResponseProcessingWaiters []*imageResponseProcessingWaiter
	imageResponseProcessingAdmissionWaiters []*imageResponseProcessingWaiter
	imageResponseProcessingActive  int
	userKeyConcurrencyMu     sync.Mutex
	userKeyConcurrency       map[string]int64
	userKeyPolicyMu          sync.Mutex
	accountSyncLocks         sync.Map
	editableTasksMu          sync.Mutex
	activeCallsMu            sync.Mutex
	activeCalls              map[string]map[string]any
	activeCallEvents         map[string][]map[string]any
	clearanceMu              sync.Mutex
	clearanceCache           map[string]clearanceCacheEntry
	settingsMu               sync.Mutex
	settingsCache            *settingsCacheEntry
	settingsAt               time.Time
	userAPIModelMu           sync.RWMutex
	userAPIModelCache        *userAPIModelCacheEntry
	callLogCacheMu           sync.Mutex
	callLogCacheVersion      uint64
	callLogCache             map[string]callLogCacheEntry
	genboxPushMu             sync.Mutex
	genboxPushQueue          chan string
	genboxPushStop           chan struct{}
	genboxPushClosed         bool
	genboxPushWorkers        sync.WaitGroup
	genboxPushPending        sync.Map
	accountGroupNamesMu      sync.RWMutex
	accountGroupNames        map[string]string
	authAttempts             authAttemptLimiter
}

type callLogCacheEntry struct {
	version   uint64
	createdAt time.Time
	body      []byte
}

type Account struct {
	ID          int64  `json:"id"`
	Email       string `json:"email"`
	Group       string `json:"group"`
	Enabled     bool   `json:"enabled"`
	Concurrency int    `json:"concurrency"`
	Proxy       string `json:"proxy"`
	Notes       string `json:"notes"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

type AccountInput struct {
	Email       string `json:"email"`
	Group       string `json:"group"`
	Enabled     bool   `json:"enabled"`
	Concurrency int    `json:"concurrency"`
	Proxy       string `json:"proxy"`
	Notes       string `json:"notes"`
}

type UserKey struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Prefix    string `json:"prefix"`
	Enabled   bool   `json:"enabled"`
	Quota     int64  `json:"quota"`
	CreatedAt string `json:"created_at"`
}

type CreatedUserKey struct {
	UserKey
	Key string `json:"key"`
}

type settingsCacheEntry struct {
	effective map[string]any
	stored    map[string]any
	revision  string
}

func Open(path string) (*Store, error) {
	dsn := path
	if !strings.Contains(dsn, "?") {
		dsn += "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开管理数据库失败：%w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	if _, err := db.Exec(`PRAGMA foreign_keys=ON;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("初始化管理数据库失败：%w", err)
	}
	const schema = `
CREATE TABLE IF NOT EXISTS accounts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  email TEXT NOT NULL COLLATE NOCASE UNIQUE,
  group_name TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1,
  concurrency INTEGER NOT NULL DEFAULT 1 CHECK(concurrency BETWEEN 1 AND 128),
  proxy TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS upstream_accounts (
  management_id TEXT PRIMARY KEY,
  access_token TEXT NOT NULL UNIQUE,
  refresh_token TEXT NOT NULL DEFAULT '',
  data TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_upstream_accounts_created_at ON upstream_accounts(created_at);
CREATE TABLE IF NOT EXISTS account_groups (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  proxy TEXT NOT NULL DEFAULT '',
  proxy_group_id TEXT NOT NULL DEFAULT '',
  priority INTEGER NOT NULL DEFAULT 1 CHECK(priority BETWEEN 1 AND 10000),
  enabled INTEGER NOT NULL DEFAULT 1,
  notes TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS user_keys (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  key_hash TEXT NOT NULL UNIQUE,
  key_prefix TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  quota INTEGER NOT NULL DEFAULT 0 CHECK(quota >= 0),
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (
  name TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS proxy_groups (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  strategy TEXT NOT NULL DEFAULT 'request_random',
  rotation_interval_minutes REAL NOT NULL DEFAULT 0,
  enabled INTEGER NOT NULL DEFAULT 1,
  notes TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS proxy_nodes (
  id TEXT PRIMARY KEY,
  group_id TEXT NOT NULL,
  name TEXT NOT NULL,
  url TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  image_concurrency_limit INTEGER NOT NULL DEFAULT 0,
  notes TEXT NOT NULL DEFAULT '',
  health TEXT NOT NULL DEFAULT '{}',
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS call_records (
  id TEXT PRIMARY KEY,
  created_at TEXT NOT NULL,
  data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS call_record_projection (
  id TEXT PRIMARY KEY,
  created_at TEXT NOT NULL,
  record_type TEXT NOT NULL DEFAULT 'call',
  outcome TEXT NOT NULL DEFAULT 'unknown',
  endpoint TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  account_email TEXT NOT NULL DEFAULT '',
  business TEXT NOT NULL DEFAULT 'other',
  conversation_id TEXT NOT NULL DEFAULT '',
  started_at TEXT NOT NULL DEFAULT '',
  day TEXT NOT NULL DEFAULT '',
  search_text TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS image_assets (
  path TEXT PRIMARY KEY,
  created_at TEXT NOT NULL,
  metadata TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS image_tasks (
  id TEXT PRIMARY KEY,
  owner_id TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS quota_reservations (
  id TEXT PRIMARY KEY,
  user_key_id TEXT NOT NULL,
  kind TEXT NOT NULL CHECK(kind IN ('chat','image')),
  units INTEGER NOT NULL CHECK(units > 0),
  settled_units INTEGER NOT NULL DEFAULT 0 CHECK(settled_units >= 0),
  state TEXT NOT NULL DEFAULT 'reserved' CHECK(state IN ('reserved','committed','released')),
  recovery_state TEXT NOT NULL DEFAULT '',
  policy_epoch TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_quota_reservations_active ON quota_reservations(user_key_id,kind,state);
CREATE TABLE IF NOT EXISTS editable_file_tasks (
  id TEXT PRIMARY KEY,
  owner_id TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS image_storage_targets (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  account_id TEXT NOT NULL DEFAULT '',
  bucket TEXT NOT NULL DEFAULT '',
  access_key_id TEXT NOT NULL DEFAULT '',
  secret_access_key TEXT NOT NULL DEFAULT '',
  prefix TEXT NOT NULL DEFAULT 'images',
  public_base_url TEXT NOT NULL DEFAULT '',
  signed_url_expiry_minutes INTEGER NOT NULL DEFAULT 60,
  upload_timeout_secs INTEGER NOT NULL DEFAULT 60,
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS prompt_sources (
  id TEXT PRIMARY KEY,
  enabled INTEGER NOT NULL DEFAULT 1,
  sort_order INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL
);`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("创建管理数据表失败：%w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_call_records_created_at ON call_records(created_at)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("创建调用记录时间索引失败：%w", err)
	}
	for statement, label := range map[string]string{
		`CREATE INDEX IF NOT EXISTS idx_call_record_projection_created_at ON call_record_projection(created_at)`:                              "创建日志投影时间索引",
		`CREATE INDEX IF NOT EXISTS idx_call_record_projection_type_created_at ON call_record_projection(record_type,created_at)`:             "创建日志投影类型索引",
		`CREATE INDEX IF NOT EXISTS idx_call_record_projection_day_created_at ON call_record_projection(day,created_at)`:                      "创建日志投影日期索引",
		`CREATE INDEX IF NOT EXISTS idx_call_record_projection_outcome_created_at ON call_record_projection(outcome,created_at)`:              "创建日志投影状态索引",
		`CREATE INDEX IF NOT EXISTS idx_call_record_projection_endpoint_created_at ON call_record_projection(endpoint,created_at)`:            "创建日志投影接口索引",
		`CREATE INDEX IF NOT EXISTS idx_call_record_projection_model_created_at ON call_record_projection(model,created_at)`:                  "创建日志投影模型索引",
		`CREATE INDEX IF NOT EXISTS idx_call_record_projection_account_created_at ON call_record_projection(account_email,created_at)`:        "创建日志投影账号索引",
		`CREATE INDEX IF NOT EXISTS idx_call_record_projection_conversation_created_at ON call_record_projection(conversation_id,created_at)`: "创建日志投影会话索引",
	} {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("%s失败：%w", label, err)
		}
	}
	for statement, label := range map[string]string{
		`CREATE INDEX IF NOT EXISTS idx_image_tasks_owner_created_at ON image_tasks(owner_id,created_at)`:                 "创建图片任务索引",
		`CREATE INDEX IF NOT EXISTS idx_editable_file_tasks_owner_created_at ON editable_file_tasks(owner_id,created_at)`: "创建可编辑文件任务索引",
	} {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("%s失败：%w", label, err)
		}
	}
	// 为旧版日志投影补充搜索文本列，随后由同步逻辑一次性回填历史记录。
	if _, err := db.Exec(`ALTER TABLE call_record_projection ADD COLUMN search_text TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		_ = db.Close()
		return nil, fmt.Errorf("升级日志投影搜索列失败：%w", err)
	}
	// 为旧版 Go 原型的 User Key 表增加完整管理投影字段，保留已有记录。
	for _, statement := range []string{
		`ALTER TABLE user_keys ADD COLUMN key_encrypted TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE user_keys ADD COLUMN allow_chat INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE user_keys ADD COLUMN allow_image INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE user_keys ADD COLUMN chat_limit INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE user_keys ADD COLUMN image_limit INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE user_keys ADD COLUMN chat_used INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE user_keys ADD COLUMN image_used INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE user_keys ADD COLUMN concurrency_limit INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE user_keys ADD COLUMN first_used_at TEXT`,
		`ALTER TABLE user_keys ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE quota_reservations ADD COLUMN recovery_state TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE quota_reservations ADD COLUMN policy_epoch TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := db.Exec(statement); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			_ = db.Close()
			return nil, fmt.Errorf("升级 User Key 数据表失败：%w", err)
		}
	}
	if err := syncCallRecordProjection(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("同步调用日志投影失败：%w", err)
	}
	return &Store{db: db, dataDirectory: filepath.Dir(path), imageSlotWaitCh: make(chan struct{})}, nil
}

func (s *Store) Close() error {
	s.shutdownGenBoxPushWorkers()
	return s.db.Close()
}

func (s *Store) ListAccounts() ([]Account, error) {
	rows, err := s.db.Query(`SELECT id,email,group_name,enabled,concurrency,proxy,notes,created_at,updated_at FROM accounts ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Account, 0)
	for rows.Next() {
		var item Account
		var enabled int
		if err := rows.Scan(&item.ID, &item.Email, &item.Group, &enabled, &item.Concurrency, &item.Proxy, &item.Notes, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		item.Enabled = enabled != 0
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) SaveAccount(id int64, input AccountInput) (Account, error) {
	input.Email = strings.TrimSpace(input.Email)
	input.Group = strings.TrimSpace(input.Group)
	input.Proxy = strings.TrimSpace(input.Proxy)
	input.Notes = strings.TrimSpace(input.Notes)
	if input.Email == "" || !strings.Contains(input.Email, "@") {
		return Account{}, errors.New("邮箱格式无效")
	}
	if input.Concurrency < 1 || input.Concurrency > 128 {
		return Account{}, errors.New("并发数必须在 1 到 128 之间")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if id == 0 {
		result, err := s.db.Exec(`INSERT INTO accounts(email,group_name,enabled,concurrency,proxy,notes,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, input.Email, input.Group, input.Enabled, input.Concurrency, input.Proxy, input.Notes, now, now)
		if err != nil {
			return Account{}, fmt.Errorf("保存账号失败：%w", err)
		}
		id, err = result.LastInsertId()
		if err != nil {
			return Account{}, err
		}
	} else {
		result, err := s.db.Exec(`UPDATE accounts SET email=?,group_name=?,enabled=?,concurrency=?,proxy=?,notes=?,updated_at=? WHERE id=?`, input.Email, input.Group, input.Enabled, input.Concurrency, input.Proxy, input.Notes, now, id)
		if err != nil {
			return Account{}, fmt.Errorf("更新账号失败：%w", err)
		}
		count, _ := result.RowsAffected()
		if count == 0 {
			return Account{}, sql.ErrNoRows
		}
	}
	items, err := s.ListAccounts()
	if err != nil {
		return Account{}, err
	}
	for _, item := range items {
		if item.ID == id {
			return item, nil
		}
	}
	return Account{}, sql.ErrNoRows
}

func (s *Store) DeleteAccount(id int64) error {
	result, err := s.db.Exec(`DELETE FROM accounts WHERE id=?`, id)
	if err != nil {
		return err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) ListUserKeys() ([]UserKey, error) {
	rows, err := s.db.Query(`SELECT id,name,key_prefix,enabled,quota,created_at FROM user_keys ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]UserKey, 0)
	for rows.Next() {
		var item UserKey
		var enabled int
		if err := rows.Scan(&item.ID, &item.Name, &item.Prefix, &enabled, &item.Quota, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.Enabled = enabled != 0
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) CreateUserKey(name string, quota int64) (CreatedUserKey, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return CreatedUserKey{}, errors.New("名称不能为空")
	}
	if quota < 0 {
		return CreatedUserKey{}, errors.New("额度不能小于零")
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return CreatedUserKey{}, fmt.Errorf("生成 API Key 失败：%w", err)
	}
	key := "sk-go-" + hex.EncodeToString(secret)
	hash := sha256.Sum256([]byte(key))
	prefix := key[:14] + "..."
	now := time.Now().UTC().Format(time.RFC3339)
	result, err := s.db.Exec(`INSERT INTO user_keys(name,key_hash,key_prefix,enabled,quota,created_at) VALUES(?,?,?,?,?,?)`, name, hex.EncodeToString(hash[:]), prefix, true, quota, now)
	if err != nil {
		return CreatedUserKey{}, fmt.Errorf("创建 API Key 失败：%w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return CreatedUserKey{}, err
	}
	return CreatedUserKey{UserKey: UserKey{ID: id, Name: name, Prefix: prefix, Enabled: true, Quota: quota, CreatedAt: now}, Key: key}, nil
}

func (s *Store) DeleteUserKey(id int64) error {
	result, err := s.db.Exec(`DELETE FROM user_keys WHERE id=?`, id)
	if err != nil {
		return err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) ValidateUserKey(key string) bool {
	_, err := s.AuthenticateUserKey(key)
	return err == nil
}

func (s *Store) Models(fallback []string) ([]string, error) {
	var raw string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE name='models'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	}
	if err != nil {
		return nil, err
	}
	var models []string
	if err := json.Unmarshal([]byte(raw), &models); err != nil {
		return nil, fmt.Errorf("读取模型配置失败：%w", err)
	}
	return models, nil
}

func (s *Store) SaveModels(models []string) error {
	encoded, err := json.Marshal(models)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO settings(name,value,updated_at) VALUES('models',?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, string(encoded), time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) Counts() (accounts, keys int, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*) FROM accounts`).Scan(&accounts)
	if err != nil {
		return
	}
	var upstreamAccounts int
	err = s.db.QueryRow(`SELECT COUNT(*) FROM upstream_accounts`).Scan(&upstreamAccounts)
	if err != nil {
		return
	}
	accounts += upstreamAccounts
	err = s.db.QueryRow(`SELECT COUNT(*) FROM user_keys WHERE enabled=1`).Scan(&keys)
	return
}

type dashboardAccountCounts struct {
	total    int
	active   int
	limited  int
	abnormal int
	disabled int
}

func (s *Store) DashboardAccountCounts() (dashboardAccountCounts, error) {
	upstreamAccounts, err := s.ListUpstreamAccounts()
	if err != nil {
		return dashboardAccountCounts{}, err
	}
	return s.dashboardAccountCountsFor(upstreamAccounts)
}

func (s *Store) dashboardAccountCountsFor(upstreamAccounts []UpstreamAccount) (dashboardAccountCounts, error) {
	var counts dashboardAccountCounts
	// 旧账号表仍由基础账号管理接口使用；上游账号表由导入/同步链路使用。
	// Dashboard 需要覆盖两种来源，不能只统计带 Access Token 的上游账号。
	var legacyTotal, legacyDisabled int
	if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN enabled=0 THEN 1 ELSE 0 END),0) FROM accounts`).Scan(&legacyTotal, &legacyDisabled); err != nil {
		return counts, err
	}
	counts.total = legacyTotal + len(upstreamAccounts)
	counts.disabled = legacyDisabled
	for _, account := range upstreamAccounts {
		projection := s.accountProjection(account)
		switch projection["status_category"] {
		case "normal":
			counts.active++
		case "limited":
			counts.limited++
		case "abnormal":
			counts.abnormal++
		case "disabled":
			counts.disabled++
		}
	}
	counts.active = counts.total - counts.disabled - counts.limited - counts.abnormal
	if counts.active < 0 {
		counts.active = 0
	}
	return counts, nil
}
