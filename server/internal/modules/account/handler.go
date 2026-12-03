package account

import (
	"slices"

	"tianshu/internal/platform/httpserver"
	"tianshu/internal/platform/i18n"
)

const (
	refreshCookieName                = "tianshu_refresh_token"
	passwordChangeRateLimitPerMinute = 5
)

// HandlerOptions configures optional account HTTP transport behavior.
type HandlerOptions struct {
	AllowedOrigins          []string
	CookiePath              string
	PasswordChangeRateLimit int
	// RateLimiter backs per-IP auth and per-user password change limits; nil uses private in-process counters.
	RateLimiter *httpserver.RateLimiter
}

// Handler exposes HTTP endpoints for authentication, sessions, user management, and self-service profile settings.
type Handler struct {
	service                 *Service
	i18n                    *i18n.Bundle
	allowedOrigins          []string
	cookiePath              string
	passwordChangeRateLimit int
	limiter                 *httpserver.RateLimiter
}

// NewHandler creates an account Handler wired with service, i18n bundle, and transport options.
func NewHandler(service *Service, bundle *i18n.Bundle, opts ...HandlerOptions) *Handler {
	h := &Handler{
		service:                 service,
		i18n:                    bundle,
		passwordChangeRateLimit: passwordChangeRateLimitPerMinute,
	}
	if len(opts) > 0 {
		opt := opts[0]
		h.allowedOrigins = slices.Clone(opt.AllowedOrigins)
		h.cookiePath = opt.CookiePath
		if opt.PasswordChangeRateLimit > 0 {
			h.passwordChangeRateLimit = opt.PasswordChangeRateLimit
		}
		h.limiter = opt.RateLimiter
	}
	return h
}
