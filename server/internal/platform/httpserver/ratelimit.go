package httpserver

import (
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tianshu/internal/platform/cache"
	"tianshu/internal/shared/apperr"
)

// RateLimitConfig configures one fixed-window rate limit middleware.
type RateLimitConfig struct {
	// Name namespaces this limiter's counters inside the shared store; it must be unique per middleware
	// so endpoints keyed by the same client IP do not share a budget.
	Name    string
	Limit   int
	Window  time.Duration
	KeyFunc func(c *gin.Context) string
}

// RateLimiter builds fixed-window rate limit middleware on top of cache.Cache counters.
// With the memory driver limits are per process; with the redis driver they are global across instances.
type RateLimiter struct {
	store cache.Cache
	log   *slog.Logger
}

// NewRateLimiter creates a RateLimiter whose counters live in store.
func NewRateLimiter(store cache.Cache, log *slog.Logger) *RateLimiter {
	if log == nil {
		log = slog.Default()
	}
	return &RateLimiter{store: store, log: log}
}

// Middleware returns a Gin middleware enforcing cfg.Limit requests per cfg.Window per key.
// Exceeded requests receive 429 RATE_LIMITED with a Retry-After header. A nil RateLimiter (or one
// without a store) falls back to a private bounded in-process store, which is suitable for tests only.
// Store failures fail open with a warning so a cache outage does not take the API down.
// It panics at route registration when cfg.Name is empty, because unnamed limiters would share one
// budget in the shared store.
func (r *RateLimiter) Middleware(cfg RateLimitConfig) gin.HandlerFunc {
	if strings.TrimSpace(cfg.Name) == "" {
		panic("httpserver: RateLimitConfig.Name is required")
	}
	if cfg.Limit <= 0 {
		cfg.Limit = 60
	}
	if cfg.Window <= 0 {
		cfg.Window = time.Minute
	}
	keyFn := cfg.KeyFunc
	if keyFn == nil {
		keyFn = func(c *gin.Context) string {
			return c.ClientIP()
		}
	}
	store, log := r.backend(cfg.Name)
	prefix := "rl:" + cfg.Name + ":"
	limit := strconv.Itoa(cfg.Limit)

	return func(c *gin.Context) {
		key := keyFn(c)
		if key == "" {
			c.Next()
			return
		}

		counter, err := store.Incr(c.Request.Context(), prefix+key, cfg.Window)
		if err != nil {
			log.Warn("rate limit store unavailable; allowing request", "limiter", cfg.Name, "error", err)
			c.Next()
			return
		}
		if counter.Value > int64(cfg.Limit) {
			ttl := counter.TTL
			if ttl <= 0 {
				ttl = cfg.Window
			}
			c.Header("Retry-After", strconv.Itoa(max(int(math.Ceil(ttl.Seconds())), 1)))
			c.Header("X-RateLimit-Limit", limit)
			_ = c.Error(apperr.RateLimited())
			c.Abort()
			return
		}
		c.Next()
	}
}

func (r *RateLimiter) backend(name string) (cache.Cache, *slog.Logger) {
	if r == nil || r.store == nil {
		log := slog.Default()
		if r != nil && r.log != nil {
			log = r.log
		}
		log.Warn("rate limiter has no shared store; counting per process", "limiter", name)
		return cache.NewMemory(), log
	}
	return r.store, r.log
}
