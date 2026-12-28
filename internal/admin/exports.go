package admin

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// QuotaReservation 是请求运行期对象。持久化任务只保存 ID，不保存本体。
type QuotaReservation struct {
	ID     string
	UserID string
	Kind   string
	Units  int64
}

// SettleUserKeyQuotaWithPolicy 在额度终态结算时同步处理明确的策略拒绝。
// 策略计数与额度预留绑定，并按 reservation 状态保证重复完成回调幂等。
func (s *Store) SettleUserKeyQuotaWithPolicy(reservationID string, actualUnits int64, policyFailure bool, reason, requestID string) error {
	policyViolationCount := 0
	if policyFailure {
		policyViolationCount = 1
	}
	return s.SettleUserKeyQuotaWithPolicyCount(reservationID, actualUnits, policyViolationCount, reason, requestID)
}

// SettleUserKeyQuotaWithPolicyCount 在额度终态结算时按明确违规响应数量更新策略状态。
// 策略计数与额度预留绑定，并按 reservation 状态保证重复完成回调幂等。
func (s *Store) SettleUserKeyQuotaWithPolicyCount(reservationID string, actualUnits int64, policyViolationCount int, reason, requestID string) error {
	s.userKeyPolicyMu.Lock()
	defer s.userKeyPolicyMu.Unlock()
	var userID, kind, epoch, state string
	if err := s.db.QueryRow(`SELECT user_key_id,kind,policy_epoch,state FROM quota_reservations WHERE id=?`, reservationID).Scan(&userID, &kind, &epoch, &state); err != nil {
		return err
	}
	if state != "reserved" {
		return nil
	}
	if err := s.SettleUserKeyQuota(reservationID, actualUnits); err != nil {
		return err
	}
	if kind != "image" && kind != "chat" {
		return nil
	}
	return s.applyUserKeyImagePolicySettlementCountLocked(userID, epoch, actualUnits, policyViolationCount, reason, requestID)
}

func (s *Store) applyUserKeyImagePolicySettlement(id, epoch string, actualUnits int64, policyFailure bool, reason, requestID string) error {
	s.userKeyPolicyMu.Lock()
	defer s.userKeyPolicyMu.Unlock()
	return s.applyUserKeyImagePolicySettlementLocked(id, epoch, actualUnits, policyFailure, reason, requestID)
}

func (s *Store) applyUserKeyImagePolicySettlementLocked(id, epoch string, actualUnits int64, policyFailure bool, reason, requestID string) error {
	policyViolationCount := 0
	if policyFailure {
		policyViolationCount = 1
	}
	return s.applyUserKeyImagePolicySettlementCountLocked(id, epoch, actualUnits, policyViolationCount, reason, requestID)
}

func (s *Store) applyUserKeyImagePolicySettlementCountLocked(id, epoch string, actualUnits int64, policyViolationCount int, reason, requestID string) error {
	if id == "" || (policyViolationCount <= 0 && actualUnits <= 0) {
		return nil
	}
	effective, _, _, _ := s.settingsSnapshot()
	if effective["image_policy_cooldown_enabled"] != true {
		return nil
	}
	state := s.userKeyCooldownState(id)
	if current := textValue(state["policy_epoch"]); current != "" && epoch != "" && current != epoch {
		return nil
	}
	now := time.Now().Unix()
	if int64(toInt(state["blocked_until"], 0)) > now {
		return nil
	}
	// 冷却已结束后开启新的违规周期，不能把上一周期的累计次数带入本周期。
	if int64(toInt(state["blocked_until"], 0)) > 0 {
		state = map[string]any{}
	}
	if policyViolationCount <= 0 {
		// 成功请求只清理当前 epoch 的违规状态，保留 epoch，避免旧请求完成后影响新一轮策略状态。
		clean := map[string]any{}
		if epoch != "" {
			clean["policy_epoch"] = epoch
		}
		return s.saveUserKeyCooldownState(id, clean)
	}
	state["violations"] = toInt(state["violations"], 0) + policyViolationCount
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
		state["policy_epoch"] = newPolicyEpoch()
	}
	return s.saveUserKeyCooldownState(id, state)
}

func newPolicyEpoch() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("epoch_%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func (s *Store) SaveImageBytes(data []byte, extension string, metadata map[string]any) (map[string]any, error) {
	return s.saveImageAsset(data, extension, metadata)
}

