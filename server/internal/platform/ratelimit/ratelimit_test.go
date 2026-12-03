package ratelimit_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"tianshu/internal/platform/ratelimit"
)

func TestFixedWindowAllowPeekAndReset(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	lim := ratelimit.NewFixedWindow(ratelimit.Config{
		Limit:  2,
		Window: time.Minute,
	})

	if lim.Limit() != 2 {
		t.Fatalf("Limit() = %d, want 2", lim.Limit())
	}
	if retry := lim.Peek("user:1", now); retry != 0 {
		t.Fatalf("initial Peek() = %d, want 0", retry)
	}

	if ok, retry := lim.Allow("user:1", now); !ok || retry != 0 {
		t.Fatalf("1st Allow() = (%v, %d), want (true, 0)", ok, retry)
	}
	if retry := lim.Peek("user:1", now); retry != 0 {
		t.Fatalf("Peek() under limit = %d, want 0", retry)
	}

	if ok, retry := lim.Allow("user:1", now.Add(10*time.Second)); !ok || retry != 0 {
		t.Fatalf("2nd Allow() = (%v, %d), want (true, 0)", ok, retry)
	}
	if retry := lim.Peek("user:1", now.Add(15*time.Second)); retry != 45 {
		t.Fatalf("Peek() at limit = %d, want 45", retry)
	}

	if ok, retry := lim.Allow("user:1", now.Add(15*time.Second)); ok || retry != 45 {
		t.Fatalf("3rd Allow() = (%v, %d), want (false, 45)", ok, retry)
	}

	// Advancing past the window clears the block and allows fresh quota.
	later := now.Add(time.Minute)
	if retry := lim.Peek("user:1", later); retry != 0 {
		t.Fatalf("Peek() after window = %d, want 0", retry)
	}
	if ok, retry := lim.Allow("user:1", later); !ok || retry != 0 {
		t.Fatalf("Allow() after window = (%v, %d), want (true, 0)", ok, retry)
	}
}

func TestFixedWindowSubSecondRetryAfterCeiling(t *testing.T) {
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	lim := ratelimit.NewFixedWindow(ratelimit.Config{
		Limit:  1,
		Window: 2 * time.Second,
	})

	if ok, _ := lim.Allow("k", base); !ok {
		t.Fatal("initial Allow unexpectedly denied")
	}

	cases := []struct {
		name      string
		at        time.Time
		wantRetry int
	}{
		{name: "100ms remaining rounds up to 1s", at: base.Add(1900 * time.Millisecond), wantRetry: 1},
		{name: "1100ms remaining rounds up to 2s", at: base.Add(900 * time.Millisecond), wantRetry: 2},
		{name: "1ms remaining clamps to 1s", at: base.Add(1999 * time.Millisecond), wantRetry: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lim.Peek("k", tc.at); got != tc.wantRetry {
				t.Fatalf("Peek() = %d, want %d", got, tc.wantRetry)
			}
			if ok, got := lim.Allow("k", tc.at); ok || got != tc.wantRetry {
				t.Fatalf("Allow() = (%v, %d), want (false, %d)", ok, got, tc.wantRetry)
			}
		})
	}
}

func TestFixedWindowZeroValueDefaultsAndNilSafety(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	var nilLim *ratelimit.FixedWindow
	if nilLim.Limit() != 0 {
		t.Fatalf("nil Limit() = %d, want 0", nilLim.Limit())
	}
	if retry := nilLim.Peek("k", now); retry != 0 {
		t.Fatalf("nil Peek() = %d, want 0", retry)
	}
	if ok, retry := nilLim.Allow("k", now); !ok || retry != 0 {
		t.Fatalf("nil Allow() = (%v, %d), want (true, 0)", ok, retry)
	}

	// Zero-value FixedWindow must be usable without panicking and apply safe defaults.
	var zeroLim ratelimit.FixedWindow
	if zeroLim.Limit() <= 0 {
		t.Fatalf("zero-value Limit() = %d, want > 0", zeroLim.Limit())
	}
	if retry := zeroLim.Peek("k", now); retry != 0 {
		t.Fatalf("zero-value initial Peek() = %d, want 0", retry)
	}
	for i := range zeroLim.Limit() {
		if ok, retry := zeroLim.Allow("k", now); !ok || retry != 0 {
			t.Fatalf("zero-value Allow #%d = (%v, %d), want (true, 0)", i+1, ok, retry)
		}
	}
	if ok, retry := zeroLim.Allow("k", now); ok || retry != 60 {
		t.Fatalf("zero-value overflow Allow() = (%v, %d), want (false, 60)", ok, retry)
	}

	// Non-positive config values also fall back to defaults.
	defLim := ratelimit.NewFixedWindow(ratelimit.Config{Limit: -1, Window: -time.Second, MaxBuckets: 0})
	if defLim.Limit() != zeroLim.Limit() {
		t.Fatalf("defaulted Limit() = %d, want %d", defLim.Limit(), zeroLim.Limit())
	}

	// Empty key always bypasses limiting.
	lim := ratelimit.NewFixedWindow(ratelimit.Config{Limit: 1, Window: time.Minute})
	for i := range 5 {
		if ok, retry := lim.Allow("", now); !ok || retry != 0 {
			t.Fatalf("empty key Allow #%d = (%v, %d), want (true, 0)", i+1, ok, retry)
		}
	}
}

