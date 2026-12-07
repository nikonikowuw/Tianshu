package access

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/authctx"
	"tianshu/internal/shared/pagination"
	"tianshu/internal/shared/query"
)

const maxRoleQueryRunes = 100

type createRoleRequest struct {
	Code        string   `json:"code" binding:"required,min=2,max=64"`
	Name        string   `json:"name" binding:"required,min=1,max=100"`
	Description string   `json:"description" binding:"omitempty,max=500"`
	Permissions []string `json:"permissions" binding:"omitempty,max=200,dive,max=100"`
}

type updateRoleRequest struct {
	Name        *string   `json:"name" binding:"omitempty,min=1,max=100"`
	Description *string   `json:"description" binding:"omitempty,max=500"`
	Permissions *[]string `json:"permissions" binding:"omitempty,max=200,dive,max=100"`
}

func bindListRolesRequest(c *gin.Context) (RoleListFilter, error) {
	page, pageSize, isSystem, fieldErrs := parseRoleQueryParams(c)

	trimmedQ := strings.TrimSpace(c.Query("q"))
	if !query.IsValidText(trimmedQ) || utf8.RuneCountInString(trimmedQ) > maxRoleQueryRunes {
		fieldErrs = append(fieldErrs, apperr.FieldError{
			Field:   "q",
			Message: apperr.FieldDefault,
		})
	}

	sortVal := strings.TrimSpace(c.Query("sort"))
	if sortVal != "" && normalizeRoleSort(sortVal) == "" {
		fieldErrs = append(fieldErrs, apperr.FieldError{
			Field:   "sort",
			Message: apperr.FieldOneOf,
		})
	}

	orderVal := strings.ToLower(strings.TrimSpace(c.Query("order")))
	if orderVal != "" && orderVal != "asc" && orderVal != "desc" {
		fieldErrs = append(fieldErrs, apperr.FieldError{
			Field:   "order",
			Message: apperr.FieldOneOf,
		})
	}

	if len(fieldErrs) > 0 {
		return RoleListFilter{}, apperr.Validation(fieldErrs)
	}

	return RoleListFilter{
		Pagination: pagination.Normalize(page, pageSize),
		Q:          trimmedQ,
		IsSystem:   isSystem,
		Sort:       sortVal,
		Order:      orderVal,
	}, nil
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

func parseRoleQueryParams(c *gin.Context) (int, int, *bool, []apperr.FieldError) {
	page, pageSize, errs := query.ParsePagination(c.Query("page"), c.Query("pageSize"), query.PaginationCodes{
		InvalidNumber:   ErrCodeInvalidNumber,
		InvalidPage:     apperr.FieldDefault,
		InvalidPageSize: apperr.FieldDefault,
	})
	var isSystem *bool
	if raw, exists := c.GetQuery("isSystem"); exists {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			parsed, err := parseStrictBool(trimmed)
			if err != nil {
				errs = append(errs, apperr.FieldError{
					Field:   "isSystem",
					Message: ErrCodeInvalidBool,
				})
			} else {
				isSystem = &parsed
			}
		}
	}
	return page, pageSize, isSystem, errs
}

func parseStrictBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, strconv.ErrSyntax
	}
}
