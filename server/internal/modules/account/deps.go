package account

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/security"
	"tianshu/internal/shared/auditlog"
)

// ErrInvalidAvatarFile indicates the requested avatar asset does not exist, is not ready,
// is not an avatar image, or is not owned by the caller.
var ErrInvalidAvatarFile = errors.New("account: invalid avatar file")

// PasswordHasher hashes, verifies, and timing-equalizes passwords.
type PasswordHasher interface {
	Hash(password string) (string, error)
	Verify(password, encodedHash string) (matched bool, needsRehash bool, err error)
	VerifyDummy(password string)
}

// RoleRef is the lightweight role summary consumed by account without importing access.
type RoleRef struct {
	ID       uuid.UUID
	Code     string
	Name     string
	NameKey  string
	IsSystem bool
}

// UserAccess holds resolved role codes and permission codes supplied by the access module.
type UserAccess struct {
	Roles       []string
	Permissions []string
}

// AccessManager abstracts role/permission lookups and user-role assignments owned by the Layer-1 access module.
type AccessManager interface {
	GetUserAccess(ctx context.Context, userID uuid.UUID) (UserAccess, error)
	ResolveRoles(ctx context.Context, ids []uuid.UUID) ([]RoleRef, error)
	ListRolesByUserIDs(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID][]RoleRef, error)
	ListUserIDsByRoleIDs(ctx context.Context, roleIDs []uuid.UUID) ([]uuid.UUID, error)
	ListUserIDsByRoleCode(ctx context.Context, code string) ([]uuid.UUID, error)
	ReplaceUserRoles(ctx context.Context, userID uuid.UUID, roleIDs []uuid.UUID) error
}

// AvatarFileManager abstracts avatar validation/locking, URL signing, and cleanup owned by the Layer-1 files module.
type AvatarFileManager interface {
	ValidateAndLockAvatarFile(ctx context.Context, fileID, ownerID uuid.UUID) error
	SignAvatarURL(ctx context.Context, fileID uuid.UUID) (string, error)
	ScheduleAvatarDelete(ctx context.Context, fileID uuid.UUID) error
}

// TxRunner executes fn inside a database transaction propagated via ctx.
type TxRunner interface {
	WithinTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// ServiceDeps holds external Layer-1 and platform dependencies injected into account.Service.
type ServiceDeps struct {
	Access AccessManager
	Files  AvatarFileManager
	Hasher PasswordHasher
	JWT    *security.JWTManager
	Tx     TxRunner
	Cache  cache.Cache
	// ProbeCache counts logins with unknown identifiers; keep it separate from Cache in memory mode.
	ProbeCache cache.Cache
	Audit      auditlog.Recorder
	Log        *slog.Logger
}
