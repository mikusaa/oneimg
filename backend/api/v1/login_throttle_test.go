package v1

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestLoginThrottleProgressiveSchedule(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	throttle := newLoginThrottleWithOptions(maxLoginThrottleEntries, loginThrottleWindowTTL, clock.Now)

	for i := 1; i <= 4; i++ {
		if got := throttle.RecordFailure("alice"); got != 0 {
			t.Fatalf("failure %d backoff = %v, want 0", i, got)
		}
		if retry, blocked := throttle.Check("alice"); blocked || retry != 0 {
			t.Fatalf("failure %d check = (%v, %v), want (0, false)", i, retry, blocked)
		}
	}

	expected := []struct {
		failure int
		backoff time.Duration
	}{
		{5, 5 * time.Second},
		{6, 15 * time.Second},
		{7, 30 * time.Second},
		{8, 60 * time.Second},
		{9, 120 * time.Second},
		{10, 300 * time.Second},
		{11, 300 * time.Second},
	}

	for _, step := range expected {
		if got := throttle.RecordFailure("alice"); got != step.backoff {
			t.Fatalf("failure %d backoff = %v, want %v", step.failure, got, step.backoff)
		}
		retry, blocked := throttle.Check("alice")
		if !blocked || retry != step.backoff {
			t.Fatalf("failure %d immediate check = (%v, %v), want (%v, true)", step.failure, retry, blocked, step.backoff)
		}

		// Mid-cooldown still blocked with reduced remaining duration.
		clock.Advance(2 * time.Second)
		retry, blocked = throttle.Check("alice")
		if !blocked || retry != step.backoff-2*time.Second {
			t.Fatalf("failure %d mid-cooldown check = (%v, %v), want (%v, true)", step.failure, retry, blocked, step.backoff-2*time.Second)
		}

		// Cooldown expires cleanly without permanent lockout.
		clock.Advance(step.backoff - 2*time.Second)
		if retry, blocked := throttle.Check("alice"); blocked || retry != 0 {
			t.Fatalf("failure %d post-cooldown check = (%v, %v), want (0, false)", step.failure, retry, blocked)
		}
	}
}

func TestLoginThrottleNormalizationAndReset(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	throttle := newLoginThrottleWithOptions(maxLoginThrottleEntries, loginThrottleWindowTTL, clock.Now)

	variants := []string{"Alice", " alice ", "ALICE", "\tAlIcE\n"}
	for i, variant := range variants {
		if got := throttle.RecordFailure(variant); got != 0 {
			t.Fatalf("attempt %d (%q) backoff = %v, want 0", i+1, variant, got)
		}
	}
	if got := throttle.RecordFailure("aLiCe"); got != 5*time.Second {
		t.Fatalf("5th failure backoff = %v, want 5s", got)
	}
	for _, variant := range variants {
		if retry, blocked := throttle.Check(variant); !blocked || retry != 5*time.Second {
			t.Fatalf("Check(%q) = (%v, %v), want (5s, true)", variant, retry, blocked)
		}
	}

	throttle.Reset("  ALICE ")
	for _, variant := range variants {
		if retry, blocked := throttle.Check(variant); blocked || retry != 0 {
			t.Fatalf("after Reset, Check(%q) = (%v, %v), want (0, false)", variant, retry, blocked)
		}
	}
	// Failure count must restart at 1 after Reset.
	for i := 1; i <= 4; i++ {
		if got := throttle.RecordFailure("alice"); got != 0 {
			t.Fatalf("post-reset failure %d backoff = %v, want 0", i, got)
		}
	}
}

