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
	known    bool
	unlimited bool
	blocked  bool
}

// ImageAccountQuotaReservation 只在进程内占用额度，避免每个请求在发往上游前额外写数据库。
// 结果成功后再与账号成功计数合并为一次数据库更新。
type ImageAccountQuotaReservation struct {
	store     *Store
	accountID string
	units     int64
	known     bool
	held      bool
	once      sync.Once
}

func (s *Store) TryReserveImageAccountQuota(account UpstreamAccount, units int64) (*ImageAccountQuotaReservation, bool) {
	accountID := strings.TrimSpace(account.ManagementID)
	if accountID == "" || units <= 0 {
		return nil, false
	}
	known := !accountBool(account.Data, "image_quota_unknown", true)
	quota := max(int64(0), int64(accountInt(account.Data, "quota", 0)))
	if !known && quota == 0 && accountText(account.Data, "last_quota_estimated_empty_at") != "" {
		known = true
	}
	plan := strings.ToLower(normalizeAccountType(accountText(account.Data, "type")))
	unlimited := !known && (plan == "pro" || plan == "prolite")
	updatedAt, _ := time.Parse(time.RFC3339Nano, account.UpdatedAt)

	s.imageAccountQuotaMu.Lock()
	defer s.imageAccountQuotaMu.Unlock()
	if s.imageAccountQuotaHeld == nil {
		s.imageAccountQuotaHeld = make(map[string]int64)
	}
	if s.imageAccountQuotaBudget == nil {
		s.imageAccountQuotaBudget = make(map[string]imageAccountQuotaBudget)
	}
	budget, exists := s.imageAccountQuotaBudget[accountID]
	if !exists || updatedAt.After(budget.updatedAt) {
		budget = imageAccountQuotaBudget{updatedAt: updatedAt, remaining: quota, known: known, unlimited: unlimited}
	}
	if budget.blocked {
		return nil, false
	}
	held := s.imageAccountQuotaHeld[accountID]
	if budget.known && budget.remaining-held < units {
		return nil, false
	}
	if !budget.known && !budget.unlimited && held > 0 {
		return nil, false
	}
	s.imageAccountQuotaBudget[accountID] = budget
	s.imageAccountQuotaHeld[accountID] = held + units
	return &ImageAccountQuotaReservation{store: s, accountID: accountID, units: units, known: budget.known, held: true}, true
}

// Release 释放未结算的额度占用，幂等。
func (r *ImageAccountQuotaReservation) Release() {
	if r == nil || r.store == nil || !r.held {
		return
	}
	r.once.Do(func() {
		r.store.imageAccountQuotaMu.Lock()
		defer r.store.imageAccountQuotaMu.Unlock()
		if remaining := r.store.imageAccountQuotaHeld[r.accountID] - r.units; remaining > 0 {
			r.store.imageAccountQuotaHeld[r.accountID] = remaining
		} else {
			delete(r.store.imageAccountQuotaHeld, r.accountID)
		}
	})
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
	if !success {
		defer func() {
			if reservation != nil {
				reservation.Release()
			}
		}()
		return s.recordImageAccountFailure(accountID, statusCode, detail, failureCode...)
	}
	if quotaUnits < 0 {
		quotaUnits = 0
	}
	if reservation != nil && quotaUnits > reservation.units {
		quotaUnits = reservation.units
	}
	now := time.Now()
	stamp := now.UTC().Format(time.RFC3339Nano)
	const statement = `UPDATE upstream_accounts
SET data=json_set(
  data,
  '$.last_used_at', ?,
  '$.success', CAST(COALESCE(json_extract(data,'$.success'),0) AS INTEGER)+1,
  '$.last_error', '',
  '$.status', CASE
    WHEN COALESCE(json_extract(data,'$.status'),'')='限流'
      AND NOT (COALESCE(json_extract(data,'$.last_remote_check_event'),'')='image_rate_limited'
        AND json_extract(data,'$.restore_at') IS NOT NULL) THEN '正常'
    ELSE json_extract(data,'$.status')
  END,
  '$.status_reason_code', CASE
    WHEN COALESCE(json_extract(data,'$.status'),'')='限流'
      AND NOT (COALESCE(json_extract(data,'$.last_remote_check_event'),'')='image_rate_limited'
        AND json_extract(data,'$.restore_at') IS NOT NULL) THEN ''
    ELSE json_extract(data,'$.status_reason_code')
  END,
  '$.status_reason', CASE
    WHEN COALESCE(json_extract(data,'$.status'),'')='限流'
      AND NOT (COALESCE(json_extract(data,'$.last_remote_check_event'),'')='image_rate_limited'
        AND json_extract(data,'$.restore_at') IS NOT NULL) THEN ''
    ELSE json_extract(data,'$.status_reason')
  END,
  '$.cooldown_until', CASE
    WHEN COALESCE(json_extract(data,'$.status'),'')='限流'
      AND NOT (COALESCE(json_extract(data,'$.last_remote_check_event'),'')='image_rate_limited'
        AND json_extract(data,'$.restore_at') IS NOT NULL) THEN NULL
    ELSE json_extract(data,'$.cooldown_until')
  END,
  '$.restore_at', CASE
    WHEN COALESCE(json_extract(data,'$.status'),'')='限流'
      AND NOT (COALESCE(json_extract(data,'$.last_remote_check_event'),'')='image_rate_limited'
        AND json_extract(data,'$.restore_at') IS NOT NULL) THEN NULL
    ELSE json_extract(data,'$.restore_at')
  END,
  '$.quota', CASE
    WHEN ? > 0 AND COALESCE(CAST(json_extract(data,'$.image_quota_unknown') AS INTEGER),1)=0
    THEN MAX(0,CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER)-?)
    ELSE CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER)
  END,
  '$.image_quota_unknown', CASE
    WHEN COALESCE(json_extract(data,'$.status'),'')='限流'
      AND NOT (COALESCE(json_extract(data,'$.last_remote_check_event'),'')='image_rate_limited'
        AND json_extract(data,'$.restore_at') IS NOT NULL) THEN 1
    ELSE COALESCE(CAST(json_extract(data,'$.image_quota_unknown') AS INTEGER),1)
  END
), updated_at=?
WHERE management_id=?
RETURNING CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER),
          COALESCE(CAST(json_extract(data,'$.image_quota_unknown') AS INTEGER),1), updated_at,
          CASE WHEN ? > 0
            AND COALESCE(CAST(json_extract(data,'$.image_quota_unknown') AS INTEGER),1)=0
            AND CAST(COALESCE(json_extract(data,'$.quota'),0) AS INTEGER) <= 0
          THEN 1 ELSE 0 END`
	var remaining int64
	var unknown int
	var updatedAtText string
	var exhausted int
	err := s.db.QueryRow(statement,
		now.Unix(), quotaUnits, quotaUnits, stamp, accountID, quotaUnits,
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
