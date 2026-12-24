package modelapi

import "strings"

// registerActive 登记活跃请求，返回阶段更新函数。无参数调用表示请求结束并注销。
func (h *Handler) registerActive(endpoint, model string, identity requestIdentity) func(...string) {
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return func(...string) {}
	}
	role, keyName := "admin", "管理员"
	if !identity.Admin {
		role = "user"
		keyName = identity.Key.Name
	}
	id := store.RegisterActiveCall(endpoint, model, "", keyName, role)
	return func(stage ...string) {
		if len(stage) >= 1 {
			label := ""
			detail := ""
			if len(stage) >= 2 {
				label = stage[1]
			}
			if len(stage) >= 3 {
				detail = stage[2]
			}
			store.UpdateActiveCallStage(id, stage[0], label, detail)
			// 第四个参数仅记录脱敏后的账号标识，避免实时监控长期显示空账号。
			if len(stage) >= 4 && strings.TrimSpace(stage[3]) != "" {
				store.UpdateActiveCall(id, stage[3])
			}
			return
		}
		store.UnregisterActiveCall(id)
	}
}
