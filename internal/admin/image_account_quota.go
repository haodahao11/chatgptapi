package admin

import (
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"
)

type imageAccountQuotaBudget struct {
	updatedAt time.Time
	remaining int64
	known     bool
	blocked   bool
}

// ImageAccountQuotaReservation 只在进程内占用额度，避免每个请求在发往上游前额外写数据库。
// 结果成功后再与账号成功计数合并为一次数据库更新。
type ImageAccountQuotaReservation struct {
	store     *Store
	accountID string
	units     int64
	known     bool
	held      bool
	mu        sync.Mutex
	settling  bool
	settled   bool
	released  bool
	once      sync.Once
}

// claimSettlement 保证同一个账号额度预留只能完成一次数据库结算。
func (r *ImageAccountQuotaReservation) claimSettlement() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settling || r.settled || r.released {
		return false
	}
	r.settling = true
	return true
}

func (s *Store) TryReserveImageAccountQuota(account UpstreamAccount, units int64) (*ImageAccountQuotaReservation, bool) {
	reservation, reserved, ok := s.TryReserveImageAccountQuotaUpTo(account, units)
	if !ok {
		return nil, false
	}
	if reserved != units {
		reservation.Release()
		return nil, false
	}
	return reservation, true
}

// TryReserveImageAccountQuotaUpTo 按账号当前可用额度预占，允许多图任务部分占用旧账号剩余额度。
// 返回的 reserved 是实际占用数量，调用方必须按该数量重建后续任务分配。
func (s *Store) TryReserveImageAccountQuotaUpTo(account UpstreamAccount, units int64) (*ImageAccountQuotaReservation, int64, bool) {
	accountID := strings.TrimSpace(account.ManagementID)
	if accountID == "" || units <= 0 {
		return nil, 0, false
	}
	quota := max(int64(0), int64(accountInt(account.Data, "quota", 0)))
	_, hasQuotaUnknown := account.Data["image_quota_unknown"]
	known := !accountBool(account.Data, "image_quota_unknown", true)
	// 兼容早期账号记录：已有正额度但没有 unknown 字段时，额度本身就是已确认值。
	if !hasQuotaUnknown && quota > 0 {
		known = true
	}
	if !known && quota == 0 && accountText(account.Data, "last_quota_estimated_empty_at") != "" {
		known = true
	}
	updatedAt, _ := time.Parse(time.RFC3339Nano, account.UpdatedAt)

	s.imageAccountQuotaMu.Lock()
	defer s.imageAccountQuotaMu.Unlock()
	if s.imageAccountQuotaHeld == nil {
		s.imageAccountQuotaHeld = make(map[string]int64)
	}
	if s.imageAccountQuotaBudget == nil {
		s.imageAccountQuotaBudget = make(map[string]imageAccountQuotaBudget)
	}
	if _, deleted := s.imageAccountQuotaDeleted[accountID]; deleted {
		return nil, 0, false
	}
	budget, exists := s.imageAccountQuotaBudget[accountID]
	if !exists || updatedAt.After(budget.updatedAt) {
		budget = imageAccountQuotaBudget{updatedAt: updatedAt, remaining: quota, known: known}
	}
	if budget.blocked {
		return nil, 0, false
	}
	held := s.imageAccountQuotaHeld[accountID]
	reservedUnits := units
	if budget.known {
		available := budget.remaining - held
		if available <= 0 {
			return nil, 0, false
		}
		if reservedUnits > available {
			reservedUnits = available
		}
	}
	s.imageAccountQuotaBudget[accountID] = budget
	s.imageAccountQuotaHeld[accountID] = held + reservedUnits
	return &ImageAccountQuotaReservation{store: s, accountID: accountID, units: reservedUnits, known: budget.known, held: true}, reservedUnits, true
}

// Release 释放未结算的额度占用，幂等。
func (r *ImageAccountQuotaReservation) Release() {
	if r == nil || r.store == nil || !r.held {
		return
	}
	r.mu.Lock()
	if r.released || r.settling || r.settled {
		r.mu.Unlock()
		return
	}
	r.released = true
	r.mu.Unlock()
	r.once.Do(r.releaseHeldQuota)
}

