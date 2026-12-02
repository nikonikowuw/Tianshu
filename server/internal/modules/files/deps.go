package files

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"tianshu/internal/shared/auditlog"
)

// TxRunner executes fn inside a database transaction propagated via ctx.
type TxRunner interface {
	WithinTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// ActorResolver resolves user usernames in batch without importing the identity module.
type ActorResolver interface {
	ListUsernamesByIDs(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID]string, error)
}

// AvatarRefChecker verifies whether a file is still referenced by active user avatars.
type AvatarRefChecker interface {
	IsAvatarFileInUse(ctx context.Context, fileID uuid.UUID) (bool, error)
}

// ServiceDeps holds optional cross-cutting dependencies for files.Service.
type ServiceDeps struct {
	Tx        TxRunner
	Actors    ActorResolver
	AvatarRef AvatarRefChecker
	Avatars   *AvatarGateway // shared avatar gateway; nil builds one from the Service's own store and config
	Audit     auditlog.Recorder
	Log       *slog.Logger
}
