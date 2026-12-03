package account

import (
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/authctx"
	"tianshu/internal/shared/pagination"
	"tianshu/internal/shared/query"
)

const (
	maxSearchQueryRunes    = 100
	maxMultiFilterItems    = 20
	maxMultiFilterRawItems = 100
)

type loginRequest struct {
	Identifier string `json:"identifier" binding:"required,min=1,max=255"`
	Password   string `json:"password" binding:"required,min=1,max=128"`
}

type createUserRequest struct {
	Username    string   `json:"username" binding:"required,min=3,max=64"`
	Email       string   `json:"email" binding:"required,email,max=255"`
	DisplayName string   `json:"displayName" binding:"omitempty,max=100"`
	Password    string   `json:"password" binding:"required,min=8,max=128"`
	Status      string   `json:"status" binding:"omitempty,oneof=active disabled"`
	RoleIDs     []string `json:"roleIds"`
}

type updateUserRequest struct {
	Email       *string   `json:"email" binding:"omitempty,email,max=255"`
	DisplayName *string   `json:"displayName" binding:"omitempty,max=100"`
	Status      *string   `json:"status" binding:"omitempty,oneof=active disabled"`
	Password    *string   `json:"password" binding:"omitempty,min=8,max=128"`
	RoleIDs     *[]string `json:"roleIds"`
}

type updateProfileRequest struct {
	Email        *string                      `json:"email" binding:"omitempty,email,max=255"`
	DisplayName  *string                      `json:"displayName" binding:"omitempty,max=100"`
	AvatarFileID query.OptionalNullableString `json:"avatarFileId"`
}

type changePasswordRequest struct {
	CurrentPassword     string `json:"currentPassword" binding:"required,max=128"`
	NewPassword         string `json:"newPassword" binding:"required,min=8,max=128"`
	RevokeOtherSessions *bool  `json:"revokeOtherSessions"`
}

func bindListUsersRequest(c *gin.Context) (UserListFilter, error) {
	var fieldErrs []apperr.FieldError

	page, pageSize, pageErrs := query.ParsePagination(c.Query("page"), c.Query("pageSize"), query.PaginationCodes{
		InvalidPage:     ErrCodeInvalidPage,
		InvalidPageSize: ErrCodeInvalidPageSize,
	})
	fieldErrs = append(fieldErrs, pageErrs...)

	q, qErr := parseListSearchQuery(c.Query("q"))
	if qErr != nil {
		fieldErrs = append(fieldErrs, *qErr)
	}
	statuses, statusErr := parseStatusQuery(c.QueryArray("status"))
	if statusErr != nil {
		fieldErrs = append(fieldErrs, *statusErr)
	}
	roleIDs, roleErr := parseRoleIDQuery(c.QueryArray("roleId"))
	if roleErr != nil {
		fieldErrs = append(fieldErrs, *roleErr)
	}
	sortBy, order, sortErrs := parseListSortOrder(c)
	fieldErrs = append(fieldErrs, sortErrs...)

	if len(fieldErrs) > 0 {
		return UserListFilter{}, apperr.Validation(fieldErrs)
	}
	return UserListFilter{
		Pagination: pagination.Normalize(page, pageSize),
		Q:          q,
		Statuses:   statuses,
		RoleIDs:    roleIDs,
		Sort:       sortBy,
		Order:      order,
	}, nil
}

func parseListSearchQuery(raw string) (string, *apperr.FieldError) {
	q := strings.TrimSpace(raw)
	if !query.IsValidText(q) {
		return "", &apperr.FieldError{Field: "q", Message: apperr.FieldDefault}
	}
	if utf8.RuneCountInString(q) > maxSearchQueryRunes {
		return "", &apperr.FieldError{Field: "q", Message: ErrCodeQueryTooLong}
	}
	return q, nil
}

