package admin

import (
	"net"
	"strings"
	"sync"
	"time"
)

const (
	maxAuthFailuresPerWindow = 10
	authFailureWindow        = time.Minute
	authFailureCooldown      = time.Minute
	maxAuthAttemptClients    = 2048
)

type authAttemptState struct {
	windowStarted time.Time
	blockedUntil  time.Time
	failures      int
	lastSeen      time.Time
}

type authAttemptLimiter struct {
	mu       sync.Mutex
	clients  map[string]authAttemptState
	requests uint64
}

func authAttemptClientKey(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		remoteAddr = host
	}
	if remoteAddr == "" {
		return "unknown"
	}
	if len(remoteAddr) > 128 {
		return remoteAddr[:128]
	}
	return remoteAddr
}

func (s *Store) AuthAttemptAllowed(remoteAddr string) (bool, time.Duration) {
	if s == nil {
		return true, 0
	}
	key := authAttemptClientKey(remoteAddr)
	now := time.Now()
	l := &s.authAttempts
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cleanupLocked(now)
	state, exists := l.clients[key]
	if !exists {
		return true, 0
	}
	if now.Before(state.blockedUntil) {
		state.lastSeen = now
		l.clients[key] = state
		return false, state.blockedUntil.Sub(now)
	}
	if !state.windowStarted.IsZero() && now.Sub(state.windowStarted) >= authFailureWindow {
		delete(l.clients, key)
	}
	return true, 0
}

func (s *Store) RecordAuthFailure(remoteAddr string) {
	if s == nil {
		return
	}
	key := authAttemptClientKey(remoteAddr)
	now := time.Now()
	l := &s.authAttempts
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cleanupLocked(now)
	if l.clients == nil {
		l.clients = make(map[string]authAttemptState)
	}
	state, exists := l.clients[key]
	if !exists || now.Sub(state.windowStarted) >= authFailureWindow {
		state = authAttemptState{windowStarted: now}
	}
	state.failures++
	state.lastSeen = now
	if state.failures >= maxAuthFailuresPerWindow {
		state.blockedUntil = now.Add(authFailureCooldown)
	}
	if len(l.clients) >= maxAuthAttemptClients {
		l.evictOldestLocked()
	}
	l.clients[key] = state
}

func (s *Store) ClearAuthFailures(remoteAddr string) {
	if s == nil {
		return
	}
	l := &s.authAttempts
	l.mu.Lock()
	delete(l.clients, authAttemptClientKey(remoteAddr))
	l.mu.Unlock()
}

func (l *authAttemptLimiter) cleanupLocked(now time.Time) {
	l.requests++
	if l.requests%64 != 0 || len(l.clients) == 0 {
		return
	}
	for key, state := range l.clients {
		if now.Sub(state.lastSeen) >= authFailureWindow+authFailureCooldown {
			delete(l.clients, key)
		}
	}
}

func (l *authAttemptLimiter) evictOldestLocked() {
	oldestKey := ""
	var oldest time.Time
	for key, state := range l.clients {
		if oldestKey == "" || state.lastSeen.Before(oldest) {
			oldestKey, oldest = key, state.lastSeen
		}
	}
	if oldestKey != "" {
		delete(l.clients, oldestKey)
	}
}

func AuthRetryAfterSeconds(wait time.Duration) int {
	if wait <= 0 {
		return 1
	}
	return max(1, int((wait+time.Second-1)/time.Second))
}
