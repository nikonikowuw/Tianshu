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

// ServiceDeps supplies shared infrastructure and read-only access capabilities.
type ServiceDeps struct {
	Tx               TxRunner
	Audit            auditlog.Recorder
	I18n             *i18n.Bundle
	Log              *slog.Logger
	PermissionCodes  func(context.Context, uuid.UUID) ([]string, error)
	IsPermissionCode func(string) bool
}
