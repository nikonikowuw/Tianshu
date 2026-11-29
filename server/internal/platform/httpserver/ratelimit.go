package httpserver

import (
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"tianshu/internal/platform/ratelimit"
	"tianshu/internal/shared/apperr"
)

// RateLimitConfig configures a fixed-window in-process rate limiter middleware.
type RateLimitConfig struct {
	Limit      int
	Window     time.Duration
	MaxBuckets int
	KeyFunc    func(c *gin.Context) string
	Now        func() time.Time
}

// RateLimitMiddleware returns a Gin middleware enforcing Limit requests per Window per key.
// Exceeded requests receive 429 RATE_LIMITED with a Retry-After header.
func RateLimitMiddleware(cfg RateLimitConfig) gin.HandlerFunc {
	limiter := ratelimit.NewFixedWindow(ratelimit.Config{
		Limit:      cfg.Limit,
		Window:     cfg.Window,
		MaxBuckets: cfg.MaxBuckets,
	})
	keyFn := cfg.KeyFunc
	if keyFn == nil {
		keyFn = func(c *gin.Context) string {
			return c.ClientIP()
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	limitHeader := strconv.Itoa(limiter.Limit())

	return func(c *gin.Context) {
		key := keyFn(c)
		if key == "" {
			c.Next()
			return
		}

		allowed, retrySeconds := limiter.Allow(key, nowFn())
		if !allowed {
			c.Header("Retry-After", strconv.Itoa(retrySeconds))
			c.Header("X-RateLimit-Limit", limitHeader)
			_ = c.Error(apperr.RateLimited())
			c.Abort()
			return
		}
		c.Next()
	}
}