func TestLoginThrottleIdleTTLExpiration(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	throttle := newLoginThrottleWithOptions(maxLoginThrottleEntries, loginThrottleWindowTTL, clock.Now)

	// 4 failures (unblocked), then wait full 30m idle window.
	for i := 0; i < 4; i++ {
		throttle.RecordFailure("bob")
	}
	clock.Advance(loginThrottleWindowTTL)
	if retry, blocked := throttle.Check("bob"); blocked || retry != 0 {
		t.Fatalf("expired Check = (%v, %v), want (0, false)", retry, blocked)
	}
	// Failure count must have reset to 0, so the next failure is #1 (not #5).
	if got := throttle.RecordFailure("bob"); got != 0 {
		t.Fatalf("post-TTL failure backoff = %v, want 0", got)
	}

	// Build up to failure #5 (blocked 5s), then wait 30m idle window.
	for i := 0; i < 4; i++ {
		throttle.RecordFailure("bob")
	}
	if _, blocked := throttle.Check("bob"); !blocked {
		t.Fatal("expected bob to be blocked after 5 failures")
	}
	clock.Advance(loginThrottleWindowTTL)
	if retry, blocked := throttle.Check("bob"); blocked || retry != 0 {
		t.Fatalf("post-TTL blocked entry Check = (%v, %v), want (0, false)", retry, blocked)
	}
	if got := throttle.RecordFailure("bob"); got != 0 {
		t.Fatalf("post-TTL failure after prior block backoff = %v, want 0", got)
	}
}

func TestLoginThrottleMemoryBoundEviction(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	const capLimit = 16
	throttle := newLoginThrottleWithOptions(capLimit, loginThrottleWindowTTL, clock.Now)

	// Actively throttle "target" at t=0.
	for i := 0; i < 5; i++ {
		throttle.RecordFailure("target")
	}
	if _, blocked := throttle.Check("target"); !blocked {
		t.Fatal("target should be blocked")
	}

	// Flood with random usernames while "target" is still in its 5s cooldown.
	for i := 0; i < capLimit*3; i++ {
		clock.Advance(10 * time.Millisecond)
		throttle.RecordFailure(fmt.Sprintf("random-%d", i))
	}

	throttle.mu.Lock()
	size := len(throttle.entries)
	_, oldestRandomStillPresent := throttle.entries["random-0"]
	throttle.mu.Unlock()

	if size > capLimit {
		t.Fatalf("entries len = %d, exceeds cap %d", size, capLimit)
	}
	if oldestRandomStillPresent {
		t.Fatal("oldest unblocked random entry should have been evicted")
	}
	if retry, blocked := throttle.Check("target"); !blocked || retry <= 0 {
		t.Fatalf("active throttling on target was evicted by random-username flood: (%v, %v)", retry, blocked)
	}
	// Legitimate unrelated user must never be globally blocked.
	if retry, blocked := throttle.Check("innocent"); blocked || retry != 0 {
		t.Fatalf("innocent user blocked during flood: (%v, %v)", retry, blocked)
	}

	// Even if all slots are filled with actively blocked users, table stays bounded and evicts oldest.
	clock.Advance(10 * time.Second) // clear target's cooldown
	throttle.Reset("target")
	for i := 0; i < capLimit+4; i++ {
		clock.Advance(10 * time.Millisecond)
		user := fmt.Sprintf("blocked-%d", i)
		for f := 0; f < 5; f++ {
			throttle.RecordFailure(user)
		}
	}
	throttle.mu.Lock()
	size = len(throttle.entries)
	throttle.mu.Unlock()
	if size > capLimit {
		t.Fatalf("entries len = %d after all-blocked overflow, exceeds cap %d", size, capLimit)
	}
	if retry, blocked := throttle.Check("fresh-user"); blocked || retry != 0 {
		t.Fatalf("fresh-user globally blocked: (%v, %v)", retry, blocked)
	}
}

func TestLoginThrottleConcurrentAccess(t *testing.T) {
	throttle := newLoginThrottleWithOptions(64, loginThrottleWindowTTL, time.Now)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				user := fmt.Sprintf("user-%d", (id+i)%20)
				throttle.Check(user)
				throttle.RecordFailure(user)
				if i%7 == 0 {
					throttle.Reset(user)
				}
			}
		}(g)
	}
	wg.Wait()
}
