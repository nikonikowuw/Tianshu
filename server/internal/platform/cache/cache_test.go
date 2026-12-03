package cache_test

import (
	"bytes"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"tianshu/internal/platform/cache"
)

// driverHarness exposes a Cache plus a way to advance its notion of time.
type driverHarness struct {
	c       cache.Cache
	advance func(d time.Duration)
}

func newDrivers(t *testing.T) map[string]func(t *testing.T) driverHarness {
	t.Helper()
	return map[string]func(t *testing.T) driverHarness{
		cache.DriverMemory: func(t *testing.T) driverHarness {
			now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
			m := cache.NewMemory(cache.WithClock(func() time.Time { return now }))
			t.Cleanup(func() { _ = m.Close() })
			return driverHarness{c: m, advance: func(d time.Duration) { now = now.Add(d) }}
		},
		cache.DriverRedis: func(t *testing.T) driverHarness {
			srv := miniredis.RunT(t)
			r, err := cache.NewRedis(t.Context(), cache.RedisConfig{Addr: srv.Addr(), KeyPrefix: "test:"})
			if err != nil {
				t.Fatalf("NewRedis() error = %v", err)
			}
			t.Cleanup(func() { _ = r.Close() })
			return driverHarness{c: r, advance: srv.FastForward}
		},
	}
}

