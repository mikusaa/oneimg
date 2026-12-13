package v1

import (
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	maxLoginThrottleEntries = 10000
	loginThrottleWindowTTL  = 30 * time.Minute
	loginThrottleSweepEvery = time.Minute
)

type loginThrottleEntry struct {
	failures     int
	lastFailure  time.Time
	blockedUntil time.Time
}

type loginThrottleState struct {
	mu          sync.Mutex
	entries     map[string]loginThrottleEntry
	maxEntries  int
	windowTTL   time.Duration
	now         func() time.Time
	lastCleanup time.Time
}

type loginThrottle struct {
	*loginThrottleState
}

func newLoginThrottle() *loginThrottle {
	return newLoginThrottleWithOptions(maxLoginThrottleEntries, loginThrottleWindowTTL, time.Now)
}

func newLoginThrottleWithOptions(maxEntries int, windowTTL time.Duration, now func() time.Time) *loginThrottle {
	if now == nil {
		now = time.Now
	}
	state := &loginThrottleState{
		entries:    make(map[string]loginThrottleEntry),
		maxEntries: maxEntries,
		windowTTL:  windowTTL,
		now:        now,
	}
	throttle := &loginThrottle{state}
	stop := make(chan struct{})
	runtime.AddCleanup(throttle, func(stop chan struct{}) { close(stop) }, stop)
	go sweepLoginThrottleEntries(state, stop)
	return throttle
}

// The worker holds state, not its owner; retired routers do not leak a cleanup goroutine.
func sweepLoginThrottleEntries(state *loginThrottleState, stop <-chan struct{}) {
	ticker := time.NewTicker(loginThrottleSweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			state.mu.Lock()
			state.cleanupLocked(state.now())
			state.mu.Unlock()
		case <-stop:
			return
		}
	}
}

func normalizeLoginThrottleKey(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

func loginBackoff(failures int) time.Duration {
	switch {
	case failures < 5:
		return 0
	case failures == 5:
		return 5 * time.Second
	case failures == 6:
		return 15 * time.Second
	case failures == 7:
		return 30 * time.Second
	case failures == 8:
		return 60 * time.Second
	case failures == 9:
		return 120 * time.Second
	default:
		return 300 * time.Second
	}
}

func (s *loginThrottleState) cleanupLocked(now time.Time) {
	for key, entry := range s.entries {
		if now.Sub(entry.lastFailure) >= s.windowTTL {
			delete(s.entries, key)
		}
	}
	s.lastCleanup = now
}

func (s *loginThrottleState) evictOneLocked(now time.Time) {
	var (
		victimKey     string
		victimTime    time.Time
		victimBlocked bool
		hasVictim     bool
	)
	for key, entry := range s.entries {
		blocked := entry.blockedUntil.After(now)
		if !hasVictim ||
			(victimBlocked && !blocked) ||
			(victimBlocked == blocked && entry.lastFailure.Before(victimTime)) {
			victimKey = key
			victimTime = entry.lastFailure
			victimBlocked = blocked
			hasVictim = true
		}
	}
	if hasVictim {
		delete(s.entries, victimKey)
	}
}

func (t *loginThrottle) Check(username string) (time.Duration, bool) {
	key := normalizeLoginThrottleKey(username)
	if key == "" {
		return 0, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	entry, exists := t.entries[key]
	if !exists {
		return 0, false
	}
	if now.Sub(entry.lastFailure) >= t.windowTTL {
		delete(t.entries, key)
		return 0, false
	}
	if entry.blockedUntil.After(now) {
		return entry.blockedUntil.Sub(now), true
	}
	return 0, false
}

func (t *loginThrottle) RecordFailure(username string) time.Duration {
	key := normalizeLoginThrottleKey(username)
	if key == "" {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if now.Sub(t.lastCleanup) >= loginThrottleSweepEvery {
		t.cleanupLocked(now)
	}
	entry, exists := t.entries[key]
	if exists && now.Sub(entry.lastFailure) >= t.windowTTL {
		entry = loginThrottleEntry{}
	}
	if !exists && len(t.entries) >= t.maxEntries {
		t.cleanupLocked(now)
		if len(t.entries) >= t.maxEntries {
			t.evictOneLocked(now)
		}
	}
	entry.failures++
	entry.lastFailure = now
	backoff := loginBackoff(entry.failures)
	if backoff > 0 {
		entry.blockedUntil = now.Add(backoff)
	} else {
		entry.blockedUntil = time.Time{}
	}
	t.entries[key] = entry
	return backoff
}

func (t *loginThrottle) Reset(username string) {
	key := normalizeLoginThrottleKey(username)
	if key == "" {
		return
	}
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}
