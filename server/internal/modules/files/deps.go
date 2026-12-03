package files

import (
	"context"
	"log/slog"

	"tianshu/internal/shared/auditlog"
)

// TxRunner executes fn inside a database transaction propagated via ctx.
type TxRunner interface {
	WithinTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// ServiceDeps holds optional cross-cutting dependencies for files.Service.
// files is a Layer-1 foundation module and must not depend on any upstream business module.
type ServiceDeps struct {
	Tx    TxRunner
	Audit auditlog.Recorder
	Log   *slog.Logger
}
