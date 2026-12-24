package admin

import "net/http"

// identity 返回当前请求对应的管理员或 User Key 标识；空字符串表示未认证。
func (h *Handler) identity(r *http.Request) string {
	if h.authorized(r) {
		return "admin"
	}
	item, err := h.store.AuthenticateUserKey(bearerKey(r))
	if err != nil {
		return ""
	}
	return item.ID
}