func TestFixedWindowDeterministicOldestWindowEviction(t *testing.T) {
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	lim := ratelimit.NewFixedWindow(ratelimit.Config{
		Limit:      1,
		Window:     time.Minute,
		MaxBuckets: 3,
	})

	// Seed 3 keys with strictly increasing window start/reset times.
	for i := range 3 {
		key := fmt.Sprintf("k-%d", i)
		if ok, _ := lim.Allow(key, base.Add(time.Duration(i)*time.Second)); !ok {
			t.Fatalf("seed Allow(%s) unexpectedly denied", key)
		}
	}

	// Admitting a 4th key at capacity must evict k-0 (oldest window) while keeping k-1 and k-2 blocked.
	if ok, _ := lim.Allow("k-new", base.Add(4*time.Second)); !ok {
		t.Fatal("Allow(k-new) unexpectedly denied")
	}
	if retry := lim.Peek("k-0", base.Add(4*time.Second)); retry != 0 {
		t.Fatalf("k-0 Peek() = %d, want 0 (evicted)", retry)
	}
	if retry := lim.Peek("k-1", base.Add(4*time.Second)); retry == 0 {
		t.Fatal("expected k-1 to remain tracked and blocked")
	}
	if retry := lim.Peek("k-2", base.Add(4*time.Second)); retry == 0 {
		t.Fatal("expected k-2 to remain tracked and blocked")
	}
	if retry := lim.Peek("k-new", base.Add(4*time.Second)); retry == 0 {
		t.Fatal("expected k-new to be tracked and blocked")
	}
}

func TestFixedWindowSweepPreservesActiveBuckets(t *testing.T) {
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	lim := ratelimit.NewFixedWindow(ratelimit.Config{
		Limit:      1,
		Window:     time.Minute,
		MaxBuckets: 2,
	})

	// k-expired expires at base+1m; k-active expires at base+1m30s.
	if ok, _ := lim.Allow("k-expired", base); !ok {
		t.Fatal("Allow(k-expired) failed")
	}
	if ok, _ := lim.Allow("k-active", base.Add(30*time.Second)); !ok {
		t.Fatal("Allow(k-active) failed")
	}

	// At base+65s, k-expired is expired while k-active is still live.
	// Admitting k-fresh at capacity must sweep k-expired and preserve k-active.
	checkAt := base.Add(65 * time.Second)
	if ok, _ := lim.Allow("k-fresh", checkAt); !ok {
		t.Fatal("Allow(k-fresh) failed")
	}
	if retry := lim.Peek("k-active", checkAt); retry == 0 {
		t.Fatal("expected k-active to survive expired sweep")
	}
	if retry := lim.Peek("k-fresh", checkAt); retry == 0 {
		t.Fatal("expected k-fresh to be tracked")
	}
}

func TestFixedWindowResetMovesBucketToTail(t *testing.T) {
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	lim := ratelimit.NewFixedWindow(ratelimit.Config{
		Limit:      1,
		Window:     time.Minute,
		MaxBuckets: 2,
	})

	// k-old resets at base+1m; k-mid resets at base+1m30s.
	if ok, _ := lim.Allow("k-old", base); !ok {
		t.Fatal("Allow(k-old) failed")
	}
	if ok, _ := lim.Allow("k-mid", base.Add(30*time.Second)); !ok {
		t.Fatal("Allow(k-mid) failed")
	}

	// At base+70s, k-old is expired and reset in place (new resetAt = base+2m10s), moving to tail.
	resetAt := base.Add(70 * time.Second)
	if ok, _ := lim.Allow("k-old", resetAt); !ok {
		t.Fatal("reset Allow(k-old) failed")
	}

	// At base+75s, both k-mid (resetAt=base+1m30s) and k-old (resetAt=base+2m10s) are active.
	// Admitting k-new at capacity must evict k-mid (earliest resetAt) and preserve k-old.
	checkAt := base.Add(75 * time.Second)
	if ok, _ := lim.Allow("k-new", checkAt); !ok {
		t.Fatal("Allow(k-new) failed")
	}
	if retry := lim.Peek("k-mid", checkAt); retry != 0 {
		t.Fatalf("k-mid Peek() = %d, want 0 (evicted as earliest-resetting)", retry)
	}
	if retry := lim.Peek("k-old", checkAt); retry == 0 {
		t.Fatal("expected reset k-old to remain tracked after MoveToBack")
	}
	if retry := lim.Peek("k-new", checkAt); retry == 0 {
		t.Fatal("expected k-new to remain tracked")
	}
}

func TestFixedWindowConcurrentEvictionAndQuota(t *testing.T) {
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	lim := ratelimit.NewFixedWindow(ratelimit.Config{
		Limit:      10,
		Window:     time.Minute,
		MaxBuckets: 16,
	})

	// Phase 1: exact quota check on a shared hot key without capacity eviction.
	var wg sync.WaitGroup
	var allowedCount int64
	var mu sync.Mutex
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := lim.Allow("shared-key", base); ok {
				mu.Lock()
				allowedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowedCount != 10 {
		t.Fatalf("allowedCount = %d, want 10", allowedCount)
	}

	// Phase 2: concurrent multi-key churn exceeding MaxBuckets across advancing timestamps
	// to exercise sweep, reset, and oldest-window eviction under -race.
	for i := range 64 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ts := base.Add(time.Duration(idx*2) * time.Second)
			key := fmt.Sprintf("churn-%d", idx)
			_, _ = lim.Allow(key, ts)
			_ = lim.Peek(key, ts)
			_, _ = lim.Allow(fmt.Sprintf("churn-%d", idx%8), ts.Add(time.Minute))
		}(i)
	}
	wg.Wait()
}
