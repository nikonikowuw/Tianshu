package navigation

import (
	"github.com/gin-gonic/gin"

	"tianshu/internal/shared/apperr"
)

// RoutePermissions holds authorization and active-caller guards for menu routes.
type RoutePermissions struct {
	RequireRead         gin.HandlerFunc // menus:read || roles:read
	RequireCreate       gin.HandlerFunc // menus:create
	RequireUpdate       gin.HandlerFunc // menus:update
	RequireDelete       gin.HandlerFunc // menus:delete
	RequireActiveCaller gin.HandlerFunc // active account and unrevoked session for writes
}

// RegisterRoutes mounts menu endpoints under an authenticated route group.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup, perms RoutePermissions) {
	active := ensureActiveGuard(perms.RequireActiveCaller)

	rg.GET("/menus/user", h.listUserMenus)
	rg.GET("/menus/tree", ensureGuard(perms.RequireRead), h.listMenuTree)
	rg.POST("/menus", ensureGuard(perms.RequireCreate), active, h.createMenu)
	rg.PUT("/menus/reorder", ensureGuard(perms.RequireUpdate), active, h.reorderMenus)
	rg.PATCH("/menus/:id", ensureGuard(perms.RequireUpdate), active, h.updateMenu)
	rg.DELETE("/menus/:id", ensureGuard(perms.RequireDelete), active, h.deleteMenu)
}

func ensureGuard(fn gin.HandlerFunc) gin.HandlerFunc {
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
