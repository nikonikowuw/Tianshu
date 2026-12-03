package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/config"
	"tianshu/internal/platform/httpserver"
	"tianshu/internal/platform/logger"
)

func TestInitCacheSelectsDriver(t *testing.T) {
	log := logger.New("test", "error", io.Discard)

	mem, err := initCache(t.Context(), config.CacheConfig{Driver: ""}, log)
	if err != nil {
		t.Fatalf("initCache(default) error = %v", err)
	}
	if _, ok := mem.data.(*cache.Memory); !ok {
		t.Fatalf("initCache(default) data = %T, want *cache.Memory", mem.data)
	}
	// Memory mode isolates each purpose in its own bounded store.
	if mem.throttle == mem.data || mem.probes == mem.data || mem.probes == mem.throttle {
		t.Fatal("memory mode must use separate data, throttle, and probe stores")
	}
	if err := mem.close(); err != nil {
		t.Fatalf("close(memory) error = %v", err)
	}

	srv := miniredis.RunT(t)
	shared, err := initCache(t.Context(), config.CacheConfig{
		Driver:         "Redis",
		RedisAddr:      srv.Addr(),
		RedisKeyPrefix: "it:",
	}, log)
	if err != nil {
		t.Fatalf("initCache(redis) error = %v", err)
	}
	if _, ok := shared.data.(*cache.Redis); !ok {
		t.Fatalf("initCache(redis) data = %T, want *cache.Redis", shared.data)
	}
	if shared.throttle != shared.data || shared.probes != shared.data {
		t.Fatal("redis mode must serve every purpose from the shared store")
	}
	// The shared client is closed exactly once.
	if err := shared.close(); err != nil {
		t.Fatalf("close(redis) error = %v", err)
	}

	if _, err := initCache(t.Context(), config.CacheConfig{Driver: "redis", RedisAddr: "127.0.0.1:1"}, log); err == nil {
		t.Fatal("initCache(unreachable redis) error = nil, want fail-fast error")
	}
	if _, err := initCache(t.Context(), config.CacheConfig{Driver: "memcached"}, log); err == nil {
		t.Fatal("initCache(unsupported) error = nil, want error")
	}
}

// TestRedisModeWiresSharedLimiterAndReadiness boots the composition root in redis mode and checks
// that rate-limit counters land in Redis and /readyz reports Redis health without failing readiness.
func TestRedisModeWiresSharedLimiterAndReadiness(t *testing.T) {
	gin.SetMode(gin.TestMode)
	srv := miniredis.RunT(t)

	cfg := config.Default()
	cfg.App.Env = "test"
	cfg.Storage.LocalRoot = t.TempDir()
	cfg.Cache.Driver = "redis"
	cfg.Cache.RedisAddr = srv.Addr()

	application, err := New(t.Context(), cfg, Options{SkipDB: true})
	if err != nil {
		t.Fatalf("New(redis) error = %v", err)
	}
	t.Cleanup(func() { _ = application.Close(context.Background()) })

	if _, ok := application.caches.data.(*cache.Redis); !ok {
		t.Fatalf("application.caches.data = %T, want *cache.Redis", application.caches.data)
	}
	// Module routers receive application.rateLimiter; its counters must land in the shared Redis.
	probe := gin.New()
	probe.GET("/probe", application.rateLimiter.Middleware(httpserver.RateLimitConfig{Name: "probe", Limit: 5}),
		func(c *gin.Context) { c.Status(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/probe", nil)
	req.RemoteAddr = "198.51.100.77:1234"
	probe.ServeHTTP(httptest.NewRecorder(), req)
	if !srv.Exists("tianshu:rl:probe:198.51.100.77") {
		t.Fatalf("expected limiter counter in redis, keys = %v", srv.Keys())
	}

	rec := httptest.NewRecorder()
	application.Engine().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz with redis up = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	// A Redis outage is degradation, not unavailability: every replica shares the same Redis, so
	// failing readiness would drain them all although requests fail open / fall back to PostgreSQL.
	srv.Close()
	rec = httptest.NewRecorder()
	application.Engine().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"redis":"error"`) {
		t.Fatalf("/readyz with redis down = %d %s, want 200 with redis=error", rec.Code, rec.Body.String())
	}
}
