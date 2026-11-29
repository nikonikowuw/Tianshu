package identity

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"

	"tianshu/internal/shared/auditlog"
)

// ErrInvalidAvatarFile indicates the requested avatar file does not exist, is not ready,
// is not an avatar image, or is not owned by the caller.
var ErrInvalidAvatarFile = errors.New("identity: invalid avatar file")

// PasswordHasher hashes and verifies user passwords.
type PasswordHasher interface {
	Hash(password string) (string, error)
	Verify(password, encodedHash string) (matched bool, needsRehash bool, err error)
}

// RoleRef is the lightweight role summary consumed by identity without importing access.
type RoleRef struct {
	ID       uuid.UUID
	Code     string
	Name     string
	NameKey  string
	IsSystem bool
}

// RoleManager abstracts role lookups and user-role assignments owned by the access module.
type RoleManager interface {
	ResolveRoles(ctx context.Context, ids []uuid.UUID) ([]RoleRef, error)
	ListRolesByUserIDs(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID][]RoleRef, error)
	ListUserIDsByRoleIDs(ctx context.Context, roleIDs []uuid.UUID) ([]uuid.UUID, error)
	ListUserIDsByRoleCode(ctx context.Context, code string) ([]uuid.UUID, error)
	ReplaceUserRoles(ctx context.Context, userID uuid.UUID, roleIDs []uuid.UUID) error
}

// SessionManager validates and revokes user sessions owned by the auth module.
type SessionManager interface {
	RevokeAllUserSessions(ctx context.Context, userID uuid.UUID) error
	IsSessionActive(ctx context.Context, userID, sessionID uuid.UUID) (bool, error)
	LockActiveSessionForShare(ctx context.Context, userID, sessionID uuid.UUID) (bool, error)
	RevokeOtherUserSessions(ctx context.Context, userID, keepSessionID uuid.UUID) (int64, error)
}

// AvatarFileManager validates/locks avatar files and mints short-lived inline URLs owned by the files module.
type AvatarFileManager interface {
	ValidateAndLockAvatarFile(ctx context.Context, fileID, ownerID uuid.UUID) error
	SignAvatarURL(ctx context.Context, fileID uuid.UUID) (string, error)
}

// TxRunner executes fn inside a database transaction propagated via ctx.
type TxRunner interface {
	WithinTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// ServiceDeps holds cross-cutting dependencies for identity.Service.
// Tx defaults to database.NewTxManager(pool) when pool is non-nil.
type ServiceDeps struct {
	Tx       TxRunner
	Roles    RoleManager
	Sessions SessionManager
	Files    AvatarFileManager
	Audit    auditlog.Recorder
	Log      *slog.Logger
}
