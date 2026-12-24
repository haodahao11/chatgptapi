package admin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

var ErrUserKeyConcurrencyLimit = errors.New("用户密钥并发已达到上限")

type userKeyRateState struct {
	tokens    float64
	updatedAt time.Time
}

// TryAcquireUserKeyConcurrency 为同步请求尝试占用 User Key 并发名额。
func (s *Store) TryAcquireUserKeyConcurrency(id string, limit int64) (func(), bool) {
	id = strings.TrimSpace(id)
	if s == nil || id == "" || limit <= 0 {
		return func() {}, true
	}

	s.userKeyConcurrencyMu.Lock()
	if !s.tryAcquireUserKeyConcurrencyLocked(id, limit) {
		s.userKeyConcurrencyMu.Unlock()
		return nil, false
	}
	s.userKeyConcurrencyMu.Unlock()
	return s.userKeyConcurrencyRelease(id), true
}

func (s *Store) tryAcquireUserKeyConcurrencyLocked(id string, limit int64) bool {
	if s.userKeyConcurrency == nil {
		s.userKeyConcurrency = make(map[string]int64)
	}
	if limit > 0 && s.userKeyConcurrency[id] >= limit {
		return false
	}
	s.userKeyConcurrency[id]++
	return true
}

// WaitAcquireUserKeyConcurrency 供已接收的异步任务等待可用名额。
func (s *Store) WaitAcquireUserKeyConcurrency(ctx context.Context, id string) (func(), error) {
	id = strings.TrimSpace(id)
	if s == nil || id == "" {
		return func() {}, nil
	}
	for {
		var limit int64
		var enabled bool
		if err := s.db.QueryRow(`SELECT enabled,concurrency_limit FROM user_keys WHERE id=?`, id).Scan(&enabled, &limit); err != nil {
			return nil, err
		}
		if !enabled {
			return nil, errors.New("用户密钥已停用")
		}
		if limit <= 0 {
			return func() {}, nil
		}
		s.userKeyConcurrencyMu.Lock()
		if s.userKeyConcurrency[id] < limit {
			if !s.tryAcquireUserKeyConcurrencyLocked(id, limit) {
				s.userKeyConcurrencyMu.Unlock()
				return nil, ErrUserKeyConcurrencyLimit
			}
			s.userKeyConcurrencyMu.Unlock()
			return s.userKeyConcurrencyRelease(id), nil
		}
		if s.userKeyConcurrencyChanged == nil {
			s.userKeyConcurrencyChanged = make(chan struct{})
		}
		changed := s.userKeyConcurrencyChanged
		s.userKeyConcurrencyMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (s *Store) userKeyConcurrencyRelease(id string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.userKeyConcurrencyMu.Lock()
			if s.userKeyConcurrency[id] <= 1 {
				delete(s.userKeyConcurrency, id)
			} else {
				s.userKeyConcurrency[id]--
			}
			if s.userKeyConcurrencyChanged != nil {
				close(s.userKeyConcurrencyChanged)
				s.userKeyConcurrencyChanged = nil
			}
			s.userKeyConcurrencyMu.Unlock()
		})
	}
}

// TryAcquireUserKeyRate 使用 User Key 并发上限作为令牌桶容量和每秒补充量。
func (s *Store) TryAcquireUserKeyRate(id string, limit int64) (time.Duration, bool) {
	id = strings.TrimSpace(id)
	if s == nil || id == "" || limit <= 0 {
		return 0, true
	}

	now := time.Now()
	capacity := float64(limit)
	rate := float64(limit)
	s.userKeyRateMu.Lock()
	if s.userKeyRate == nil {
		s.userKeyRate = make(map[string]userKeyRateState)
	}
	state, exists := s.userKeyRate[id]
	if !exists {
		state = userKeyRateState{tokens: capacity, updatedAt: now}
	} else {
		if state.tokens > capacity {
			state.tokens = capacity
		}
		state.tokens += now.Sub(state.updatedAt).Seconds() * rate
		if state.tokens > capacity {
			state.tokens = capacity
		}
		state.updatedAt = now
	}
	if state.tokens < 1 {
		wait := time.Duration((1 - state.tokens) / rate * float64(time.Second))
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		s.userKeyRate[id] = state
		s.pruneUserKeyRateLocked(now)
		s.userKeyRateMu.Unlock()
		return wait, false
	}
	state.tokens--
	s.userKeyRate[id] = state
	s.pruneUserKeyRateLocked(now)
	s.userKeyRateMu.Unlock()
	return 0, true
}

func (s *Store) pruneUserKeyRateLocked(now time.Time) {
	s.userKeyRateChecks++
	if s.userKeyRateChecks%256 != 0 {
		return
	}
	for id, state := range s.userKeyRate {
		if now.Sub(state.updatedAt) >= 2*time.Second {
			delete(s.userKeyRate, id)
		}
	}
}