func (r *ImageAccountQuotaReservation) releaseHeldQuota() {
	if r == nil || r.store == nil || !r.held {
		return
	}
	r.store.imageAccountQuotaMu.Lock()
	defer r.store.imageAccountQuotaMu.Unlock()
	if remaining := r.store.imageAccountQuotaHeld[r.accountID] - r.units; remaining > 0 {
		r.store.imageAccountQuotaHeld[r.accountID] = remaining
	} else {
		delete(r.store.imageAccountQuotaHeld, r.accountID)
		r.store.cleanupDeletedImageAccountQuotaLocked(r.accountID)
	}
}

// completeWithoutQuota 结束失败调用的额度预留，不扣额度并且只释放一次占用。
func (r *ImageAccountQuotaReservation) completeWithoutQuota() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.released || r.settled {
		r.mu.Unlock()
		return
	}
	r.settling = false
	r.settled = true
	r.released = true
	r.mu.Unlock()
	r.once.Do(r.releaseHeldQuota)
}

// RecordImageAccountResultWithQuota 在一条数据库更新中记录结果、累计计数并结算已返回图片的额度。
func (s *Store) RecordImageAccountResultWithQuota(accountID string, success bool, statusCode int, detail string, quotaUnits int64, reservation *ImageAccountQuotaReservation, failureCode ...string) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		if reservation != nil {
			reservation.Release()
		}
		return nil
	}
	if reservation != nil && !reservation.claimSettlement() {
		return nil
	}
	if !success {
		err := s.recordImageAccountFailure(accountID, statusCode, detail, failureCode...)
		if reservation != nil {
			reservation.completeWithoutQuota()
		}
		return err
	}
	if quotaUnits < 0 {
		quotaUnits = 0
	}
	if reservation != nil && quotaUnits > reservation.units {
		quotaUnits = reservation.units
	}
	quotaKnown := 0
	if reservation != nil && reservation.known {
		quotaKnown = 1
	}
	now := time.Now()
	stamp := now.UTC().Format(time.RFC3339Nano)
