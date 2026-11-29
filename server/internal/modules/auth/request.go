package auth

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
	"tianshu/internal/shared/authctx"
)

type loginRequest struct {
	Identifier string `json:"identifier" binding:"required,min=1,max=255"`
	Password   string `json:"password" binding:"required,min=1,max=128"`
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

func extractAuthIdentityAndMeta(c *gin.Context) (authctx.Identity, auditlog.RequestMeta, bool) {
	identity, ok := authctx.IdentityFromContext(c.Request.Context())
	return identity, auditlog.RequestMeta{
		IPAddress: c.ClientIP(),
		UserAgent: c.Request.UserAgent(),
	}, ok
}