// TestCacheDriverContract runs the identical behavioral contract against every driver so the
// memory -> redis switch never changes semantics.
func TestCacheDriverContract(t *testing.T) {
	for name, factory := range newDrivers(t) {
		t.Run(name, func(t *testing.T) {
			t.Run("get set delete and ttl", func(t *testing.T) {
				h := factory(t)
				ctx := t.Context()
				src := []byte("permissions:read")
				if err := h.c.Set(ctx, "user:1", src, time.Minute); err != nil {
					t.Fatalf("Set() error = %v", err)
				}
				src[0] = 'X'
				got, err := h.c.Get(ctx, "user:1")
				if err != nil || !bytes.Equal(got, []byte("permissions:read")) {
					t.Fatalf("Get() = (%q, %v), want permissions:read", got, err)
				}
				if err := h.c.Set(ctx, "forever", []byte("v"), 0); err != nil {
					t.Fatalf("Set(forever) error = %v", err)
				}
				h.advance(time.Minute + time.Second)
				if _, err := h.c.Get(ctx, "user:1"); !errors.Is(err, cache.ErrNotFound) {
					t.Fatalf("Get() after ttl = %v, want ErrNotFound", err)
				}
				if _, err := h.c.Get(ctx, "forever"); err != nil {
					t.Fatalf("Get(forever) error = %v", err)
				}
				if err := h.c.Delete(ctx); err != nil {
					t.Fatalf("empty Delete() error = %v", err)
				}
				if err := h.c.Delete(ctx, "forever", "missing"); err != nil {
					t.Fatalf("Delete() error = %v", err)
				}
				if _, err := h.c.Get(ctx, "forever"); !errors.Is(err, cache.ErrNotFound) {
					t.Fatalf("Get() after delete = %v, want ErrNotFound", err)
				}
			})

			t.Run("incr uses fixed window", func(t *testing.T) {
				h := factory(t)
				ctx := t.Context()
				if c, err := h.c.Counter(ctx, "rl"); err != nil || c != (cache.Counter{}) {
					t.Fatalf("Counter(missing) = (%+v, %v), want zero", c, err)
				}
				first, err := h.c.Incr(ctx, "rl", time.Minute)
				if err != nil || first.Value != 1 || first.TTL <= 0 || first.TTL > time.Minute {
					t.Fatalf("Incr#1 = (%+v, %v)", first, err)
				}
				h.advance(30 * time.Second)
				second, err := h.c.Incr(ctx, "rl", time.Minute)
				if err != nil || second.Value != 2 {
					t.Fatalf("Incr#2 = (%+v, %v)", second, err)
				}
				// Window is fixed from creation: subsequent increments must not extend it.
				if second.TTL > 31*time.Second || second.TTL < 29*time.Second {
					t.Fatalf("Incr#2 TTL = %v, want ~30s (fixed window)", second.TTL)
				}
				peek, err := h.c.Counter(ctx, "rl")
				if err != nil || peek.Value != 2 || peek.TTL <= 0 {
					t.Fatalf("Counter() = (%+v, %v)", peek, err)
				}
				h.advance(31 * time.Second)
				reset, err := h.c.Incr(ctx, "rl", time.Minute)
				if err != nil || reset.Value != 1 {
					t.Fatalf("Incr after window = (%+v, %v), want 1", reset, err)
				}
				noTTL, err := h.c.Incr(ctx, "ver", 0)
				if err != nil || noTTL.Value != 1 || noTTL.TTL >= 0 {
					t.Fatalf("Incr(no ttl) = (%+v, %v), want value 1 and negative TTL", noTTL, err)
				}
				if err := h.c.Set(ctx, "text", []byte("abc"), time.Minute); err != nil {
					t.Fatalf("Set(text) error = %v", err)
				}
				if _, err := h.c.Incr(ctx, "text", time.Minute); err == nil {
					t.Fatalf("Incr(non-integer) error = nil, want error")
				}
			})

			t.Run("sliding incr refreshes ttl", func(t *testing.T) {
				h := factory(t)
				ctx := t.Context()
				if _, err := h.c.IncrSliding(ctx, "fail", time.Minute); err != nil {
					t.Fatalf("IncrSliding#1 error = %v", err)
				}
				h.advance(50 * time.Second)
				c, err := h.c.IncrSliding(ctx, "fail", time.Minute)
				if err != nil || c.Value != 2 || c.TTL < 59*time.Second {
					t.Fatalf("IncrSliding#2 = (%+v, %v), want value 2 and TTL reset to ~1m", c, err)
				}
				h.advance(50 * time.Second)
				c, err = h.c.Counter(ctx, "fail")
				if err != nil || c.Value != 2 {
					t.Fatalf("Counter() after 100s = (%+v, %v), want 2 (window slid)", c, err)
				}
				h.advance(11 * time.Second)
				if c, _ := h.c.Counter(ctx, "fail"); c.Value != 0 {
					t.Fatalf("Counter() after idle ttl = %+v, want expired", c)
				}
			})

			t.Run("incr many is a fixed-window batch", func(t *testing.T) {
				h := factory(t)
				ctx := t.Context()
				if err := h.c.IncrMany(ctx, nil, time.Minute); err != nil {
					t.Fatalf("IncrMany(nil) error = %v", err)
				}
				keys := make([]string, 0, 1203)
				for i := range 1203 {
					keys = append(keys, "v:"+strconv.Itoa(i))
				}
				if err := h.c.IncrMany(ctx, keys, time.Minute); err != nil {
					t.Fatalf("IncrMany#1 error = %v", err)
				}
				if err := h.c.IncrMany(ctx, keys[:2], time.Minute); err != nil {
					t.Fatalf("IncrMany#2 error = %v", err)
				}
				for key, want := range map[string]int64{"v:0": 2, "v:1": 2, "v:2": 1, "v:1202": 1} {
					c, err := h.c.Counter(ctx, key)
					if err != nil || c.Value != want || c.TTL <= 0 {
						t.Fatalf("Counter(%s) = (%+v, %v), want %d with ttl", key, c, err, want)
					}
				}
			})

			t.Run("versioned values are invalidated by the guard alone", func(t *testing.T) {
				h := factory(t)
				ctx := t.Context()
				if _, err := h.c.GetIfCounter(ctx, "g:u:ver", "g:u"); !errors.Is(err, cache.ErrNotFound) {
					t.Fatalf("GetIfCounter(missing) = %v, want ErrNotFound", err)
				}
				ok, err := h.c.SetIfCounter(ctx, "g:u:ver", 0, "g:u", []byte("v|0"), time.Minute)
				if err != nil || !ok {
					t.Fatalf("SetIfCounter(missing guard, 0) = (%v, %v), want true", ok, err)
				}
				got, err := h.c.GetIfCounter(ctx, "g:u:ver", "g:u")
				if err != nil || !bytes.Equal(got, []byte("v|0")) {
					t.Fatalf("GetIfCounter() = (%q, %v), want payload with separator intact", got, err)
				}
				if _, err := h.c.Incr(ctx, "g:u:ver", time.Hour); err != nil {
					t.Fatalf("Incr(guard) error = %v", err)
				}
				// Bump without deleting the key: the stale value must no longer be served.
				if _, err := h.c.GetIfCounter(ctx, "g:u:ver", "g:u"); !errors.Is(err, cache.ErrNotFound) {
					t.Fatalf("GetIfCounter() after bump = %v, want ErrNotFound", err)
				}
				ok, err = h.c.SetIfCounter(ctx, "g:u:ver", 0, "g:u", []byte("stale"), time.Minute)
				if err != nil || ok {
					t.Fatalf("SetIfCounter(stale) = (%v, %v), want false", ok, err)
				}
				ok, err = h.c.SetIfCounter(ctx, "g:u:ver", 1, "g:u", []byte("v1"), time.Minute)
				if err != nil || !ok {
					t.Fatalf("SetIfCounter(current) = (%v, %v), want true", ok, err)
				}
				if got, err := h.c.GetIfCounter(ctx, "g:u:ver", "g:u"); err != nil || !bytes.Equal(got, []byte("v1")) {
					t.Fatalf("GetIfCounter(current) = (%q, %v), want v1", got, err)
				}
				h.advance(time.Minute + time.Second)
				if _, err := h.c.GetIfCounter(ctx, "g:u:ver", "g:u"); !errors.Is(err, cache.ErrNotFound) {
					t.Fatalf("versioned value ttl not applied: %v", err)
				}
				// Plain values are not versioned entries.
				if err := h.c.Set(ctx, "plain", []byte("x"), time.Minute); err != nil {
					t.Fatalf("Set(plain) error = %v", err)
				}
				if _, err := h.c.GetIfCounter(ctx, "g:u:ver", "plain"); err == nil {
					t.Fatal("GetIfCounter(plain value) error = nil, want error")
				}
			})

			t.Run("integer parsing and ttl rounding are strict on every driver", func(t *testing.T) {
				h := factory(t)
				ctx := t.Context()
				for _, bad := range []string{"1.5", "0x10", " 7", ""} {
					if err := h.c.Set(ctx, "bad", []byte(bad), time.Minute); err != nil {
						t.Fatalf("Set(%q) error = %v", bad, err)
					}
					if _, err := h.c.Counter(ctx, "bad"); err == nil {
						t.Fatalf("Counter(%q) error = nil, want non-integer error", bad)
					}
					if _, err := h.c.SetIfCounter(ctx, "bad", 0, "x", []byte("v"), time.Minute); err == nil {
						t.Fatalf("SetIfCounter(guard %q) error = nil, want non-integer error", bad)
					}
				}
				c, err := h.c.Incr(ctx, "tiny", 500*time.Microsecond)
				if err != nil || c.TTL <= 0 {
					t.Fatalf("Incr(sub-ms ttl) = (%+v, %v), want an expiring counter", c, err)
				}
			})

			t.Run("concurrent incr is atomic", func(t *testing.T) {
				h := factory(t)
				ctx := t.Context()
				var wg sync.WaitGroup
				for range 8 {
					wg.Go(func() {
						for range 25 {
							if _, err := h.c.Incr(ctx, "hits", time.Minute); err != nil {
								t.Errorf("Incr() error = %v", err)
							}
						}
					})
				}
				wg.Wait()
				c, err := h.c.Counter(ctx, "hits")
				if err != nil || c.Value != 200 {
					t.Fatalf("Counter() = (%+v, %v), want 200", c, err)
				}
			})
		})
	}
}

