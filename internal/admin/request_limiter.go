package admin

import (
	"context"
	"fmt"
	"sync"
)

// RequestLimiter 对齐 Python 的全局线程池容量语义。
// Go 仍然使用 goroutine，但模型 API 和管理 API 共用同一并发上限。
type RequestLimiter struct {
	store    *Store
	mu       sync.Mutex
	active   int
	waiters  int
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
		if ctx.Err() != nil {
			return nil, false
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
		maxWaiters := requestWaiterLimit(limit)
		if l.waiters >= maxWaiters {
			l.mu.Unlock()
			return nil, false
		}
		l.waiters++
		changed := l.changed
		l.mu.Unlock()

		waitErr := error(nil)
		select {
		case <-ctx.Done():
			waitErr = ctx.Err()
		case <-changed:
		}
		l.mu.Lock()
		if l.waiters > 0 {
			l.waiters--
		}
		l.mu.Unlock()
		if waitErr != nil {
			return nil, false
		}
	}
}

// MaxWaiters 返回当前并发上限对应的最大等待队列长度。
func (l *RequestLimiter) MaxWaiters() int {
	if l == nil {
		return 16
	}
	limit := 120
	if l.store != nil {
		limit = toInt(l.store.PublicSettings()["thread_tokens"], 120)
	}
	if limit < 1 {
		limit = 1
	}
	return requestWaiterLimit(limit)
}

func requestWaiterLimit(limit int) int {
	if limit >= 2048 {
		return 4096
	}
	return max(limit*2, 16)
}

func (l *RequestLimiter) BusyMessage() string {
	return fmt.Sprintf("服务器繁忙，当前请求队列已满（最多等待 %d 个请求），请稍后重试", l.MaxWaiters())
}

// NotifySettingsChanged 唤醒等待者，使动态容量修改立即生效。
func (l *RequestLimiter) NotifySettingsChanged() {
	if l == nil {
		return
	}
	l.mu.Lock()
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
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
