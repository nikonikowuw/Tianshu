package files

import (
	"time"

	"github.com/gin-gonic/gin"

	"tianshu/internal/platform/httpserver"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/authctx"
)

const uploadRateLimitPerMinute = 20

// RoutePermissions bundles per-action permission middleware for the files HTTP routes.
type RoutePermissions struct {
	RequireRead         gin.HandlerFunc
	RequireUpload       gin.HandlerFunc
	RequireDelete       gin.HandlerFunc
	RequireActiveCaller gin.HandlerFunc
}

// RegisterPublicRoutes mounts HMAC-signed content delivery endpoints under rg (no Bearer token required).
func (h *Handler) RegisterPublicRoutes(rg *gin.RouterGroup) {
	rg.GET("/files/signed/:token", h.signedContent)
}

// RegisterRoutes mounts authenticated file management endpoints under rg.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup, perms RoutePermissions) {
	uploadRateLimit := h.limiter.Middleware(httpserver.RateLimitConfig{
		Name:   "files-upload",
		Limit:  h.svc.uploadRateLimit(),
		Window: time.Minute,
		KeyFunc: func(c *gin.Context) string {
			if id, ok := authctx.IdentityFromContext(c.Request.Context()); ok {
				return "upload:" + id.UserID.String()
			}
			return "upload-ip:" + c.ClientIP()
		},
	})

	active := ensureActiveGuard(perms.RequireActiveCaller)

	g := rg.Group("/files")
	g.GET("/config", h.uploadPolicy)
	g.GET("", ensurePermGuard(perms.RequireRead), h.list)
	g.POST("", ensurePermGuard(perms.RequireUpload), uploadRateLimit, active, h.upload)
	g.POST("/avatar", uploadRateLimit, active, h.uploadAvatar)
	g.GET("/:id", ensurePermGuard(perms.RequireRead), h.get)
	g.GET("/:id/content", ensurePermGuard(perms.RequireRead), h.content)
	g.POST("/:id/signed-url", ensurePermGuard(perms.RequireRead), h.createSignedURL)
	g.DELETE("/:id", ensurePermGuard(perms.RequireDelete), active, h.deleteFile)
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

func ensureActiveGuard(fn gin.HandlerFunc) gin.HandlerFunc {
	if fn != nil {
		return fn
	}
	return func(c *gin.Context) {
		_ = c.Error(apperr.Unauthorized(apperr.CodeUnauthorized))
		c.Abort()
	}
}
