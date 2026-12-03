package auth

import (
	"time"

	"github.com/gin-gonic/gin"

	"tianshu/internal/platform/httpserver"
)

// RegisterPublicRoutes mounts public login, refresh, and logout endpoints under rg.
func (h *Handler) RegisterPublicRoutes(rg *gin.RouterGroup) {
	sameOrigin := requireSameOrigin(h.allowedOrigins, h.service.cookieSecure())
	g := rg.Group("/auth")
	g.POST("/login",
		h.limiter.Middleware(httpserver.RateLimitConfig{
			Name:   "auth-login",
			Limit:  h.service.loginRateLimit(),
			Window: time.Minute,
		}),
		h.login,
	)
	g.POST("/refresh",
		sameOrigin,
		h.limiter.Middleware(httpserver.RateLimitConfig{
			Name:   "auth-refresh",
			Limit:  h.service.refreshRateLimit(),
			Window: time.Minute,
		}),
		h.refresh,
	)
	g.POST("/logout",
		sameOrigin,
		h.limiter.Middleware(httpserver.RateLimitConfig{
			Name:   "auth-logout",
			Limit:  h.service.logoutRateLimit(),
			Window: time.Minute,
		}),
		h.logout,
	)
}

// RegisterRoutes mounts authenticated auth and session endpoints under an already-authenticated group.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.GET("/auth/me", h.me)

	sessions := rg.Group("/profile/sessions")
	sessions.GET("", h.listProfileSessions)
	sessions.DELETE("", h.revokeOtherProfileSessions)
	sessions.DELETE("/:id", h.revokeProfileSession)
}