func parseListSortOrder(c *gin.Context) (string, string, []apperr.FieldError) {
	var fieldErrs []apperr.FieldError
	sortBy := strings.TrimSpace(c.Query("sort"))
	if sortBy != "" && !isAllowedUserSort(sortBy) {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "sort", Message: apperr.FieldOneOf})
	}
	order := strings.ToLower(strings.TrimSpace(c.Query("order")))
	if order != "" && order != "asc" && order != "desc" {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "order", Message: apperr.FieldOneOf})
	}
	return sortBy, order, fieldErrs
}

func parseStatusQuery(raw []string) ([]string, *apperr.FieldError) {
	if len(raw) > maxMultiFilterRawItems {
		return nil, &apperr.FieldError{Field: "status", Message: ErrCodeInvalidStatus}
	}
	seen := make(map[string]struct{}, min(len(raw), maxMultiFilterItems))
	statuses := make([]string, 0, min(len(raw), maxMultiFilterItems))
	for _, item := range raw {
		st := strings.TrimSpace(item)
		if st == "" {
			continue
		}
		if st != StatusActive && st != StatusDisabled {
			return nil, &apperr.FieldError{Field: "status", Message: ErrCodeInvalidStatus}
		}
		if _, exists := seen[st]; exists {
			continue
		}
		seen[st] = struct{}{}
		statuses = append(statuses, st)
	}
	return statuses, nil
}

func parseRoleIDQuery(raw []string) ([]uuid.UUID, *apperr.FieldError) {
	if len(raw) > maxMultiFilterRawItems {
		return nil, &apperr.FieldError{Field: "roleId", Message: ErrCodeTooManyRoleFilters}
	}
	seen := make(map[uuid.UUID]struct{}, min(len(raw), maxMultiFilterItems))
	roleIDs := make([]uuid.UUID, 0, min(len(raw), maxMultiFilterItems))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		parsed, err := uuid.Parse(trimmed)
		if err != nil || parsed == uuid.Nil {
			return nil, &apperr.FieldError{Field: "roleId", Message: apperr.FieldUUID}
		}
		if _, exists := seen[parsed]; exists {
			continue
		}
		if len(roleIDs) >= maxMultiFilterItems {
			return nil, &apperr.FieldError{Field: "roleId", Message: ErrCodeTooManyRoleFilters}
		}
		seen[parsed] = struct{}{}
		roleIDs = append(roleIDs, parsed)
	}
	return roleIDs, nil
}

func parseIDParam(c *gin.Context) (uuid.UUID, error) {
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

func parseRoleIDStrings(raw []string) ([]uuid.UUID, error) {
	ids := make([]uuid.UUID, 0, len(raw))
	for _, item := range raw {
		parsed, err := uuid.Parse(strings.TrimSpace(item))
		if err != nil || parsed == uuid.Nil {
			return nil, apperr.Validation([]apperr.FieldError{{
				Field:   "roleIds",
				Message: ErrCodeInvalidRole,
			}})
		}
		ids = append(ids, parsed)
	}
	return ids, nil
}

func extractAuthIdentityAndMeta(c *gin.Context) (authctx.Identity, RequestMeta, bool) {
	identity, ok := authctx.IdentityFromContext(c.Request.Context())
	return identity, RequestMeta{
		IPAddress: c.ClientIP(),
		UserAgent: c.Request.UserAgent(),
	}, ok
}

func parseOptionalAvatarFileID(opt query.OptionalNullableString) (*uuid.UUID, bool, error) {
	if !opt.Set {
		return nil, false, nil
	}
	if opt.Value == nil || strings.TrimSpace(*opt.Value) == "" {
		return nil, true, nil
	}
	parsed, err := uuid.Parse(strings.TrimSpace(*opt.Value))
	if err != nil || parsed == uuid.Nil {
		return nil, false, apperr.Validation([]apperr.FieldError{{
			Field:   "avatarFileId",
			Message: ErrCodeProfileInvalidAvatar,
		}})
	}
	return &parsed, false, nil
}