func (s *Store) ImageAssetURL(asset map[string]any) string {
	if remote := textValue(asset["cfbed_url"]); remote != "" {
		return remote
	}
	return "/images/" + textValue(asset["path"])
}
func (s *Store) PublicSettings() map[string]any {
	effective, _, _, _ := s.settingsSnapshot()
	return effective
}

var (
	ErrUserKeyCapabilityDenied = errors.New("用户密钥能力不足")
	ErrUserKeyQuotaExhausted   = errors.New("用户密钥额度已用完")
	ErrUserKeyImageCooldown    = errors.New("用户密钥图片违规冷却中")
)

func (s *Store) AuthorizeUserKey(key, kind string) (ManagedUserKey, error) {
	item, err := s.AuthenticateUserKey(key)
	if err != nil {
		return item, err
	}
	if kind == "image" || kind == "chat" {
		if err := s.CheckUserKeyImageCooldown(item.ID); err != nil {
			return item, err
		}
	}
	if item.ChatLimit > 0 && item.ChatUsed >= item.ChatLimit && item.ImageLimit > 0 && item.ImageUsed >= item.ImageLimit {
		result, disableErr := s.db.Exec(`UPDATE user_keys SET enabled=0,updated_at=? WHERE id=? AND enabled=1 AND chat_limit>0 AND chat_used>=chat_limit AND image_limit>0 AND image_used>=image_limit`, time.Now().UTC().Format(time.RFC3339Nano), item.ID)
		if disableErr != nil {
			return item, disableErr
		}
		if affected, affectedErr := result.RowsAffected(); affectedErr != nil {
			return item, affectedErr
		} else if affected > 0 {
			item.Enabled = false
		}
		return item, fmt.Errorf("%w: 对话和画图额度均已用完，密钥已停用", ErrUserKeyQuotaExhausted)
	}
	if kind == "chat" && !item.AllowChat {
		return item, fmt.Errorf("%w: 当前密钥不支持对话", ErrUserKeyCapabilityDenied)
	}
	if kind == "image" && !item.AllowImage {
		return item, fmt.Errorf("%w: 当前密钥不支持画图", ErrUserKeyCapabilityDenied)
	}
	limit := item.ChatLimit
	used := item.ChatUsed
	label := "对话"
	if kind == "image" {
		limit = item.ImageLimit
		used = item.ImageUsed
		label = "画图"
	}
	reserved, reserveErr := s.reservedUserKeyUnits(item.ID, kind)
	if reserveErr != nil {
		return item, reserveErr
	}
	if limit > 0 && used+reserved >= limit {
		return item, fmt.Errorf("%w: %s额度已用完", ErrUserKeyQuotaExhausted, label)
	}
	return item, nil
}

func (s *Store) reservedUserKeyUnits(id, kind string) (int64, error) {
	var value sql.NullInt64
	err := s.db.QueryRow(`SELECT COALESCE(SUM(units-settled_units),0) FROM quota_reservations WHERE user_key_id=? AND kind=? AND state='reserved'`, id, kind).Scan(&value)
	if err != nil {
		return 0, err
	}
	if !value.Valid || value.Int64 < 0 {
		return 0, nil
	}
	return value.Int64, nil
}

type userKeyReservationTotals struct {
	reserved    int64
	needsReview int64
}

