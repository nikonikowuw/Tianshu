package account

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"time"

	"github.com/google/uuid"

	"tianshu/internal/platform/database"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
)

// userSessionAdvisoryLockKey hashes userID into a negative int64 advisory lock key
// so all per-user session mutations serialize cleanly and never collide with static keys.
func userSessionAdvisoryLockKey(userID uuid.UUID) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("tianshu:user_sessions:"))
	_, _ = h.Write(userID[:])
	return int64(h.Sum64() | (uint64(1) << 63))
}

func acquireUserSessionLock(ctx context.Context, userID uuid.UUID) error {
	if userID == uuid.Nil {
		return nil
	}
	if err := database.AcquireAdvisoryXactLock(ctx, userSessionAdvisoryLockKey(userID)); err != nil {
		return apperr.Internal(fmt.Errorf("lock user sessions for %s: %w", userID, err))
	}
	return nil
}

// EnsureActiveCaller verifies that userID exists, is active, and owns an unrevoked, unexpired sessionID.
func (s *Service) EnsureActiveCaller(ctx context.Context, userID, sessionID uuid.UUID) error {
	_, err := s.verifyActiveCaller(ctx, userID, sessionID, false)
	return err
}

// ListProfileSessions returns all active sessions owned by userID with the current session pinned first.
func (s *Service) ListProfileSessions(ctx context.Context, userID, currentSessionID uuid.UUID) ([]ActiveSession, error) {
	if _, err := s.verifyActiveCaller(ctx, userID, currentSessionID, false); err != nil {
		return nil, err
	}

	sessions, err := s.listActiveUserSessions(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]ActiveSession, len(sessions))
	for i, sess := range sessions {
		sess.IsCurrent = currentSessionID != uuid.Nil && sess.ID == currentSessionID
		out[i] = sess
	}
	slices.SortStableFunc(out, func(a, b ActiveSession) int {
		if a.IsCurrent == b.IsCurrent {
			return 0
		}
		if a.IsCurrent {
			return -1
		}
		return 1
	})
	return out, nil
}

// RevokeProfileSession revokes a single non-current active session belonging to the caller.
func (s *Service) RevokeProfileSession(ctx context.Context, input RevokeSessionInput) error {
	return s.withinTx(ctx, func(txCtx context.Context) error {
		// Serialize per-user session mutations to prevent AB-BA deadlocks across concurrent
		// mutual session revocations and password changes.
		if err := acquireUserSessionLock(txCtx, input.UserID); err != nil {
			return err
		}
		user, err := s.verifyActiveCaller(txCtx, input.UserID, input.CurrentSessionID, true)
		if err != nil {
			return err
		}
		if input.SessionID == uuid.Nil {
			return profileSessionNotFoundError()
		}
		if input.CurrentSessionID != uuid.Nil && input.SessionID == input.CurrentSessionID {
			return currentSessionRevokeError()
		}

		revoked, revErr := s.revokeUserSessionUnlocked(txCtx, user.ID, input.SessionID)
		if revErr != nil {
			return revErr
		}
		if !revoked {
			return profileSessionNotFoundError()
		}
		actorID := user.ID
		return s.recordAuditEntry(txCtx, auditlog.Entry{
			ActorID:       &actorID,
			ActorUsername: user.Username,
			Action:        auditActionProfileSessionRevoke,
			Resource:      auditResourceSession,
			ResourceID:    input.SessionID.String(),
			Status:        auditStatusSuccess,
			IPAddress:     input.Meta.IPAddress,
			UserAgent:     input.Meta.UserAgent,
		})
	})
}

