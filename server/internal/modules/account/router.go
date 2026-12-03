package account

import (
	"time"

	"github.com/gin-gonic/gin"

	"tianshu/internal/platform/httpserver"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/authctx"
)

// RoutePermissions bundles per-action permission middleware for user management routes.
type RoutePermissions struct {
	RequireRead   gin.HandlerFunc
	RequireCreate gin.HandlerFunc
	RequireUpdate gin.HandlerFunc
	RequireDelete gin.HandlerFunc
}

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

// RegisterRoutes mounts authenticated account, user management, and self-service profile endpoints under rg.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup, perms RoutePermissions) {
	rg.GET("/auth/me", h.me)

	rg.GET("/users", ensurePermGuard(perms.RequireRead), h.listUsers)
	rg.GET("/users/:id", ensurePermGuard(perms.RequireRead), h.getUser)
	rg.POST("/users", ensurePermGuard(perms.RequireCreate), h.createUser)
	rg.PATCH("/users/:id", ensurePermGuard(perms.RequireUpdate), h.updateUser)
	rg.DELETE("/users/:id", ensurePermGuard(perms.RequireDelete), h.deleteUser)

	passwordRateLimit := h.limiter.Middleware(httpserver.RateLimitConfig{
		Name:   "profile-password",
		Limit:  h.passwordChangeRateLimit,
		Window: time.Minute,
		KeyFunc: func(c *gin.Context) string {
			if id, ok := authctx.IdentityFromContext(c.Request.Context()); ok {
				return "profile-pwd:" + id.UserID.String()
			}
			return "profile-pwd-ip:" + c.ClientIP()
		},
	})

	profile := rg.Group("/profile")
	profile.GET("", h.getProfile)
	profile.PATCH("", h.updateProfile)
	profile.PUT("/password", passwordRateLimit, h.changePassword)

	sessions := profile.Group("/sessions")
	sessions.GET("", h.listProfileSessions)
	sessions.DELETE("", h.revokeOtherProfileSessions)
	sessions.DELETE("/:id", h.revokeProfileSession)
}

func ensurePermGuard(fn gin.HandlerFunc) gin.HandlerFunc {
	if fn != nil {
		return fn
	}
	return func(c *gin.Context) {
		_ = c.Error(apperr.Forbidden(apperr.CodeForbidden))
		c.Abort()
	}
}
