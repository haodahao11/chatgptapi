package admin

import (
	"fmt"
	"time"
)

// RegisterActiveCall 登记一个正在处理中的请求，供 /api/monitor/realtime 展示。
func (s *Store) RegisterActiveCall(endpoint, model, accountEmail, keyName, role string) string {
	id := fmt.Sprintf("live_%d", time.Now().UnixNano())
	now := beijingTimestamp(time.Now())
	entry := map[string]any{
		"id": id, "call_id": id, "started_at": now, "updated_at": now,
		"endpoint": endpoint, "model": model, "account_email": accountEmail,
		"key_name": keyName, "role": role, "status": "running", "outcome": "running",
		"stage": "handler_started", "stage_label": "入口执行", "stage_started_at": now,
	}
	s.activeCallsMu.Lock()
	if s.activeCalls == nil {
		s.activeCalls = map[string]map[string]any{}
	}
	if s.activeCallEvents == nil {
		s.activeCallEvents = map[string][]map[string]any{}
	}
	s.activeCalls[id] = entry
	s.activeCallEvents[id] = []map[string]any{{"time": now, "call_id": id, "event": "handler_started", "label": "入口执行", "detail_text": "请求开始处理", "model": model, "timing_text": "", "account_email": accountEmail, "status": "running"}}
	s.activeCallsMu.Unlock()
	return id
}

// UpdateActiveCallStage 写入有限的阶段事件，避免实时监控依赖完成后的 Call Record。
func (s *Store) UpdateActiveCallStage(id, stage, label, detail string) {
	if id == "" || stage == "" {
		return
	}
	s.activeCallsMu.Lock()
	defer s.activeCallsMu.Unlock()
	entry, ok := s.activeCalls[id]
	if !ok {
		return
	}
	now := beijingTimestamp(time.Now())
	entry["stage"] = stage
	entry["stage_label"] = label
	entry["updated_at"] = now
	events := s.activeCallEvents[id]
	if len(events) == 0 || textValue(events[len(events)-1]["event"]) != stage {
		events = append(events, map[string]any{"time": now, "call_id": id, "event": stage, "label": label, "detail_text": detail, "model": entry["model"], "timing_text": "", "account_email": entry["account_email"], "status": "running"})
		if len(events) > 32 {
			events = events[len(events)-32:]
		}
		s.activeCallEvents[id] = events
	}
}

// UpdateActiveCall 更新活跃请求的账号等信息。
func (s *Store) UpdateActiveCall(id, accountEmail string) {
	if id == "" {
		return
	}
	s.activeCallsMu.Lock()
	if entry, ok := s.activeCalls[id]; ok {
		if accountEmail != "" {
			entry["account_email"] = accountEmail
		}
		entry["updated_at"] = beijingTimestamp(time.Now())
	}
	s.activeCallsMu.Unlock()
}

// UnregisterActiveCall 移除已结束的活跃请求。
func (s *Store) UnregisterActiveCall(id string) {
	s.activeCallsMu.Lock()
	delete(s.activeCalls, id)
	delete(s.activeCallEvents, id)
	s.activeCallsMu.Unlock()
}

// ListActiveCalls 返回当前所有活跃请求快照。
func (s *Store) ListActiveCalls() []map[string]any {
	s.activeCallsMu.Lock()
	defer s.activeCallsMu.Unlock()
	result := make([]map[string]any, 0, len(s.activeCalls))
	for _, entry := range s.activeCalls {
		copied := make(map[string]any, len(entry))
		for key, value := range entry {
			copied[key] = value
		}
		if events := s.activeCallEvents[textValue(entry["id"])]; len(events) > 0 {
			copiedEvents := make([]map[string]any, len(events))
			for index, event := range events {
				copiedEvents[index] = cloneMap(event)
			}
			copied["events"] = copiedEvents
		}
		result = append(result, copied)
	}
	return result
}
