package admin

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func bearerKey(r *http.Request) string {
	value := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(value) < 7 || !strings.EqualFold(value[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(value[7:])
}

// AuthenticateUserKey 仅输出身份和配额，不为使用者暴露持久化的原始密钥。
func (s *Store) AuthenticateUserKey(key string) (ManagedUserKey, error) {
	if key == "" {
		return ManagedUserKey{}, sql.ErrNoRows
	}
	hash := sha256.Sum256([]byte(key))
	var item ManagedUserKey
	var enabled, chat, image bool
	if err := s.db.QueryRow(`SELECT id,name,enabled,allow_chat,allow_image,chat_limit,image_limit,chat_used,image_used,concurrency_limit,created_at,first_used_at FROM user_keys WHERE key_hash=?`, hex.EncodeToString(hash[:])).Scan(&item.ID, &item.Name, &enabled, &chat, &image, &item.ChatLimit, &item.ImageLimit, &item.ChatUsed, &item.ImageUsed, &item.ConcurrencyLimit, &item.CreatedAt, &item.FirstUsedAt); err != nil {
		return item, err
	}
	item.Role = "user"
	item.Enabled = enabled
	item.AllowChat = chat
	item.AllowImage = image
	item.Status = "normal"
	if !enabled {
		return ManagedUserKey{}, sql.ErrNoRows
	}
	if item.ChatLimit > 0 && item.ChatUsed >= item.ChatLimit && item.ImageLimit > 0 && item.ImageUsed >= item.ImageLimit {
		item.Status = "invalid"
	}
	if item.FirstUsedAt == nil {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := s.db.Exec(`UPDATE user_keys SET first_used_at=? WHERE id=? AND first_used_at IS NULL`, now, item.ID); err != nil {
			return ManagedUserKey{}, err
		}
		item.FirstUsedAt = &now
	}
	return item, nil
}

func (h *Handler) serveIdentity(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/auth/login" && r.Method != http.MethodPost || r.URL.Path == "/auth/status" && r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if allowed, retryAfter := h.store.AuthAttemptAllowed(r.RemoteAddr); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(AuthRetryAfterSeconds(retryAfter)))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "认证尝试过于频繁，请稍后再试"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if h.authorized(r) {
		h.store.ClearAuthFailures(r.RemoteAddr)
		writeJSON(w, http.StatusOK, map[string]any{"schema_version": 1, "authenticated": true, "version": appVersion, "subject": map[string]string{"id": "admin", "name": "管理员", "role": "admin"}, "capabilities": map[string]bool{"admin_console": true, "studio": true}, "quota": nil, "home_route": "/"})
		return
	}
	item, err := h.store.AuthenticateUserKey(bearerKey(r))
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			writeStoreError(w, err)
			return
		}
		h.store.RecordAuthFailure(r.RemoteAddr)
		if r.URL.Path == "/auth/login" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "密钥无效或已失效，请重新登录"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"schema_version": 1, "authenticated": false, "version": appVersion, "subject": nil, "capabilities": map[string]bool{"admin_console": false, "studio": false}, "quota": nil, "home_route": "/login"})
		return
	}
	h.store.ClearAuthFailures(r.RemoteAddr)
	reservationTotals, err := h.store.loadUserKeyReservationTotals()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	applyUserKeyReservationTotals(&item, reservationTotals[item.ID])
	writeJSON(w, http.StatusOK, map[string]any{"schema_version": 1, "authenticated": true, "version": appVersion, "subject": map[string]string{"id": item.ID, "name": item.Name, "role": "user"}, "capabilities": map[string]bool{"admin_console": false, "studio": true}, "quota": map[string]any{"allow_chat": item.AllowChat, "allow_image": item.AllowImage, "chat_remaining": item.ChatAvailable, "image_remaining": item.ImageAvailable, "chat_reserved": item.ChatReserved, "image_reserved": item.ImageReserved, "chat_needs_review": item.ChatNeedsReview, "image_needs_review": item.ImageNeedsReview, "concurrency_limit": item.ConcurrencyLimit}, "home_route": "/studio"})
}
