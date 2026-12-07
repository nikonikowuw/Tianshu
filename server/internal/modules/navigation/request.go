package navigation

import (
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/authctx"
	"tianshu/internal/shared/query"
)

type createMenuRequest struct {
	ParentID       *string `json:"parentId"`
	Type           string  `json:"type" binding:"required,oneof=directory menu button"`
	Code           string  `json:"code" binding:"required,min=2,max=64"`
	Title          string  `json:"title" binding:"required,min=1,max=100"`
	Path           string  `json:"path" binding:"omitempty,max=255"`
	Icon           string  `json:"icon" binding:"omitempty,max=64"`
	PermissionCode string  `json:"permissionCode" binding:"omitempty,max=100"`
	SortOrder      *int32  `json:"sortOrder"`
	Visible        *bool   `json:"visible"`
	Status         string  `json:"status" binding:"omitempty,oneof=active disabled"`
}

type updateMenuRequest struct {
	ParentID query.OptionalNullableString `json:"parentId"`
	// Code is immutable after creation; bound here only so client attempts to change it trigger a clear validation/conflict error.
	Code           *string `json:"code" binding:"omitempty,max=64"`
	Type           *string `json:"type" binding:"omitempty,oneof=directory menu button"`
	Title          *string `json:"title" binding:"omitempty,max=100"`
	Path           *string `json:"path" binding:"omitempty,max=255"`
	Icon           *string `json:"icon" binding:"omitempty,max=64"`
	PermissionCode *string `json:"permissionCode" binding:"omitempty,max=100"`
	SortOrder      *int32  `json:"sortOrder"`
	Visible        *bool   `json:"visible"`
	Status         *string `json:"status" binding:"omitempty,oneof=active disabled"`
}

type reorderMenuItemRequest struct {
	ID        string  `json:"id" binding:"required"`
	ParentID  *string `json:"parentId"`
	SortOrder int32   `json:"sortOrder"`
}

type reorderMenusRequest struct {
	Items []reorderMenuItemRequest `json:"items" binding:"required,min=1,max=500"`
}

func (r reorderMenusRequest) toInputItems() ([]ReorderMenuItem, error) {
	out := make([]ReorderMenuItem, 0, len(r.Items))
	var fieldErrs []apperr.FieldError
	for idx, it := range r.Items {
		id, err := uuid.Parse(strings.TrimSpace(it.ID))
		if err != nil || id == uuid.Nil {
			fieldErrs = append(fieldErrs, apperr.FieldError{
				Field:   fmt.Sprintf("items[%d].id", idx),
				Message: apperr.FieldUUID,
			})
			continue
		}
		parentID, err := parseOptionalUUID(it.ParentID, fmt.Sprintf("items[%d].parentId", idx), ErrCodeMenuInvalidParent)
		if err != nil {
			if appErr, ok := apperr.As(err); ok {
				fieldErrs = append(fieldErrs, appErr.Fields...)
			}
			continue
		}
		out = append(out, ReorderMenuItem{
			ID:        id,
			ParentID:  parentID,
			SortOrder: it.SortOrder,
		})
	}
	if len(fieldErrs) > 0 {
		return nil, apperr.Validation(fieldErrs)
	}
	return out, nil
}

func parseOptionalUUID(raw *string, field, errCode string) (*uuid.UUID, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	parsed, err := uuid.Parse(strings.TrimSpace(*raw))
	if err != nil || parsed == uuid.Nil {
		return nil, apperr.Validation([]apperr.FieldError{{
			Field:   field,
			Message: errCode,
		}})
	}
	return &parsed, nil
}

func parseUUIDParam(c *gin.Context) (uuid.UUID, error) {
	raw := strings.TrimSpace(c.Param("id"))
	parsed, err := uuid.Parse(raw)
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, apperr.Validation([]apperr.FieldError{{
			Field:   "id",
			Message: apperr.FieldUUID,
		}})
	}
	return parsed, nil
}

func extractActorAndMeta(c *gin.Context) (*uuid.UUID, string, RequestMeta) {
	var (
		actorID       *uuid.UUID
		actorUsername string
	)
	if identity, ok := authctx.IdentityFromContext(c.Request.Context()); ok {
		id := identity.UserID
		actorID = &id
		actorUsername = identity.Username
	}
	return actorID, actorUsername, RequestMeta{
		IPAddress: c.ClientIP(),
		UserAgent: c.Request.UserAgent(),
	}
}
