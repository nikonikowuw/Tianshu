package navigation

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"tianshu/internal/platform/i18n"
	"tianshu/internal/shared/auditlog"
)

// TxRunner executes fn with the transaction propagated through its context.
type TxRunner interface {
	WithinTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// PermissionReader exposes the effective permission codes of a user.
// navigation only reads this projection: it never grants or revokes access.
type PermissionReader interface {
	PermissionCodes(ctx context.Context, userID uuid.UUID) ([]string, error)
}

// PermissionCatalog validates whether a permission code exists in the catalog.
// It keeps navigation dependency-free while rejecting unknown menu permission codes.
type PermissionCatalog interface {
	IsPermissionCode(code string) bool
}

// PermissionCatalogFunc adapts a plain predicate to PermissionCatalog.
type PermissionCatalogFunc func(code string) bool

// IsPermissionCode reports whether the wrapped predicate accepts code.
func (f PermissionCatalogFunc) IsPermissionCode(code string) bool { return f(code) }

// ServiceDeps supplies shared infrastructure and read-only access capabilities.
type ServiceDeps struct {
	Tx          TxRunner
	Audit       auditlog.Recorder
	I18n        *i18n.Bundle
	Log         *slog.Logger
	Permissions PermissionReader
	Catalog     PermissionCatalog
}
