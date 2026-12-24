package modelapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// 清理不依赖后续请求，服务空闲时也释放已过期的响应正文。
func (h *Handler) cleanProtocolCache(ctx context.Context) {
	defer close(h.cacheDone)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			h.cacheMu.Lock()
			h.cache = nil
			h.cacheBytes = 0
			h.cacheMu.Unlock()
			return
		case now := <-ticker.C:
			h.cacheMu.Lock()
			for key, entry := range h.cache {
				if !now.Before(entry.ExpiresAt) {
					h.removeCachedLocked(key)
				}
			}
			h.cacheMu.Unlock()
		}
	}
}

const (
	maxProtocolCacheEntryBytes = 8 << 20
	maxProtocolCacheBytes      = 64 << 20
)

type cacheSettings struct {
	Enabled                bool
	TTLSeconds             int
	MaxEntries             int
	DedupeInflight         bool
	StreamCache            bool
	NormalizeMessages      bool
	DropAdjacentDuplicates bool
	DropAssistantHistory   bool
}

type cacheEntry struct {
	Body        []byte
	ContentType string
	Status      int
	ExpiresAt   time.Time
}

type cacheInflight struct{ done chan struct{} }

func (h *Handler) beginInflightCacheCall(key string, cfg cacheSettings) (bool, <-chan struct{}, func()) {
	if key == "" || !cfg.Enabled || !cfg.DedupeInflight {
		return true, nil, func() {}
	}
	h.inflightCacheMu.Lock()
	if current := h.inflightCacheCalls[key]; current != nil {
		wait := current.done
		h.inflightCacheMu.Unlock()
		return false, wait, func() {}
	}
	call := &cacheInflight{done: make(chan struct{})}
	h.inflightCacheCalls[key] = call
	h.inflightCacheMu.Unlock()
	return true, nil, func() {
		h.inflightCacheMu.Lock()
		if h.inflightCacheCalls[key] == call {
			delete(h.inflightCacheCalls, key)
			close(call.done)
		}
		h.inflightCacheMu.Unlock()
	}
}

func (h *Handler) waitInflightCacheCall(ctx context.Context, wait <-chan struct{}) bool {
	if wait == nil {
		return true
	}
	select {
	case <-wait:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *Handler) cacheConfig() cacheSettings {
	cfg := cacheSettings{Enabled: true, TTLSeconds: 60, MaxEntries: 256, DedupeInflight: true, StreamCache: true, NormalizeMessages: true, DropAdjacentDuplicates: true}
	h.mu.RLock()
	store := h.store
	h.mu.RUnlock()
	if store == nil {
		return cfg
	}
	raw, _ := store.PublicSettings()["chat_completion_cache"].(map[string]any)
	if raw == nil {
		return cfg
	}
	if value, ok := raw["enabled"].(bool); ok {
		cfg.Enabled = value
	}
	if value, ok := raw["ttl_seconds"].(float64); ok {
		cfg.TTLSeconds = int(value)
	}
	if value, ok := raw["max_entries"].(float64); ok {
		cfg.MaxEntries = int(value)
	}
	if value, ok := raw["stream_cache"].(bool); ok {
		cfg.StreamCache = value
	}
	if value, ok := raw["dedupe_inflight"].(bool); ok {
		cfg.DedupeInflight = value
	}
	if value, ok := raw["normalize_messages"].(bool); ok {
		cfg.NormalizeMessages = value
	}
	if value, ok := raw["drop_adjacent_duplicates"].(bool); ok {
		cfg.DropAdjacentDuplicates = value
	}
	if value, ok := raw["drop_assistant_history"].(bool); ok {
		cfg.DropAssistantHistory = value
	}
	if cfg.TTLSeconds < 0 {
		cfg.TTLSeconds = 0
	}
	if cfg.MaxEntries < 1 {
		cfg.MaxEntries = 1
	}
	return cfg
}

func (h *Handler) prepareMessages(messages []any, cfg cacheSettings) []any {
	if !cfg.NormalizeMessages {
		return messages
	}
	result := make([]any, 0, len(messages))
	previous := ""
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if message == nil {
			continue
		}
		role := strings.TrimSpace(fmt.Sprint(message["role"]))
		if cfg.DropAssistantHistory && role == "assistant" {
			continue
		}
		encoded, _ := json.Marshal(message)
		signature := string(encoded)
		if cfg.DropAdjacentDuplicates && signature == previous {
			continue
		}
		result = append(result, message)
		previous = signature
	}
	return result
}

func protocolCacheKey(protocol string, body map[string]any, messages any, stream bool, identity requestIdentity) string {
	keys := []string{"frequency_penalty", "max_completion_tokens", "max_tokens", "metadata", "model", "presence_penalty", "reasoning_effort", "response_format", "seed", "stop", "stream_options", "temperature", "thinking_effort", "tool_choice", "tools", "top_p", "user", "reasoning"}
	payload := map[string]any{"protocol": protocol, "messages": messages, "stream": stream}
	for _, key := range keys {
		if value, ok := body[key]; ok {
			payload[key] = value
		}
	}
	if identity.Admin {
		payload["identity"] = "admin"
	} else {
		payload["identity"] = identity.Key.ID
	}
	encoded, _ := json.Marshal(payload)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func (h *Handler) getCached(key string, cfg cacheSettings) (cacheEntry, bool) {
	if !cfg.Enabled || cfg.TTLSeconds <= 0 || key == "" {
		return cacheEntry{}, false
	}
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	item, ok := h.cache[key]
	if !ok {
		return cacheEntry{}, false
	}
	if time.Now().After(item.ExpiresAt) {
		h.removeCachedLocked(key)
		return cacheEntry{}, false
	}
	return item, true
}

func (h *Handler) storeCached(key string, cfg cacheSettings, body []byte, contentType string, status int) {
	if !cfg.Enabled || cfg.TTLSeconds <= 0 || key == "" || len(body) == 0 || len(body) > maxProtocolCacheEntryBytes {
		return
	}
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	if h.cache == nil {
		h.cache = map[string]cacheEntry{}
	}
	now := time.Now()
	for current, item := range h.cache {
		if now.After(item.ExpiresAt) {
			h.removeCachedLocked(current)
		}
	}
	h.removeCachedLocked(key)
	for len(h.cache) >= cfg.MaxEntries || h.cacheBytes+int64(len(body)) > maxProtocolCacheBytes {
		oldest := ""
		for current, item := range h.cache {
			if oldest == "" || item.ExpiresAt.Before(h.cache[oldest].ExpiresAt) {
				oldest = current
			}
		}
		if oldest == "" {
			break
		}
		h.removeCachedLocked(oldest)
	}
	h.cache[key] = cacheEntry{Body: append([]byte(nil), body...), ContentType: contentType, Status: status, ExpiresAt: now.Add(time.Duration(cfg.TTLSeconds) * time.Second)}
	h.cacheBytes += int64(len(body))
}

func (h *Handler) removeCachedLocked(key string) {
	if item, ok := h.cache[key]; ok {
		h.cacheBytes -= int64(len(item.Body))
		delete(h.cache, key)
	}
}
