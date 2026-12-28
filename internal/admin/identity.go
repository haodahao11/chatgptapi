package admin

import (
	"database/sql"
	"errors"
	"net/http"
)

// identity 返回当前请求对应的管理员或 User Key 标识；空字符串表示未认证。
func (h *Handler) identity(r *http.Request) string {
	if h.authorized(r) {
		return "admin"
	}
	if allowed, _ := h.store.AuthAttemptAllowed(r.RemoteAddr); !allowed {
		return ""
	}
	item, err := h.store.AuthenticateUserKey(bearerKey(r))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.store.RecordAuthFailure(r.RemoteAddr)
		}
		return ""
	}
	h.store.ClearAuthFailures(r.RemoteAddr)
	return item.ID
}
