package dashboard

import "context"

// ReadTxRunner executes fn inside a read-only repeatable-read transaction propagated via ctx.
type ReadTxRunner interface {
	WithinReadTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// ServiceDeps holds optional infrastructure dependencies for dashboard.Service.
type ServiceDeps struct {
	Tx ReadTxRunner
}
