package access

import (
	"context"
	"log/slog"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/i18n"
	"tianshu/internal/shared/auditlog"
)

// TxRunner executes fn inside a database transaction propagated via ctx.
type TxRunner interface {
	WithinTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// ServiceDeps holds optional cross-cutting dependencies for access.Service.
type ServiceDeps struct {
	Tx    TxRunner
	Cache cache.Cache
	I18n  *i18n.Bundle
	Audit auditlog.Recorder
	Log   *slog.Logger
}
