package app

import (
	"context"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tianshu/internal/modules/access"
	"tianshu/internal/modules/account"
	"tianshu/internal/modules/files"
	"tianshu/internal/modules/navigation"
	"tianshu/internal/platform/httpserver"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/authctx"
	"tianshu/internal/webui"
)

const dbReadinessTimeout = 2 * time.Second

func (a *App) registerRoutes() {
	checks := map[string]httpserver.ReadinessCheck{}
	if a.db != nil {
		checks["postgres"] = func(ctx context.Context) error {
			pingCtx, cancel := context.WithTimeout(ctx, dbReadinessTimeout)
			defer cancel()
			return a.db.Ping(pingCtx)
		}
	}
	// Redis is advisory: during an outage rate limiting fails open and permission checks fall back to
	// PostgreSQL, so draining every replica (they share one Redis) would turn degradation into an outage.
	advisory := map[string]httpserver.ReadinessCheck{}
	if pinger, ok := a.caches.data.(interface{ Ping(context.Context) error }); ok {
		advisory["redis"] = func(ctx context.Context) error {
			pingCtx, cancel := context.WithTimeout(ctx, dbReadinessTimeout)
			defer cancel()
			return pinger.Ping(pingCtx)
		}
	}
	httpserver.RegisterHealthRoutesWithAdvisory(a.engine, checks, advisory)

	apiV1 := a.engine.Group(apiV1Prefix)
	if a.cfg.Server.MaxRequestBodyBytes > 0 {
		apiV1.Use(maxRequestBodyMiddleware(
			a.cfg.Server.MaxRequestBodyBytes,
			multipartUploadFullPaths()...,
		))
	}

	publicV1 := apiV1.Group("")
	if a.cfg.Server.APIRateLimit > 0 {
		publicV1.Use(a.rateLimiter.Middleware(httpserver.RateLimitConfig{
			Name:   "api-public",
			Limit:  a.cfg.Server.APIRateLimit,
			Window: time.Minute,
			KeyFunc: func(c *gin.Context) string {
				return "api-ip:" + c.ClientIP()
			},
		}))
	}
	if a.setupHandler != nil {
		a.setupHandler.RegisterPublicRoutes(publicV1)
	}
	if a.filesHandler != nil {
		a.filesHandler.RegisterPublicRoutes(publicV1)
	}
	if a.accountHandler != nil {
		a.accountHandler.RegisterPublicRoutes(publicV1)
	}

	if a.jwt != nil {
		authedV1 := apiV1.Group("")
		authedV1.Use(account.RequireAuth(a.jwt))
		if a.cfg.Server.APIRateLimit > 0 {
			authedV1.Use(a.rateLimiter.Middleware(httpserver.RateLimitConfig{
				Name:   "api-authed",
				Limit:  a.cfg.Server.APIRateLimit,
				Window: time.Minute,
				KeyFunc: func(c *gin.Context) string {
					if id, ok := authctx.IdentityFromContext(c.Request.Context()); ok {
						return "api-user:" + id.UserID.String()
					}
					return "api-ip:" + c.ClientIP()
				},
			}))
		}
		if a.accountHandler != nil && a.permissions != nil {
			a.accountHandler.RegisterRoutes(authedV1, account.RoutePermissions{
				RequireRead:   access.RequirePermission(a.permissions, access.PermUsersRead),
				RequireCreate: access.RequirePermission(a.permissions, access.PermUsersCreate),
				RequireUpdate: access.RequirePermission(a.permissions, access.PermUsersUpdate),
				RequireDelete: access.RequirePermission(a.permissions, access.PermUsersDelete),
			})
		}
		if a.accessHandler != nil && a.permissions != nil && a.activeCaller != nil {
			a.accessHandler.RegisterRoutes(authedV1, access.RoutePermissions{
				RequireRead:         access.RequirePermission(a.permissions, access.PermRolesRead),
				RequireOptions:      access.RequireAnyPermission(a.permissions, access.PermUsersRead, access.PermRolesRead),
				RequireCreate:       access.RequirePermission(a.permissions, access.PermRolesCreate),
				RequireUpdate:       access.RequirePermission(a.permissions, access.PermRolesUpdate),
				RequireDelete:       access.RequirePermission(a.permissions, access.PermRolesDelete),
				RequireActiveCaller: account.RequireActiveCaller(a.activeCaller),
			})
		}
		if a.navigationHandler != nil && a.permissions != nil && a.activeCaller != nil {
			a.navigationHandler.RegisterRoutes(authedV1, navigation.RoutePermissions{
				RequireRead:         access.RequireAnyPermission(a.permissions, access.PermMenusRead, access.PermRolesRead),
				RequireCreate:       access.RequirePermission(a.permissions, access.PermMenusCreate),
				RequireUpdate:       access.RequirePermission(a.permissions, access.PermMenusUpdate),
				RequireDelete:       access.RequirePermission(a.permissions, access.PermMenusDelete),
				RequireActiveCaller: account.RequireActiveCaller(a.activeCaller),
			})
		}
		if a.auditHandler != nil && a.permissions != nil {
			a.auditHandler.RegisterRoutes(
				authedV1,
				access.RequirePermission(a.permissions, access.PermAuditRead),
			)
		}
		if a.filesHandler != nil && a.permissions != nil && a.activeCaller != nil {
			a.filesHandler.RegisterRoutes(authedV1, files.RoutePermissions{
				RequireRead:         access.RequirePermission(a.permissions, access.PermFilesRead),
				RequireUpload:       access.RequirePermission(a.permissions, access.PermFilesUpload),
				RequireDelete:       access.RequirePermission(a.permissions, access.PermFilesDelete),
				RequireActiveCaller: account.RequireActiveCaller(a.activeCaller),
			})
		}
		if a.dashboardHandler != nil && a.permissions != nil {
			a.dashboardHandler.RegisterRoutes(
				authedV1,
				access.RequirePermission(a.permissions, access.PermDashboardRead),
			)
		}
	}

	spaHandler := webui.Handler()
	a.engine.NoRoute(func(c *gin.Context) {
		cleaned := path.Clean("/" + c.Request.URL.Path)
		if cleaned == "/api" || strings.HasPrefix(cleaned, "/api/") {
			_ = c.Error(apperr.NotFound(apperr.CodeNotFound))
			return
		}
		spaHandler.ServeHTTP(c.Writer, c.Request)
	})
}

func multipartUploadFullPaths() []string {
	return []string{
		apiV1Prefix + "/files",
		apiV1Prefix + "/files/avatar",
	}
}

func maxRequestBodyMiddleware(limitBytes int64, skipPaths ...string) gin.HandlerFunc {
	skipped := make(map[string]struct{}, len(skipPaths))
	for _, p := range skipPaths {
		skipped[p] = struct{}{}
	}
	return func(c *gin.Context) {
		// Multipart upload endpoints enforce dedicated MaxFileSizeBytes / MaxAvatarSizeBytes caps.
		if c.Request.Body != nil && c.Request.Body != http.NoBody {
			if _, ok := skipped[c.FullPath()]; !ok {
				c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limitBytes)
			}
		}
		c.Next()
	}
}
