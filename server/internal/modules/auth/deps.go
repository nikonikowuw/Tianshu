package auth

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/security"
	"tianshu/internal/shared/auditlog"
)

// UserCredentials holds internal credential fields supplied by the identity adapter.
type UserCredentials struct {
	User         User
	PasswordHash string
}

// UserAccess holds resolved roles and permissions supplied by the access adapter.
type UserAccess struct {
	Roles       []string
	Permissions []string
}

// CompleteLoginInput carries parameters for atomically verifying active user state,
// optionally upgrading a matching password hash, and updating last_login_at inside a login transaction.
type CompleteLoginInput struct {
	UserID               uuid.UUID
	ExpectedPasswordHash string
	UpgradedPasswordHash string
}

// IdentityProvider is the minimal dependency on identity.Service, wired via internal/app adapter.
type IdentityProvider interface {
	GetAuthCredentials(ctx context.Context, identifier string) (UserCredentials, error)
	GetByID(ctx context.Context, userID uuid.UUID) (User, error)
	CompleteLogin(ctx context.Context, input CompleteLoginInput) error
}

// AccessProvider is the minimal dependency on access.Service, wired via internal/app adapter.
type AccessProvider interface {
	GetUserAccess(ctx context.Context, userID uuid.UUID) (UserAccess, error)
}

// PasswordVerifier abstracts Argon2id password verification, hashing, and timing-equalization.
type PasswordVerifier interface {
	Hash(password string) (string, error)
	Verify(password, encodedHash string) (matched bool, needsRehash bool, err error)
	VerifyDummy(password string)
}

// TxRunner executes fn inside a database transaction propagated via ctx.
type TxRunner interface {
	WithinTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// AvatarURLSigner mints short-lived inline signed URLs for user avatars without coupling auth to files.
type AvatarURLSigner interface {
	SignAvatarURL(ctx context.Context, fileID uuid.UUID) (string, error)
}

// ServiceDeps groups external collaborators injected into auth.Service at construction time.
type ServiceDeps struct {
	Identity IdentityProvider
	Access   AccessProvider
	Sessions *SessionRegistry // shared session registry; nil builds one from the Service's own store
	Hasher   PasswordVerifier
	JWT      *security.JWTManager
	Tx       TxRunner
	Cache    cache.Cache
	// ProbeCache counts logins with unknown identifiers; keep it separate from Cache in memory mode.
	ProbeCache   cache.Cache
	Audit        auditlog.Recorder
	AvatarSigner AvatarURLSigner
	Log          *slog.Logger
}