func TestMemoryCacheConcurrency(t *testing.T) {
	c := cache.NewMemory()
	defer func() { _ = c.Close() }()

	ctx := t.Context()
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 50 {
				key := "k"
				_ = c.Set(ctx, key, []byte{byte(id)}, time.Second)
				_, _ = c.Get(ctx, key)
				_ = c.Delete(ctx, key)
			}
		}(i)
	}
	wg.Wait()
}

func TestRedisKeyPrefixIsolation(t *testing.T) {
	srv := miniredis.RunT(t)
	a, err := cache.NewRedis(t.Context(), cache.RedisConfig{Addr: srv.Addr(), KeyPrefix: "app-a:"})
	if err != nil {
		t.Fatalf("NewRedis(a) error = %v", err)
	}
	defer func() { _ = a.Close() }()
	b, err := cache.NewRedis(t.Context(), cache.RedisConfig{Addr: srv.Addr(), KeyPrefix: "app-b:"})
	if err != nil {
		t.Fatalf("NewRedis(b) error = %v", err)
	}
	defer func() { _ = b.Close() }()

	if err := a.Set(t.Context(), "k", []byte("a"), 0); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if _, err := b.Get(t.Context(), "k"); !errors.Is(err, cache.ErrNotFound) {
		t.Fatalf("prefix leak: b.Get(k) = %v, want ErrNotFound", err)
	}
	if !srv.Exists("app-a:k") {
		t.Fatalf("expected prefixed key app-a:k in redis")
	}
}

func TestNewRedisFailsFastWhenUnreachable(t *testing.T) {
	srv := miniredis.RunT(t)
	addr := srv.Addr()
	srv.Close()
	if _, err := cache.NewRedis(t.Context(), cache.RedisConfig{Addr: addr}); err == nil {
		t.Fatalf("NewRedis(unreachable) error = nil, want error")
	}
	if _, err := cache.NewRedis(t.Context(), cache.RedisConfig{}); err == nil {
		t.Fatalf("NewRedis(empty addr) error = nil, want error")
	}
}
