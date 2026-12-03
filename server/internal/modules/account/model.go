package account

import (
	"time"

	"github.com/google/uuid"

	"tianshu/internal/shared/auditlog"
	"tianshu/internal/shared/pagination"
)

// User status constants matching the PostgreSQL CHECK constraint on users.status.
const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
)

// User is the unified domain representation of a user account (never includes password_hash).
type User struct {
	ID           uuid.UUID
	Username     string
	Email        string
	DisplayName  string
	AvatarFileID *uuid.UUID
	AvatarURL    *string
	Status       string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ActorRef is a lightweight user reference for createdBy/updatedBy projections.
type ActorRef struct {
	ID       uuid.UUID
	Username string
}

// UserDetail is the full administrative projection of a user account including roles and audit actors.
type UserDetail struct {
	ID           uuid.UUID
	Username     string
	Email        string
	DisplayName  string
	AvatarFileID *uuid.UUID
	Status       string
	LastLoginAt  *time.Time
	Roles        []RoleRef
	CreatedBy    *ActorRef
	UpdatedBy    *ActorRef
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Profile is the self-service projection returned by /api/v1/profile endpoints.
type Profile struct {
	ID           uuid.UUID
	Username     string
	Email        string
	DisplayName  string
	AvatarFileID *uuid.UUID
	AvatarURL    *string
	Status       string
	LastLoginAt  *time.Time
	Roles        []RoleRef
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// authCredentials is an internal credential record used exclusively during login verification.
// It must never escape the package or be serialized to HTTP responses or logs.
type authCredentials struct {
	User         User
	PasswordHash string
}

// userPasswordRecord is the internal credential snapshot used during password verification and login completion.
type userPasswordRecord struct {
	ID           uuid.UUID
	Username     string
	Status       string
	PasswordHash string
}

// CreateInitialAdminInput carries validated fields to create the first super administrator.
type CreateInitialAdminInput struct {
	Username    string
	Email       string
	DisplayName string
	Password    string
}

// RequestMeta aliases the shared caller network metadata for audit records.
type RequestMeta = auditlog.RequestMeta

// UserListFilter defines query constraints for paginated user listing.
type UserListFilter struct {
	Pagination pagination.Params
	Q          string
	Statuses   []string
	RoleIDs    []uuid.UUID
	Sort       string
	Order      string
}

// CreateUserInput defines the parameters for creating a user account.
type CreateUserInput struct {
	Username       string
	Email          string
	DisplayName    string
	Password       string
	Status         string
	RoleIDs        []uuid.UUID
	ActorID        *uuid.UUID
	ActorSessionID uuid.UUID
	Meta           RequestMeta
}

// UpdateUserInput defines partial update fields for a user account.
// Nil pointer fields indicate omitted inputs that preserve existing values.
type UpdateUserInput struct {
	UserID         uuid.UUID
	Email          *string
	DisplayName    *string
	Status         *string
	Password       *string
	RoleIDs        *[]uuid.UUID
	ActorID        *uuid.UUID
	ActorSessionID uuid.UUID
	Meta           RequestMeta
}

// DeleteUserInput defines parameters for soft-deleting a user account.
type DeleteUserInput struct {
	UserID         uuid.UUID
	ActorID        *uuid.UUID
	ActorSessionID uuid.UUID
	Meta           RequestMeta
}

// UpdateProfileInput defines partial self-service updates for the authenticated user.
type UpdateProfileInput struct {
	UserID           uuid.UUID
	CurrentSessionID uuid.UUID
	Email            *string
	DisplayName      *string
	AvatarFileID     *uuid.UUID
	ClearAvatar      bool
	Meta             RequestMeta
}

// ChangePasswordInput defines parameters for changing the authenticated user's password.
type ChangePasswordInput struct {
	UserID              uuid.UUID
	CurrentSessionID    uuid.UUID
	CurrentPassword     string
	NewPassword         string
	RevokeOtherSessions *bool
	Meta                RequestMeta
}

// ChangePasswordResult reports the side effects of a password change.
type ChangePasswordResult struct {
	RevokedSessions int64
}

// ActiveSession is the safe read-only projection of an active user session (never exposes token hashes).
type ActiveSession struct {
	ID         uuid.UUID
	IPAddress  string
	UserAgent  string
	IsCurrent  bool
	LastUsedAt time.Time
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

// RevokeSessionInput defines parameters for revoking a single active session owned by the caller.
type RevokeSessionInput struct {
	UserID           uuid.UUID
	CurrentSessionID uuid.UUID
	SessionID        uuid.UUID
	Meta             RequestMeta
}

// RevokeOtherSessionsInput defines parameters for revoking all non-current active sessions owned by the caller.
type RevokeOtherSessionsInput struct {
	UserID           uuid.UUID
	CurrentSessionID uuid.UUID
	Meta             RequestMeta
}

// LoginInput carries credentials and client metadata for authentication.
type LoginInput struct {
	Identifier string
	Password   string
	ClientIP   string
	UserAgent  string
}

// RefreshInput carries refresh cookie value and client metadata.
type RefreshInput struct {
	RefreshToken string
	ClientIP     string
	UserAgent    string
}

// LogoutInput carries session identifiers and client metadata for logout auditing.
type LogoutInput struct {
	RefreshToken string
	AccessToken  string
	SessionID    uuid.UUID
	UserID       uuid.UUID
	ClientIP     string
	UserAgent    string
}

// LoginResult contains the issued access token, raw refresh token (for HttpOnly cookie), and session profile.
type LoginResult struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	User         User
	Roles        []string
	Permissions  []string
}

// RefreshResult contains the refreshed access token and optional rotated refresh token.
// When RotateCookie is false (concurrent refresh inside grace window), the caller keeps the existing cookie.
type RefreshResult struct {
	AccessToken  string
	RefreshToken string
	RotateCookie bool
	ExpiresAt    time.Time
}

// MeResult contains the authenticated user's current profile, roles, and permissions.
type MeResult struct {
	User        User
	Roles       []string
	Permissions []string
}

// sessionRecord is the internal persistence representation of user_sessions.
type sessionRecord struct {
	ID               uuid.UUID
	UserID           uuid.UUID
	RefreshTokenHash string
	UserAgent        string
	IPAddress        string
	ExpiresAt        time.Time
	RevokedAt        *time.Time
	LastUsedAt       time.Time
	CreatedAt        time.Time
}

// refreshHistoryRecord is the internal persistence representation of refresh_token_history.
type refreshHistoryRecord struct {
	TokenHash  string
	SessionID  uuid.UUID
	ReplacedAt time.Time
	ExpiresAt  time.Time
}