const statement = `UPDATE upstream_accounts
SET data=json_patch(json_set(
  data,
  '$.last_used_at', ?,
  '$.success', CAST(COALESCE(json_extract(data,'$.success'),0) AS INTEGER)+1,
  '$.last_error', '',
  '$.quota', CASE
    WHEN ? > 0 AND (? = 1 OR COALESCE(CAST(json_extract(data,'$.image_quota_unknown') AS INTEGER),
      CASE WHEN CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER) > 0 THEN 0 ELSE 1 END)=0)
    THEN MAX(0,CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER)-?)
    ELSE CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER)
  END,
  '$.image_quota_unknown', CASE
    WHEN ? > 0 AND ? = 1 THEN 0
    WHEN COALESCE(CAST(json_extract(data,'$.image_quota_unknown') AS INTEGER),
      CASE WHEN CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER) > 0 THEN 0 ELSE 1 END)=0 THEN 0
    ELSE 1
  END
), CASE
  WHEN ? > 0 AND ? = 1
    AND CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER) <= ?
    AND COALESCE(json_extract(data,'$.status'),'正常') NOT IN ('禁用','异常')
  THEN json_object(
    'status','限流',
    'cooldown_reason','image_quota_exhausted',
    'status_reason_code','image_quota_exhausted',
    'status_reason','图片额度已用完，等待恢复时间后同步',
    'last_remote_check_event','image_quota_local_exhausted',
    'image_quota_sync_required',json('true')
  )
  ELSE '{}'
END), updated_at=?
WHERE management_id=?
RETURNING CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER),
          COALESCE(CAST(json_extract(data,'$.image_quota_unknown') AS INTEGER),1), updated_at,
          CASE WHEN ? > 0
            AND COALESCE(CAST(json_extract(data,'$.image_quota_unknown') AS INTEGER),
              CASE WHEN CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER) > 0 THEN 0 ELSE 1 END)=0
            AND CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER) <= 0
          THEN 1 ELSE 0 END`
	var remaining int64
	var unknown int
	var updatedAtText string
	var exhausted int
	err := s.db.QueryRow(statement,
		now.Unix(), quotaUnits, quotaKnown, quotaUnits, quotaUnits, quotaKnown,
		quotaUnits, quotaKnown, quotaUnits, stamp, accountID, quotaUnits,
	).Scan(&remaining, &unknown, &updatedAtText, &exhausted)
	if err == nil {
		updatedAt, _ := time.Parse(time.RFC3339Nano, updatedAtText)
		s.finishImageAccountQuotaReservation(accountID, reservation, true, remaining, unknown == 0, updatedAt, exhausted == 1)
		return nil
	}
	if reservation != nil {
		s.finishImageAccountQuotaReservation(accountID, reservation, false, 0, false, time.Time{}, true)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) finishImageAccountQuotaReservation(accountID string, reservation *ImageAccountQuotaReservation, persisted bool, remaining int64, known bool, updatedAt time.Time, blocked bool) {
	if reservation != nil && (reservation.store != s || !reservation.held) {
		return
	}
	if reservation != nil {
		reservation.mu.Lock()
		if reservation.released || reservation.settled {
			reservation.mu.Unlock()
			return
		}
		reservation.settling = false
		reservation.settled = true
		reservation.mu.Unlock()
	}
	finish := func() {
		s.imageAccountQuotaMu.Lock()
		defer s.imageAccountQuotaMu.Unlock()
		if reservation != nil {
			if held := s.imageAccountQuotaHeld[reservation.accountID] - reservation.units; held > 0 {
				s.imageAccountQuotaHeld[reservation.accountID] = held
			} else {
				delete(s.imageAccountQuotaHeld, reservation.accountID)
			}
			accountID = reservation.accountID
		}
		if deleted, finalized := s.imageAccountQuotaDeleted[accountID]; finalized && deleted && s.imageAccountQuotaHeld[accountID] == 0 {
			delete(s.imageAccountQuotaBudget, accountID)
			delete(s.imageAccountQuotaDeleted, accountID)
			return
		}
		budget := s.imageAccountQuotaBudget[accountID]
		if persisted {
			if budget.updatedAt.IsZero() || updatedAt.After(budget.updatedAt) {
				budget.updatedAt = updatedAt
				budget.remaining = max(int64(0), remaining)
				budget.known = known
				budget.blocked = blocked
			} else if updatedAt.Equal(budget.updatedAt) && budget.known && known {
				budget.remaining = min(budget.remaining, max(int64(0), remaining))
				budget.blocked = budget.blocked || blocked
			}
		} else {
			budget.blocked = true
		}
		s.imageAccountQuotaBudget[accountID] = budget
	}
	if reservation == nil {
		if persisted {
			finish()
		}
		return
	}
	reservation.once.Do(finish)
}

// markImageAccountQuotaDeletedLocked 延迟清除仍被请求占用的额度预算。
// 调用方必须持有 imageAccountQuotaMu。
func (s *Store) markImageAccountQuotaDeletedLocked(accountID string) {
	if s.imageAccountQuotaHeld[accountID] > 0 {
		if s.imageAccountQuotaDeleted == nil {
			s.imageAccountQuotaDeleted = make(map[string]bool)
		}
		s.imageAccountQuotaDeleted[accountID] = true
		return
	}
	delete(s.imageAccountQuotaBudget, accountID)
	delete(s.imageAccountQuotaDeleted, accountID)
}

// cleanupDeletedImageAccountQuotaLocked 在最后一个额度预留结束后回收已删除账号的预算。
// 调用方必须持有 imageAccountQuotaMu。
func (s *Store) cleanupDeletedImageAccountQuotaLocked(accountID string) {
	if s.imageAccountQuotaHeld[accountID] != 0 {
		return
	}
	deleted, exists := s.imageAccountQuotaDeleted[accountID]
	if !exists || !deleted {
		return
	}
	delete(s.imageAccountQuotaBudget, accountID)
	delete(s.imageAccountQuotaDeleted, accountID)
}

func (s *Store) clearDeletedImageAccountQuotaMarker(accountID string) {
	s.imageAccountQuotaMu.Lock()
	delete(s.imageAccountQuotaDeleted, accountID)
	s.imageAccountQuotaMu.Unlock()
}