// loadUserKeyReservationTotals 汇总仍占用额度的预留，包括服务重启后待核查的预留。
func (s *Store) loadUserKeyReservationTotals() (map[string]map[string]userKeyReservationTotals, error) {
	rows, err := s.db.Query(`SELECT user_key_id,kind,COALESCE(SUM(units-settled_units),0),COALESCE(SUM(CASE WHEN recovery_state='needs_review' THEN units-settled_units ELSE 0 END),0) FROM quota_reservations WHERE state='reserved' GROUP BY user_key_id,kind`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	totals := make(map[string]map[string]userKeyReservationTotals)
	for rows.Next() {
		var id, kind string
		var value userKeyReservationTotals
		if err := rows.Scan(&id, &kind, &value.reserved, &value.needsReview); err != nil {
			return nil, err
		}
		if totals[id] == nil {
			totals[id] = make(map[string]userKeyReservationTotals, 2)
		}
		totals[id][kind] = value
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return totals, nil
}

func applyUserKeyReservationTotals(item *ManagedUserKey, totals map[string]userKeyReservationTotals) {
	chat := totals["chat"]
	image := totals["image"]
	item.ChatReserved, item.ChatNeedsReview = chat.reserved, chat.needsReview
	item.ImageReserved, item.ImageNeedsReview = image.reserved, image.needsReview
	item.ChatAvailable, item.ImageAvailable = -1, -1
	if item.ChatLimit > 0 {
		item.ChatAvailable = max(int64(0), item.ChatLimit-item.ChatUsed-item.ChatReserved)
	}
	if item.ImageLimit > 0 {
		item.ImageAvailable = max(int64(0), item.ImageLimit-item.ImageUsed-item.ImageReserved)
	}
}

func (s *Store) ReserveUserKeyQuota(id, kind string, units int64) (*QuotaReservation, error) {
	if id == "" || (kind != "chat" && kind != "image") || units <= 0 {
		return nil, errors.New("额度预留参数无效")
	}
	bytes := make([]byte, 12)
	if _, err := rand.Read(bytes); err != nil {
		return nil, err
	}
	reservation := &QuotaReservation{ID: "qr_" + hex.EncodeToString(bytes), UserID: id, Kind: kind, Units: units}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	limitColumn, usedColumn := kind+"_limit", kind+"_used"
	label := map[string]string{"chat": "对话", "image": "画图"}[kind]
	policyEpoch := ""
	if kind == "image" || kind == "chat" {
		s.userKeyPolicyMu.Lock()
		state := s.userKeyCooldownState(id)
		policyEpoch = textValue(state["policy_epoch"])
		if policyEpoch == "" {
			policyEpoch = newPolicyEpoch()
			state["policy_epoch"] = policyEpoch
			if err := s.saveUserKeyCooldownState(id, state); err != nil {
				s.userKeyPolicyMu.Unlock()
				return nil, err
			}
		}
		s.userKeyPolicyMu.Unlock()
	}
	for {
		result, err := s.db.Exec(`INSERT INTO quota_reservations(id,user_key_id,kind,units,created_at,updated_at,policy_epoch)
SELECT ?,id,?,?,?, ?,? FROM user_keys
WHERE id=? AND enabled=1 AND (`+limitColumn+`=0 OR `+usedColumn+`+
COALESCE((SELECT SUM(units-settled_units) FROM quota_reservations WHERE user_key_id=? AND kind=? AND state='reserved'),0)+?<=`+limitColumn+`)`,
			reservation.ID, kind, units, now, now, policyEpoch, id, id, kind, units)
		if err != nil {
			return nil, err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if inserted == 1 {
			return reservation, nil
		}

		var enabled bool
		var limit, used int64
		if err := s.db.QueryRow(`SELECT enabled,`+limitColumn+`,`+usedColumn+` FROM user_keys WHERE id=?`, id).Scan(&enabled, &limit, &used); err != nil {
			return nil, err
		}
		if !enabled {
			return nil, errors.New("用户密钥已禁用")
		}
		reserved, err := s.reservedUserKeyUnits(id, kind)
		if err != nil {
			return nil, err
		}
		if limit > 0 && used+reserved+units > limit {
			return nil, fmt.Errorf("%w: %s额度不足", ErrUserKeyQuotaExhausted, label)
		}
		// 若余额在失败检查后释放，重新执行单语句原子预留，避免把已恢复的余额误判为不足。
	}
}

func (s *Store) SettleUserKeyQuota(reservationID string, actualUnits int64) error {
	reservationID = strings.TrimSpace(reservationID)
	if reservationID == "" {
		return nil
	}
	if actualUnits < 0 {
		actualUnits = 0
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 先通过写语句取得 SQLite 写锁，再读取预留，避免与新预留并发时读快照升级失败。
	if _, err := tx.Exec(`UPDATE user_keys SET chat_used=chat_used WHERE id=(SELECT user_key_id FROM quota_reservations WHERE id=?)`, reservationID); err != nil {
		return err
	}
	var id, kind, state string
	var units, settled int64
	if err := tx.QueryRow(`SELECT user_key_id,kind,state,units,settled_units FROM quota_reservations WHERE id=?`, reservationID).Scan(&id, &kind, &state, &units, &settled); err != nil {
		return err
	}
	if state != "reserved" {
		return nil
	}
	if actualUnits > units {
		actualUnits = units
	}
	column := kind + "_used"
	if _, err := tx.Exec(`UPDATE user_keys SET `+column+`=`+column+`+? WHERE id=?`, actualUnits, id); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.Exec(`UPDATE quota_reservations SET settled_units=?,state='committed',recovery_state='',updated_at=? WHERE id=? AND state='reserved'`, actualUnits, now, reservationID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ReleaseUserKeyQuota(reservationID string) error {
	reservationID = strings.TrimSpace(reservationID)
	if reservationID == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE quota_reservations SET state='released',recovery_state='',updated_at=? WHERE id=? AND state='reserved'`, time.Now().UTC().Format(time.RFC3339Nano), reservationID)
	return err
}

func (s *Store) MarkUserKeyQuotaDelivered(reservationID string, actualUnits int64) error {
	reservationID = strings.TrimSpace(reservationID)
	if reservationID == "" {
		return nil
	}
	if actualUnits < 0 {
		actualUnits = 0
	}
	_, err := s.db.Exec(`UPDATE quota_reservations SET recovery_state=?,updated_at=? WHERE id=? AND state='reserved'`,
		"delivered:"+strconv.FormatInt(actualUnits, 10), time.Now().UTC().Format(time.RFC3339Nano), reservationID)
	return err
}

// RecoverQuotaReservations 清理进程退出后未完成的额度预留。
// 已标记为成功交付的请求结算，其余预留（包括尚未取回的图片结果）全部释放。
func (s *Store) RecoverQuotaReservations() error {
	rows, err := s.db.Query(`SELECT id,recovery_state FROM quota_reservations WHERE state='reserved' AND recovery_state LIKE 'delivered:%'`)
	if err != nil {
		return err
	}
	type deliveredQuota struct {
		id    string
		units int64
	}
	delivered := []deliveredQuota{}
	for rows.Next() {
		var id, recoveryState string
		if err := rows.Scan(&id, &recoveryState); err != nil {
			rows.Close()
			return err
		}
		units, parseErr := strconv.ParseInt(strings.TrimPrefix(recoveryState, "delivered:"), 10, 64)
		if parseErr != nil || units < 0 {
			continue
		}
		delivered = append(delivered, deliveredQuota{id: id, units: units})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range delivered {
		if err := s.SettleUserKeyQuota(item.id, item.units); err != nil {
			return err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.Exec(`UPDATE image_tasks SET updated_at=?,data=json_set(data,
'$.status',CASE WHEN COALESCE(json_array_length(json_extract(CASE WHEN json_valid(data)=1 THEN data ELSE '{}' END,'$.results')),0)>0 THEN 'partial_success' ELSE 'failed' END,
'$.error_code','service_restarted','$.public_error','服务重启，上次图片任务已中断','$.pending_count',0,'$.can_resume_poll',json('false'),'$.updated_at',?)
WHERE json_extract(CASE WHEN json_valid(data)=1 THEN data ELSE '{}' END,'$.status') IN ('queued','running')`, now, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE quota_reservations SET state='released',recovery_state='',updated_at=? WHERE state='reserved'`, now); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) ConsumeUserKey(id, kind string, units int64) error {
	if units <= 0 {
		return nil
	}
	column := "chat_used"
	if kind == "image" {
		column = "image_used"
	}
	result, err := s.db.Exec(`UPDATE user_keys SET `+column+`=`+column+`+? WHERE id=?`, units, id)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return fmt.Errorf("用户密钥不存在")
	}
	return nil
}

func (s *Store) APIModels() []string {
	chat, image, _, _, _, _, _ := s.modelCatalogState()
	return normalizeModelList(append(append([]string{}, chat...), image...))
}

// APIModelCatalog 返回公开 API 当前启用的对话和图片模型目录。
func (s *Store) APIModelCatalog() (chat, image []string, defaultChat, defaultImage string, err error) {
	chat, image, _, _, _, _, err = s.modelCatalogState()
	if err != nil {
		return nil, nil, "", "", err
	}
	defaultChat = defaultAPIChatModel(chat)
	defaultImage = defaultAPIImageModel(image)
	return chat, image, defaultChat, defaultImage, nil
}

func (s *Store) DataDirectory() string { return s.dataDirectory }
