package auth

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/shared/apperr"
)

// SessionRegistry owns user-session primitives that depend only on the auth store and
// per-user PostgreSQL advisory locks. It has no dependency on identity, so internal/app can
// construct it before identity.Service and inject it there, keeping the runtime object graph acyclic.
// All methods participate in the caller's transaction propagated via ctx.
type SessionRegistry struct {
	store store
}

// NewSessionRegistry creates a PostgreSQL-backed SessionRegistry.
func NewSessionRegistry(pool *pgxpool.Pool) *SessionRegistry {
	return newSessionRegistryWithStore(newStore(pool))
}

func newSessionRegistryWithStore(s store) *SessionRegistry {
	return &SessionRegistry{store: s}
}

// RevokeAllUserSessions revokes every active session of userID and participates in the caller's tx via ctx.
func (r *SessionRegistry) RevokeAllUserSessions(ctx context.Context, userID uuid.UUID) error {
	if err := acquireUserSessionLock(ctx, userID); err != nil {
		return err
	}
	if err := r.store.RevokeAllUserSessions(ctx, userID); err != nil {
		return apperr.Internal(fmt.Errorf("revoke all user sessions for %s: %w", userID, err))
	}
	return nil
}

// IsSessionActive reports whether sessionID belongs to userID and is neither revoked nor expired.
func (r *SessionRegistry) IsSessionActive(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return false, nil
	}
	active, err := r.store.IsUserSessionActive(ctx, userID, sessionID)
	if err != nil {
		return false, apperr.Internal(fmt.Errorf("check active session %s for %s: %w", sessionID, userID, err))
	}
	return active, nil
}

// LockActiveSessionForShare locks sessionID FOR SHARE within an active transaction and reports whether it is active.
func (r *SessionRegistry) LockActiveSessionForShare(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return false, nil
	}
	if err := acquireUserSessionLock(ctx, userID); err != nil {
		return false, err
	}
	return r.lockActiveSessionForShareUnlocked(ctx, userID, sessionID)
}

// lockActiveSessionForShareUnlocked expects the caller to hold acquireUserSessionLock(ctx, userID).
func (r *SessionRegistry) lockActiveSessionForShareUnlocked(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return false, nil
	}
	active, err := r.store.LockActiveUserSessionForShare(ctx, userID, sessionID)
	if err != nil {
		return false, apperr.Internal(fmt.Errorf("lock active session %s for %s: %w", sessionID, userID, err))
	}
	return active, nil
}

// revokeUserSession revokes a single active session owned by userID and reports whether a row was revoked.
func (r *SessionRegistry) revokeUserSession(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	if err := acquireUserSessionLock(ctx, userID); err != nil {
		return false, err
	}
	return r.revokeUserSessionUnlocked(ctx, userID, sessionID)
}

// revokeUserSessionUnlocked expects the caller to hold acquireUserSessionLock(ctx, userID).
func (r *SessionRegistry) revokeUserSessionUnlocked(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	revoked, err := r.store.RevokeUserSessionByID(ctx, userID, sessionID)
	if err != nil {
		return false, apperr.Internal(fmt.Errorf("revoke session %s for %s: %w", sessionID, userID, err))
	}
	return revoked, nil
}

// RevokeOtherUserSessions revokes all active sessions owned by userID except keepSessionID.
func (r *SessionRegistry) RevokeOtherUserSessions(ctx context.Context, userID, keepSessionID uuid.UUID) (int64, error) {
	if err := acquireUserSessionLock(ctx, userID); err != nil {
		return 0, err
	}
	return r.revokeOtherUserSessionsUnlocked(ctx, userID, keepSessionID)
}

// revokeOtherUserSessionsUnlocked expects the caller to hold acquireUserSessionLock(ctx, userID).
func (r *SessionRegistry) revokeOtherUserSessionsUnlocked(ctx context.Context, userID, keepSessionID uuid.UUID) (int64, error) {
	revoked, err := r.store.RevokeOtherUserSessions(ctx, userID, keepSessionID)
	if err != nil {
		return 0, apperr.Internal(fmt.Errorf("revoke other sessions for %s: %w", userID, err))
	}
	return revoked, nil
}
