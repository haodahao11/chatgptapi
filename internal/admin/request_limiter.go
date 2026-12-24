package admin

import (
	"context"
	"sync"
	"time"
)

// RequestLimiter 对齐 Python 的全局线程池容量语义。
// Go 仍然使用 goroutine，但模型 API 和管理 API 共用同一并发上限。
type RequestLimiter struct {
	store    *Store
	mu       sync.Mutex
	active   int
	changed  chan struct{}
	last     int
	previous int
}

func NewRequestLimiter(store *Store) *RequestLimiter {
	return &RequestLimiter{store: store, changed: make(chan struct{})}
}

// Acquire 等待一个全局请求容量。设置修改后，等待中的请求会重新读取最新容量。
func (l *RequestLimiter) Acquire(ctx context.Context) (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	for {
		limit := 120
		if l.store != nil {
			limit = toInt(l.store.PublicSettings()["thread_tokens"], 120)
		}
		if limit < 1 {
			limit = 1
		}

		l.mu.Lock()
		l.observeLocked(limit)
		if l.active < limit {
			l.active++
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				if l.active > 0 {
					l.active--
				}
				close(l.changed)
				l.changed = make(chan struct{})
				l.mu.Unlock()
			}, true
		}
		changed := l.changed
		l.mu.Unlock()

		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil, false
		case <-changed:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
}

func (l *RequestLimiter) observeLocked(limit int) {
	if l.last == 0 {
		l.last = limit
		return
	}
	if l.last != limit {
		l.previous = l.last
		l.last = limit
	}
}

// Snapshot 返回监控所需的当前容量和修改前容量。
func (l *RequestLimiter) Snapshot() (int, int) {
	if l == nil {
		return 120, 0
	}
	limit := 120
	if l.store != nil {
		limit = toInt(l.store.PublicSettings()["thread_tokens"], 120)
	}
	if limit < 1 {
		limit = 1
	}
	l.mu.Lock()
	l.observeLocked(limit)
	previous := l.previous
	l.mu.Unlock()
	return limit, previous
}