// RevokeOtherProfileSessions revokes every active session belonging to the caller except CurrentSessionID.
func (s *Service) RevokeOtherProfileSessions(ctx context.Context, input RevokeOtherSessionsInput) (int64, error) {
	var count int64
	err := s.withinTx(ctx, func(txCtx context.Context) error {
		if err := acquireUserSessionLock(txCtx, input.UserID); err != nil {
			return err
		}
		user, err := s.verifyActiveCaller(txCtx, input.UserID, input.CurrentSessionID, true)
		if err != nil {
			return err
		}

		n, revErr := s.revokeOtherUserSessionsUnlocked(txCtx, user.ID, input.CurrentSessionID)
		if revErr != nil {
			return revErr
		}
		count = n
		if count == 0 {
			return nil
		}
		actorID := user.ID
		return s.recordAuditEntry(txCtx, auditlog.Entry{
			ActorID:       &actorID,
			ActorUsername: user.Username,
			Action:        auditActionProfileSessionsRevokeAll,
			Resource:      auditResourceSession,
			Status:        auditStatusSuccess,
			IPAddress:     input.Meta.IPAddress,
			UserAgent:     input.Meta.UserAgent,
			Metadata: map[string]any{
				"revokedCount": count,
			},
		})
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// PurgeExpiredSessions deletes refresh token history and user sessions that expired earlier than retention ago.
// Keeping revoked sessions until their original expires_at preserves replay detection for the full token lifetime.
// A non-positive retention disables cleanup and returns 0, nil.
func (s *Service) PurgeExpiredSessions(ctx context.Context, retention time.Duration) (int64, error) {
	if retention <= 0 {
		return 0, nil
	}
	batchSize := s.purgeBatchSize
	if batchSize <= 0 {
		batchSize = defaultSessionPurgeBatch
	}
	cutoff := s.now().UTC().Add(-retention)

	var totalDeleted int64
	for {
		if err := ctx.Err(); err != nil {
			return totalDeleted, apperr.Internal(err)
		}
		deleted, err := s.store.DeleteExpiredRefreshTokenHistoryBatch(ctx, cutoff, batchSize)
		if err != nil {
			return totalDeleted, apperr.Internal(fmt.Errorf("delete expired refresh token history batch: %w", err))
		}
		totalDeleted += deleted
		if deleted < int64(batchSize) {
			break
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return totalDeleted, apperr.Internal(err)
		}
		deleted, err := s.store.DeleteExpiredUserSessionsBatch(ctx, cutoff, batchSize)
		if err != nil {
			return totalDeleted, apperr.Internal(fmt.Errorf("delete expired user sessions batch: %w", err))
		}
		totalDeleted += deleted
		if deleted < int64(batchSize) {
			break
		}
	}
	return totalDeleted, nil
}

// verifyActiveCaller validates user existence, active status, and session liveness.
// When lockSession is true, the caller must already hold acquireUserSessionLock(ctx, userID) in an active tx.
func (s *Service) verifyActiveCaller(ctx context.Context, userID, sessionID uuid.UUID, lockSession bool) (User, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return User{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	user, err := s.store.GetUserByID(ctx, userID)
	if errors.Is(err, errUserNotFound) {
		return User{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	if err != nil {
		return User{}, apperr.Internal(fmt.Errorf("load caller user %s: %w", userID, err))
	}
	if user.Status == StatusDisabled {
		return User{}, accountDisabledError()
	}

	var (
		active bool
		actErr error
	)
	if lockSession {
		active, actErr = s.lockActiveSessionForShareUnlocked(ctx, user.ID, sessionID)
	} else {
		active, actErr = s.isSessionActive(ctx, user.ID, sessionID)
	}
	if actErr != nil {
		return User{}, actErr
	}
	if !active {
		return User{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	return user, nil
}

func (s *Service) ensureActiveSession(ctx context.Context, userID, sessionID uuid.UUID, lock bool) error {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	var (
		active bool
		err    error
	)
	if lock {
		active, err = s.lockActiveSessionForShare(ctx, userID, sessionID)
	} else {
		active, err = s.isSessionActive(ctx, userID, sessionID)
	}
	if err != nil {
		return err
	}
	if !active {
		return apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	return nil
}

func (s *Service) isSessionActive(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return false, nil
	}
	active, err := s.store.IsUserSessionActive(ctx, userID, sessionID)
	if err != nil {
		return false, apperr.Internal(fmt.Errorf("check active session %s for %s: %w", sessionID, userID, err))
	}
	return active, nil
}

func (s *Service) lockActiveSessionForShare(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return false, nil
	}
	if err := acquireUserSessionLock(ctx, userID); err != nil {
		return false, err
	}
	return s.lockActiveSessionForShareUnlocked(ctx, userID, sessionID)
}

func (s *Service) lockActiveSessionForShareUnlocked(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return false, nil
	}
	active, err := s.store.LockActiveUserSessionForShare(ctx, userID, sessionID)
	if err != nil {
		return false, apperr.Internal(fmt.Errorf("lock active session %s for %s: %w", sessionID, userID, err))
	}
	return active, nil
}

func (s *Service) revokeAllUserSessions(ctx context.Context, userID uuid.UUID) error {
	if err := acquireUserSessionLock(ctx, userID); err != nil {
		return err
	}
	if err := s.store.RevokeAllUserSessions(ctx, userID); err != nil {
		return apperr.Internal(fmt.Errorf("revoke all user sessions for %s: %w", userID, err))
	}
	return nil
}

func (s *Service) revokeOtherUserSessions(ctx context.Context, userID, keepSessionID uuid.UUID) (int64, error) {
	if err := acquireUserSessionLock(ctx, userID); err != nil {
		return 0, err
	}
	return s.revokeOtherUserSessionsUnlocked(ctx, userID, keepSessionID)
}

func (s *Service) revokeUserSessionUnlocked(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	revoked, err := s.store.RevokeUserSessionByID(ctx, userID, sessionID)
	if err != nil {
		return false, apperr.Internal(fmt.Errorf("revoke session %s for %s: %w", sessionID, userID, err))
	}
	return revoked, nil
}

func (s *Service) revokeOtherUserSessionsUnlocked(ctx context.Context, userID, keepSessionID uuid.UUID) (int64, error) {
	revoked, err := s.store.RevokeOtherUserSessions(ctx, userID, keepSessionID)
	if err != nil {
		return 0, apperr.Internal(fmt.Errorf("revoke other sessions for %s: %w", userID, err))
	}
	return revoked, nil
}

func (s *Service) listActiveUserSessions(ctx context.Context, userID uuid.UUID) ([]ActiveSession, error) {
	items, err := s.store.ListActiveUserSessions(ctx, userID)
	if err != nil {
		return nil, apperr.Internal(fmt.Errorf("list active user sessions for %s: %w", userID, err))
	}
	if items == nil {
		return make([]ActiveSession, 0), nil
	}
	return items, nil
}
