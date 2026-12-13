package v1

import (
	"strconv"
	"testing"
	"time"
)

func TestRateLimiterCapacityAndExpiry(t *testing.T) {
	l := newRateLimiter()
	for i := 0; i < maxRateWindows; i++ {
		if ok, _ := l.allow("register", strconv.Itoa(i), 1, time.Hour); !ok {
			t.Fatal("early capacity rejection")
		}
	}
	if ok, _ := l.allow("register", "new attacker", 1, time.Hour); ok {
		t.Fatal("capacity overflow")
	}
	if ok, _ := l.allow("register", "0", 1, time.Hour); ok {
		t.Fatal("live window evicted")
	}
	table := l.policies["register"]
	table.windows["0"] = rateWindow{Count: 1, Reset: time.Now().Add(-time.Second)}
	if ok, _ := l.allow("register", "legitimate", 1, time.Hour); !ok {
		t.Fatal("expired window not reclaimed")
	}
	table.windows["old"] = rateWindow{Reset: time.Now().Add(-time.Second)}
	table.lastCleanup = time.Now().Add(-time.Minute)
	l.allow("register", "legitimate", 5, time.Hour)
	if _, exists := table.windows["old"]; exists {
		t.Fatal("periodic cleanup did not run")
	}
}

func TestRateLimiterPolicyIsolation(t *testing.T) {
	l := newRateLimiter()
	for i := 0; i < maxRateWindows; i++ {
		if ok, _ := l.allow("register", strconv.Itoa(i), 1, time.Hour); !ok {
			t.Fatalf("register attempt %d rejected early", i)
		}
	}
	if ok, _ := l.allow("register", "overflow", 1, time.Hour); ok {
		t.Fatal("register should reject when its table is full")
	}
	for _, policy := range []string{"login", "bearer", "upload", "password-change"} {
		if ok, _ := l.allow(policy, "legitimate-client", 5, time.Minute); !ok {
			t.Fatalf("policy %q was blocked by full register table", policy)
		}
	}
}

func TestNormalizeRateLimitIPAndIPv6Grouping(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{input: "192.0.2.10", want: "192.0.2.10"},
		{input: "::ffff:192.0.2.10", want: "192.0.2.10"},
		{input: "2001:db8:1234:5600::1", want: "2001:db8:1234:5600::/56"},
		{input: "2001:db8:1234:56ff:dead:beef::9", want: "2001:db8:1234:5600::/56"},
		{input: "2001:db8:1234:5700::1", want: "2001:db8:1234:5700::/56"},
		{input: "fe80::1%eth0", want: "fe80::/56"},
	}
	for _, tc := range cases {
		if got := normalizeRateLimitIP(tc.input); got != tc.want {
			t.Fatalf("normalizeRateLimitIP(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}

	l := newRateLimiter()
	if ok, _ := l.allow("login", normalizeRateLimitIP("2001:db8:1234:5600::1"), 2, time.Minute); !ok {
		t.Fatal("first IPv6 address rejected")
	}
	if ok, _ := l.allow("login", normalizeRateLimitIP("2001:db8:1234:56ff::2"), 2, time.Minute); !ok {
		t.Fatal("second IPv6 address in same /56 rejected early")
	}
	if ok, _ := l.allow("login", normalizeRateLimitIP("2001:db8:1234:5680::3"), 2, time.Minute); ok {
		t.Fatal("third IPv6 address in same /56 bypassed /56 bucket limit")
	}
	if ok, _ := l.allow("login", normalizeRateLimitIP("2001:db8:1234:5700::1"), 2, time.Minute); !ok {
		t.Fatal("different IPv6 /56 was incorrectly blocked")
	}
}
