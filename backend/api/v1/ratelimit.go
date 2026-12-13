package v1

import (
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type rateWindow struct {
	Count int
	Reset time.Time
}

type rateLimiter struct {
	*rateState
}

type rateTable struct {
	windows     map[string]rateWindow
	lastCleanup time.Time
}

type rateState struct {
	mu       sync.Mutex
	policies map[string]*rateTable
}

const maxRateWindows = 10000

func newRateLimiter() *rateLimiter {
	state := &rateState{policies: make(map[string]*rateTable)}
	l := &rateLimiter{state}
	stop := make(chan struct{})
	runtime.AddCleanup(l, func(stop chan struct{}) { close(stop) }, stop)
	go sweepRateWindows(state, stop)
	return l
}

// The worker holds state, not its owner; retired routers do not leak a cleanup goroutine.
func sweepRateWindows(state *rateState, stop <-chan struct{}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			state.mu.Lock()
			state.cleanupAll(now)
			state.mu.Unlock()
		case <-stop:
			return
		}
	}
}

func (state *rateState) tableLocked(policy string) *rateTable {
	table, exists := state.policies[policy]
	if !exists {
		table = &rateTable{windows: make(map[string]rateWindow)}
		state.policies[policy] = table
	}
	return table
}

func (table *rateTable) cleanup(now time.Time) {
	for identity, window := range table.windows {
		if !window.Reset.After(now) {
			delete(table.windows, identity)
		}
	}
	table.lastCleanup = now
}

func (state *rateState) cleanupAll(now time.Time) {
	for _, table := range state.policies {
		table.cleanup(now)
	}
}

func (l *rateLimiter) allow(policy, identity string, limit int, duration time.Duration) (bool, time.Duration) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	table := l.tableLocked(policy)
	if now.Sub(table.lastCleanup) >= time.Minute || len(table.windows) >= maxRateWindows {
		table.cleanup(now)
	}
	window, exists := table.windows[identity]
	if !exists && len(table.windows) >= maxRateWindows {
		return false, time.Minute
	}
	if !exists || !window.Reset.After(now) {
		table.windows[identity] = rateWindow{Count: 1, Reset: now.Add(duration)}
		return true, duration
	}
	if window.Count >= limit {
		return false, time.Until(window.Reset)
	}
	window.Count++
	table.windows[identity] = window
	return true, time.Until(window.Reset)
}

func normalizeRateLimitIP(raw string) string {
	trimmed := strings.TrimSpace(raw)
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return trimmed
	}
	addr = addr.WithZone("").Unmap()
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.Prefix(56)
	if err != nil {
		return addr.String()
	}
	return prefix.Masked().String()
}

func (s *Server) limitByIP(name string, limit int, duration time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		s.enforceRateLimit(c, name, normalizeRateLimitIP(c.ClientIP()), limit, duration)
	}
}

func (s *Server) limitByPrincipal(name string, limit int, duration time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			c.Next()
			return
		}
		identity := "user:" + itoa(principal.User.ID)
		if principal.IsToken() && principal.Token != nil {
			identity = "token:" + strconv.FormatUint(uint64(principal.Token.ID), 10)
		}
		s.enforceRateLimit(c, name, identity, limit, duration)
	}
}

func (s *Server) limitBearer(c *gin.Context) {
	principal, ok := principalFrom(c)
	if !ok || !principal.IsToken() || principal.Token == nil {
		c.Next()
		return
	}
	identity := strconv.FormatUint(uint64(principal.Token.ID), 10)
	s.enforceRateLimit(c, "bearer", identity, 300, time.Minute)
}

func (s *Server) enforceRateLimit(c *gin.Context, policy, identity string, limit int, duration time.Duration) {
	allowed, retry := s.limiter.allow(policy, identity, limit, duration)
	if !allowed {
		seconds := int(retry.Seconds()) + 1
		c.Header("Retry-After", strconv.Itoa(seconds))
		writeProblem(c, http.StatusTooManyRequests, "rate_limit_exceeded", "请求过于频繁，请稍后重试")
		c.Abort()
		return
	}
	c.Next()
}
