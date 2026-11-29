package auth

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"tianshu/internal/platform/database"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
)

const (
	auditResourceSession                = "session"
	auditActionProfileSessionRevoke     = "profile.session_revoke"
	auditActionProfileSessionsRevokeAll = "profile.sessions_revoke_others"
	auditStatusSuccess                  = "success"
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
		if s.audit != nil {
			actorID := user.ID
			if err := s.audit.Record(txCtx, auditlog.Entry{
				ActorID:       &actorID,
				ActorUsername: user.Username,
				Action:        auditActionProfileSessionRevoke,
				Resource:      auditResourceSession,
				ResourceID:    input.SessionID.String(),
				Status:        auditStatusSuccess,
				IPAddress:     input.Meta.IPAddress,
				UserAgent:     input.Meta.UserAgent,
			}); err != nil {
				return apperr.Internal(fmt.Errorf("record audit %s: %w", auditActionProfileSessionRevoke, err))
			}
		}
		return nil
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
		if count == 0 || s.audit == nil {
			return nil
		}
		actorID := user.ID
		if err := s.audit.Record(txCtx, auditlog.Entry{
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
		}); err != nil {
			return apperr.Internal(fmt.Errorf("record audit %s: %w", auditActionProfileSessionsRevokeAll, err))
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// verifyActiveCaller validates user existence, active status, and session liveness.
// When lockSession is true, the caller must already hold acquireUserSessionLock(ctx, userID) in an active tx.
func (s *Service) verifyActiveCaller(ctx context.Context, userID, sessionID uuid.UUID, lockSession bool) (User, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return User{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	if s.identity == nil {
		return User{}, apperr.Internal(errors.New("auth service: identity provider not configured"))
	}
	user, err := s.identity.GetByID(ctx, userID)
	if err != nil {
		if appErr, ok := apperr.As(err); ok && appErr.Status == http.StatusNotFound {
			return User{}, apperr.Unauthorized(apperr.CodeUnauthorized)
		}
		return User{}, wrapAppErr(err)
	}
	if user.Status == userStatusDisabled {
		return User{}, accountDisabledError()
	}

	var (
		active bool
		actErr error
	)
	if lockSession {
		active, actErr = s.lockActiveSessionForShareUnlocked(ctx, user.ID, sessionID)
	} else {
		active, actErr = s.IsSessionActive(ctx, user.ID, sessionID)
	}
	if actErr != nil {
		return User{}, actErr
	}
	if !active {
		return User{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	return user, nil
}
