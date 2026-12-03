package httpserver_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/httpserver"
	"tianshu/internal/shared/apperr"
)

func serveLimited(r http.Handler, path, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestRateLimitMiddlewareEnforcesLimitAndRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	store := cache.NewMemory(cache.WithClock(func() time.Time { return now }))
	limiter := httpserver.NewRateLimiter(store, nil)

	r := newTestEngine(t)
	r.POST("/limited", limiter.Middleware(httpserver.RateLimitConfig{
		Name:   "limited",
		Limit:  2,
		Window: time.Minute,
	}), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	for i := range 2 {
		if rec := serveLimited(r, "/limited", "203.0.113.10:12345"); rec.Code != http.StatusOK {
			t.Fatalf("attempt %d status = %d, want 200", i+1, rec.Code)
		}
	}

	rec := serveLimited(r, "/limited", "203.0.113.10:12345")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd attempt status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") != "60" {
		t.Fatalf("Retry-After = %q, want 60", rec.Header().Get("Retry-After"))
	}
	if rec.Header().Get("X-RateLimit-Limit") != "2" {
		t.Fatalf("X-RateLimit-Limit = %q, want 2", rec.Header().Get("X-RateLimit-Limit"))
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal 429 body: %v", err)
	}
	if body["code"] != apperr.CodeRateLimited {
		t.Fatalf("429 code = %v, want %s", body["code"], apperr.CodeRateLimited)
	}

	// Different IP key stays independent.
	if rec := serveLimited(r, "/limited", "203.0.113.11:12345"); rec.Code != http.StatusOK {
		t.Fatalf("independent IP status = %d, want 200", rec.Code)
	}

	// Advancing clock past window resets counter deterministically.
	now = now.Add(time.Minute + time.Second)
	if rec := serveLimited(r, "/limited", "203.0.113.10:12345"); rec.Code != http.StatusOK {
		t.Fatalf("post-window status = %d, want 200", rec.Code)
	}
}

func TestRateLimitMiddlewareNamespacesAndEmptyKey(t *testing.T) {
	limiter := httpserver.NewRateLimiter(cache.NewMemory(), nil)
	r := newTestEngine(t)

	// Empty key bypasses limiting.
	r.POST("/empty-key", limiter.Middleware(httpserver.RateLimitConfig{
		Name:    "empty",
		Limit:   1,
		KeyFunc: func(*gin.Context) string { return "" },
	}), func(c *gin.Context) { c.Status(http.StatusOK) })
	for i := range 3 {
		if rec := serveLimited(r, "/empty-key", "203.0.113.1:1"); rec.Code != http.StatusOK {
			t.Fatalf("empty key attempt %d status = %d, want 200", i+1, rec.Code)
		}
	}

	// Two limiters keyed by the same client IP must not share a budget in the shared store.
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	r.POST("/a", limiter.Middleware(httpserver.RateLimitConfig{Name: "a", Limit: 1}), ok)
	r.POST("/b", limiter.Middleware(httpserver.RateLimitConfig{Name: "b", Limit: 1}), ok)
	if rec := serveLimited(r, "/a", "203.0.113.2:1"); rec.Code != http.StatusOK {
		t.Fatalf("/a first status = %d", rec.Code)
	}
	if rec := serveLimited(r, "/b", "203.0.113.2:1"); rec.Code != http.StatusOK {
		t.Fatalf("/b first status = %d, want 200 (independent namespace)", rec.Code)
	}
	if rec := serveLimited(r, "/a", "203.0.113.2:1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("/a second status = %d, want 429", rec.Code)
	}
}

// TestRateLimitSharedAcrossInstances proves two app instances sharing one Redis enforce one global budget.
func TestRateLimitSharedAcrossInstances(t *testing.T) {
	srv := miniredis.RunT(t)
	newInstance := func() http.Handler {
		store, err := cache.NewRedis(t.Context(), cache.RedisConfig{Addr: srv.Addr(), KeyPrefix: "t:"})
		if err != nil {
			t.Fatalf("NewRedis() error = %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		r := newTestEngine(t)
		r.POST("/login", httpserver.NewRateLimiter(store, nil).Middleware(httpserver.RateLimitConfig{
			Name:  "login",
			Limit: 3,
		}), func(c *gin.Context) { c.Status(http.StatusOK) })
		return r
	}
	a, b := newInstance(), newInstance()

	for i, inst := range []http.Handler{a, b, a} {
		if rec := serveLimited(inst, "/login", "198.51.100.7:1"); rec.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, rec.Code)
		}
	}
	if rec := serveLimited(b, "/login", "198.51.100.7:1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("4th request on other instance status = %d, want 429 (global budget)", rec.Code)
	}
}

func TestRateLimitFailsOpenWhenStoreUnavailable(t *testing.T) {
	srv := miniredis.RunT(t)
	store, err := cache.NewRedis(t.Context(), cache.RedisConfig{Addr: srv.Addr()})
	if err != nil {
		t.Fatalf("NewRedis() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	r := newTestEngine(t)
	r.POST("/x", httpserver.NewRateLimiter(store, nil).Middleware(httpserver.RateLimitConfig{
		Name:  "x",
		Limit: 1,
	}), func(c *gin.Context) { c.Status(http.StatusOK) })

	srv.Close()
	for i := range 2 {
		if rec := serveLimited(r, "/x", "198.51.100.8:1"); rec.Code != http.StatusOK {
			t.Fatalf("attempt %d with store down status = %d, want 200 (fail open)", i+1, rec.Code)
		}
	}
}

func TestNilRateLimiterUsesPrivateStore(t *testing.T) {
	var limiter *httpserver.RateLimiter
	r := newTestEngine(t)
	r.POST("/n", limiter.Middleware(httpserver.RateLimitConfig{Name: "n", Limit: 1}), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	if rec := serveLimited(r, "/n", "198.51.100.9:1"); rec.Code != http.StatusOK {
		t.Fatalf("first status = %d", rec.Code)
	}
	if rec := serveLimited(r, "/n", "198.51.100.9:1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429", rec.Code)
	}
}

func TestRateLimitRequiresName(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Middleware(empty Name) did not panic")
		}
	}()
	httpserver.NewRateLimiter(cache.NewMemory(), nil).Middleware(httpserver.RateLimitConfig{Limit: 1})
}
