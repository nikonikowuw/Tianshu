package account

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/modules/account/internal/dbgen"
	"tianshu/internal/platform/database"
)

type listUsersQuery struct {
	Q         string
	Statuses  []string
	FilterIDs bool
	IDs       []uuid.UUID
	Sort      string
	Order     string
	Offset    int32
	Limit     int32
}

type createUserRecord struct {
	ID           uuid.UUID
	Username     string
	Email        string
	PasswordHash string
	DisplayName  string
	Status       string
	CreatedBy    uuid.NullUUID
	UpdatedBy    uuid.NullUUID
}

type updateUserProfileRecord struct {
	ID          uuid.UUID
	Email       string
	DisplayName string
	Status      string
	UpdatedBy   *uuid.UUID
}

type updateOwnProfileRecord struct {
	ID           uuid.UUID
	Email        string
	DisplayName  string
	AvatarFileID *uuid.UUID
}

type revokedSession struct {
	ID     uuid.UUID
	UserID uuid.UUID
}

type store interface {
	// User persistence
	CountUsers(ctx context.Context) (int64, error)
	CreateUser(ctx context.Context, params createUserRecord) (User, error)
	GetUserForAuthByIdentifier(ctx context.Context, normalizedIdentifier string) (authCredentials, error)
	GetUserByID(ctx context.Context, id uuid.UUID) (User, error)
	GetUserPasswordHashByID(ctx context.Context, id uuid.UUID) (userPasswordRecord, error)
	GetUserPasswordHashByIDForUpdate(ctx context.Context, id uuid.UUID) (userPasswordRecord, error)
	UpdateUserLastLogin(ctx context.Context, id uuid.UUID) error
	UpdateUserPasswordHashIfMatches(ctx context.Context, id uuid.UUID, expectedHash, newHash string) (int64, error)
	CountUsersFiltered(ctx context.Context, q listUsersQuery) (int64, error)
	ListUsers(ctx context.Context, q listUsersQuery) ([]UserDetail, error)
	GetUserDetailByID(ctx context.Context, id uuid.UUID) (UserDetail, error)
	GetUserByIDForUpdate(ctx context.Context, id uuid.UUID) (User, error)
	UpdateUserProfile(ctx context.Context, rec updateUserProfileRecord) error
	UpdateOwnProfile(ctx context.Context, rec updateOwnProfileRecord) error
	UpdateUserPasswordWithActor(ctx context.Context, id uuid.UUID, passwordHash string, updatedBy *uuid.UUID) error
	SoftDeleteUser(ctx context.Context, id uuid.UUID, updatedBy *uuid.UUID) error
	CountActiveUsersByIDs(ctx context.Context, ids []uuid.UUID) (int64, error)

	// Session & refresh history persistence
	CreateSession(ctx context.Context, rec sessionRecord) error
	GetSessionByRefreshHashForUpdate(ctx context.Context, tokenHash string) (sessionRecord, error)
	GetSessionByIDForUpdate(ctx context.Context, sessionID uuid.UUID) (sessionRecord, error)
	RotateSessionRefreshToken(ctx context.Context, sessionID uuid.UUID, newHash, ua, ip string, expiresAt time.Time) error
	InsertRefreshTokenHistory(ctx context.Context, tokenHash string, sessionID uuid.UUID, replacedAt, expiresAt time.Time) error
	GetRefreshTokenHistoryByHash(ctx context.Context, tokenHash string) (refreshHistoryRecord, error)
	RevokeSession(ctx context.Context, sessionID uuid.UUID) (revokedSession, bool, error)
	RevokeSessionByRefreshHash(ctx context.Context, tokenHash string) (revokedSession, bool, error)
	RevokeAllUserSessions(ctx context.Context, userID uuid.UUID) error
	ListActiveUserSessions(ctx context.Context, userID uuid.UUID) ([]ActiveSession, error)
	IsUserSessionActive(ctx context.Context, userID, sessionID uuid.UUID) (bool, error)
	LockActiveUserSessionForShare(ctx context.Context, userID, sessionID uuid.UUID) (bool, error)
	RevokeUserSessionByID(ctx context.Context, userID, sessionID uuid.UUID) (bool, error)
	RevokeOtherUserSessions(ctx context.Context, userID, keepSessionID uuid.UUID) (int64, error)
	DeleteExpiredRefreshTokenHistoryBatch(ctx context.Context, cutoff time.Time, limit int32) (int64, error)
	DeleteExpiredUserSessionsBatch(ctx context.Context, cutoff time.Time, limit int32) (int64, error)
}

type pgStore struct {
	pool *pgxpool.Pool
}

var _ store = (*pgStore)(nil)

func newStore(pool *pgxpool.Pool) *pgStore {
	return &pgStore{pool: pool}
}

func (s *pgStore) queries(ctx context.Context) *dbgen.Queries {
	return dbgen.New(database.Executor(ctx, s.pool))
}
