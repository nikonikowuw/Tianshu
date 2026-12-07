package navigation

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tianshu/internal/platform/i18n"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/authctx"
)

// Handler exposes the administrative menu and user navigation endpoints.
type Handler struct {
	service *Service
	bundle  *i18n.Bundle
}

// NewHandler creates the HTTP handler for navigation.
func NewHandler(service *Service, bundle *i18n.Bundle) *Handler {
	return &Handler{service: service, bundle: bundle}
}

func (h *Handler) listMenuTree(c *gin.Context) {
	items, err := h.service.ListMenuTree(c.Request.Context())
	if err != nil {
		_ = c.Error(err)
		return
	}
	locale := i18n.LocaleFromContext(c.Request.Context())
	c.JSON(http.StatusOK, toMenuTreeResponse(items, locale, h.bundle))
}

func (h *Handler) listUserMenus(c *gin.Context) {
	identity, ok := authctx.IdentityFromContext(c.Request.Context())
	if !ok {
		_ = c.Error(apperr.Unauthorized(apperr.CodeUnauthorized))
		return
	}
	items, err := h.service.ListUserMenuTree(c.Request.Context(), identity.UserID)
	if err != nil {
		_ = c.Error(err)
		return
	}
	locale := i18n.LocaleFromContext(c.Request.Context())
	c.JSON(http.StatusOK, toMenuTreeResponse(items, locale, h.bundle))
}

func (h *Handler) createMenu(c *gin.Context) {
	var req createMenuRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		_ = c.Error(err)
		return
	}
	parentID, err := parseOptionalUUID(req.ParentID, "parentId", ErrCodeMenuInvalidParent)
	if err != nil {
		_ = c.Error(err)
		return
	}
	visible := true
	if req.Visible != nil {
		visible = *req.Visible
	}
	var sortOrder int32
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	}

	actorID, actorUsername, meta := extractActorAndMeta(c)
	menu, err := h.service.CreateMenu(c.Request.Context(), CreateMenuInput{
		ParentID:       parentID,
		Type:           req.Type,
		Code:           req.Code,
		Title:          req.Title,
		Path:           req.Path,
		Icon:           req.Icon,
		PermissionCode: req.PermissionCode,
		SortOrder:      sortOrder,
		Visible:        visible,
		Status:         req.Status,
		ActorID:        actorID,
		ActorUsername:  actorUsername,
		Meta:           meta,
	})
	if err != nil {
		_ = c.Error(err)
		return
	}
	locale := i18n.LocaleFromContext(c.Request.Context())
	c.JSON(http.StatusCreated, toMenuResponse(menu, locale, h.bundle))
}

func (h *Handler) updateMenu(c *gin.Context) {
	menuID, err := parseUUIDParam(c)
	if err != nil {
		_ = c.Error(err)
		return
	}
	var req updateMenuRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		_ = c.Error(err)
		return
	}

	var (
		parentID    *uuid.UUID
		clearParent bool
	)
	if req.ParentID.Set {
		if req.ParentID.Value == nil || strings.TrimSpace(*req.ParentID.Value) == "" {
			clearParent = true
		} else {
			parsed, pErr := parseOptionalUUID(req.ParentID.Value, "parentId", ErrCodeMenuInvalidParent)
			if pErr != nil {
				_ = c.Error(pErr)
				return
			}
			parentID = parsed
		}
	}

	actorID, actorUsername, meta := extractActorAndMeta(c)
	menu, err := h.service.UpdateMenu(c.Request.Context(), UpdateMenuInput{
		MenuID:         menuID,
		ParentID:       parentID,
		ClearParent:    clearParent,
		Code:           req.Code,
		Type:           req.Type,
		Title:          req.Title,
		Path:           req.Path,
		Icon:           req.Icon,
		PermissionCode: req.PermissionCode,
		SortOrder:      req.SortOrder,
		Visible:        req.Visible,
		Status:         req.Status,
		ActorID:        actorID,
		ActorUsername:  actorUsername,
		Meta:           meta,
	})
	if err != nil {
		_ = c.Error(err)
		return
	}
	locale := i18n.LocaleFromContext(c.Request.Context())
	c.JSON(http.StatusOK, toMenuResponse(menu, locale, h.bundle))
}

func (h *Handler) reorderMenus(c *gin.Context) {
	var req reorderMenusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		_ = c.Error(err)
		return
	}
	items, err := req.toInputItems()
	if err != nil {
		_ = c.Error(err)
		return
	}
	actorID, actorUsername, meta := extractActorAndMeta(c)
	tree, err := h.service.ReorderMenus(c.Request.Context(), ReorderMenusInput{
		Items:         items,
		ActorID:       actorID,
		ActorUsername: actorUsername,
		Meta:          meta,
	})
	if err != nil {
		_ = c.Error(err)
		return
	}
	locale := i18n.LocaleFromContext(c.Request.Context())
	c.JSON(http.StatusOK, toMenuTreeResponse(tree, locale, h.bundle))
}

func (h *Handler) deleteMenu(c *gin.Context) {
	menuID, err := parseUUIDParam(c)
	if err != nil {
		_ = c.Error(err)
		return
	}
	actorID, actorUsername, meta := extractActorAndMeta(c)
	if err := h.service.DeleteMenu(c.Request.Context(), DeleteMenuInput{
		MenuID:        menuID,
		ActorID:       actorID,
		ActorUsername: actorUsername,
		Meta:          meta,
	}); err != nil {
		_ = c.Error(err)
		return
	}
	c.Status(http.StatusNoContent)
}
