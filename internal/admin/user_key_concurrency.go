package admin

import (
	"errors"
	"fmt"
	"strings"
	"sync"
)

var ErrUserKeyConcurrencyLimit = errors.New("当前并发任务已满！")

type UserKeyConcurrency struct {
	Current *int64 `json:"current"`
	Label   string `json:"label"`
	Tone    string `json:"tone"`
}

// applyUserKeyConcurrency 在一次锁快照中生成列表所需的占用投影。
func (s *Store) applyUserKeyConcurrency(items []ManagedUserKey) {
	s.userKeyConcurrencyMu.Lock()
	defer s.userKeyConcurrencyMu.Unlock()

	for index := range items {
		limit := items[index].ConcurrencyLimit
		if limit <= 0 {
			items[index].Concurrency = &UserKeyConcurrency{Label: "不限", Tone: "muted"}
			continue
		}
		current := s.userKeyConcurrency[items[index].ID]
		label := fmt.Sprintf("%d / %d", current, limit)
		tone := "muted"
		if current >= limit {
			label += " · 已满"
			tone = "warning"
		}
		items[index].Concurrency = &UserKeyConcurrency{Current: &current, Label: label, Tone: tone}
	}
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
			s.userKeyConcurrencyMu.Unlock()
		})
	}
}
