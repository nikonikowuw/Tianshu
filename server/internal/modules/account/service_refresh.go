package account

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"tianshu/internal/platform/security"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
)

const refreshGraceWindow = 45 * time.Second

type refreshOutcome struct {
	result       RefreshResult
	authErr      error
	pendingAudit *auditlog.Entry
}

// Refresh rotates the refresh token, detects replay via refresh_token_history, and allows concurrent grace-window refreshes.
func (s *Service) Refresh(ctx context.Context, input RefreshInput) (RefreshResult, error) {
	rawToken := strings.TrimSpace(input.RefreshToken)
	if rawToken == "" {
		return RefreshResult{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	tokenHash := security.HashTokenSHA256(rawToken)

	var outcome refreshOutcome
	err := s.withinTx(ctx, func(txCtx context.Context) error {
		sess, err := s.store.GetSessionByRefreshHashForUpdate(txCtx, tokenHash)
		if err == nil {
			outcome, err = s.rotateActiveSession(txCtx, sess, tokenHash, input)
			return err
		}
		if !errors.Is(err, errSessionNotFound) {
			return apperr.Internal(fmt.Errorf("lookup session by refresh hash: %w", err))
		}

		hist, histErr := s.store.GetRefreshTokenHistoryByHash(txCtx, tokenHash)
		if errors.Is(histErr, errHistoryNotFound) {
			outcome = refreshOutcome{authErr: apperr.Unauthorized(apperr.CodeUnauthorized)}
			return nil
		}
		if histErr != nil {
			return apperr.Internal(fmt.Errorf("lookup refresh token history: %w", histErr))
		}

		outcome, err = s.handleHistoricalToken(txCtx, hist, input)
		return err
	})
	if err != nil {
		return RefreshResult{}, err
	}
	if outcome.pendingAudit != nil {
		if outcome.pendingAudit.ActorUsername == "" && outcome.pendingAudit.ActorID != nil {
			outcome.pendingAudit.ActorUsername = s.lookupUsernameBestEffort(ctx, *outcome.pendingAudit.ActorID)
		}
		s.recordAuditBestEffort(ctx, *outcome.pendingAudit)
	}
	if outcome.authErr != nil {
		return RefreshResult{}, outcome.authErr
	}
	return outcome.result, nil
}

// rotateActiveSession returns (outcome, txErr).
// Security revocations (disabled/deleted user) populate outcome.authErr with nil txErr
// so the enclosing transaction commits the revocation instead of rolling it back;
// outcome.pendingAudit is emitted after commit so an audit failure never aborts the revocation tx.
func (s *Service) rotateActiveSession(
	txCtx context.Context,
	sess sessionRecord,
	oldHash string,
	input RefreshInput,
) (refreshOutcome, error) {
	// The row was locked by refresh_token_hash, but defend against a stale-read/hash-swap race:
	// the locked session must still own exactly this token, otherwise treat it as historical.
	if sess.RefreshTokenHash != oldHash {
		hist, histErr := s.store.GetRefreshTokenHistoryByHash(txCtx, oldHash)
		if errors.Is(histErr, errHistoryNotFound) {
			return refreshOutcome{authErr: apperr.Unauthorized(apperr.CodeUnauthorized)}, nil
		}
		if histErr != nil {
			return refreshOutcome{}, apperr.Internal(fmt.Errorf("lookup refresh token history: %w", histErr))
		}
		return s.handleHistoricalToken(txCtx, hist, input)
	}

	now := s.now().UTC()
	if sess.RevokedAt != nil || !now.Before(sess.ExpiresAt) {
		return refreshOutcome{authErr: apperr.Unauthorized(apperr.CodeUnauthorized)}, nil
	}

	user, outcome, err := s.verifySessionUserActive(txCtx, sess, input)
	if err != nil || outcome.authErr != nil {
		return outcome, err
	}

	newRaw, err := security.GenerateOpaqueToken(security.DefaultOpaqueTokenBytes)
	if err != nil {
		return refreshOutcome{}, apperr.Internal(err)
	}
	newHash := security.HashTokenSHA256(newRaw)
	newExp := now.Add(s.cfg.RefreshTokenTTL)

	if err := s.store.InsertRefreshTokenHistory(txCtx, oldHash, sess.ID, now, sess.ExpiresAt); err != nil {
		return refreshOutcome{}, apperr.Internal(fmt.Errorf("record refresh token history: %w", err))
	}
	if err := s.store.RotateSessionRefreshToken(
		txCtx,
		sess.ID,
		newHash,
		truncateUA(input.UserAgent),
		input.ClientIP,
		newExp,
	); err != nil {
		return refreshOutcome{}, apperr.Internal(fmt.Errorf("rotate session refresh token: %w", err))
	}

	accessToken, accessExp, err := s.jwt.SignWithUsername(user.ID, sess.ID, user.Username)
	if err != nil {
		return refreshOutcome{}, apperr.Internal(fmt.Errorf("sign refreshed access token: %w", err))
	}

	return refreshOutcome{
		result: RefreshResult{
			AccessToken:  accessToken,
			RefreshToken: newRaw,
			RotateCookie: true,
			ExpiresAt:    accessExp,
		},
	}, nil
}

// handleHistoricalToken returns (outcome, txErr) so replay and disabled-user revocations commit cleanly.
func (s *Service) handleHistoricalToken(
	txCtx context.Context,
	hist refreshHistoryRecord,
	input RefreshInput,
) (refreshOutcome, error) {
	sess, err := s.store.GetSessionByIDForUpdate(txCtx, hist.SessionID)
	if errors.Is(err, errSessionNotFound) {
		return refreshOutcome{authErr: apperr.Unauthorized(apperr.CodeUnauthorized)}, nil
	}
	if err != nil {
		return refreshOutcome{}, apperr.Internal(fmt.Errorf("lookup historical session: %w", err))
	}

	now := s.now().UTC()
	if sess.RevokedAt == nil && !now.Before(sess.ExpiresAt) {
		return refreshOutcome{authErr: apperr.Unauthorized(apperr.CodeUnauthorized)}, nil
	}

	// Outside concurrent refresh grace window: treat as token theft/replay and revoke entire session.
	if now.Sub(hist.ReplacedAt) > refreshGraceWindow {
		if sess.RevokedAt == nil {
			if _, _, revErr := s.store.RevokeSession(txCtx, sess.ID); revErr != nil {
				return refreshOutcome{}, apperr.Internal(fmt.Errorf("revoke replayed session: %w", revErr))
			}
		}
		userID := sess.UserID
		s.log.Warn("refresh token replay detected; session revoked",
			"session_id", sess.ID.String(),
			"user_id", sess.UserID.String(),
		)
		return refreshOutcome{
			authErr: refreshReusedError(),
			pendingAudit: &auditlog.Entry{
				ActorID:    &userID,
				Action:     "auth.refresh_replay",
				Resource:   auditResourceSession,
				ResourceID: sess.ID.String(),
				Status:     auditStatusFailure,
				IPAddress:  input.ClientIP,
				UserAgent:  input.UserAgent,
				Metadata: map[string]any{
					"reason":    "refresh_token_reused",
					"sessionId": sess.ID.String(),
				},
			},
		}, nil
	}

	// Inside grace window, an already-revoked session (e.g. concurrent tab refresh after logout)
	// fails cleanly as 401 AUTH_UNAUTHORIZED rather than misreporting token theft.
	if sess.RevokedAt != nil {
		return refreshOutcome{authErr: apperr.Unauthorized(apperr.CodeUnauthorized)}, nil
	}

	user, outcome, err := s.verifySessionUserActive(txCtx, sess, input)
	if err != nil || outcome.authErr != nil {
		return outcome, err
	}

	accessToken, accessExp, err := s.jwt.SignWithUsername(user.ID, sess.ID, user.Username)
	if err != nil {
		return refreshOutcome{}, apperr.Internal(fmt.Errorf("sign grace-window access token: %w", err))
	}

	return refreshOutcome{
		result: RefreshResult{
			AccessToken:  accessToken,
			RotateCookie: false,
			ExpiresAt:    accessExp,
		},
	}, nil
}

func (s *Service) verifySessionUserActive(
	txCtx context.Context,
	sess sessionRecord,
	input RefreshInput,
) (User, refreshOutcome, error) {
	user, err := s.store.GetUserByID(txCtx, sess.UserID)
	if errors.Is(err, errUserNotFound) {
		if _, _, revErr := s.store.RevokeSession(txCtx, sess.ID); revErr != nil {
			return User{}, refreshOutcome{}, apperr.Internal(fmt.Errorf("revoke deleted user session: %w", revErr))
		}
		return User{}, refreshOutcome{authErr: apperr.Unauthorized(apperr.CodeUnauthorized)}, nil
	}
	if err != nil {
		return User{}, refreshOutcome{}, apperr.Internal(fmt.Errorf("lookup session user %s: %w", sess.UserID, err))
	}
	if user.Status == StatusDisabled {
		if revErr := s.store.RevokeAllUserSessions(txCtx, sess.UserID); revErr != nil {
			return User{}, refreshOutcome{}, apperr.Internal(fmt.Errorf("revoke disabled user sessions: %w", revErr))
		}
		userID := user.ID
		return User{}, refreshOutcome{
			authErr: accountDisabledError(),
			pendingAudit: &auditlog.Entry{
				ActorID:       &userID,
				ActorUsername: user.Username,
				Action:        "auth.refresh",
				Resource:      auditResourceSession,
				ResourceID:    sess.ID.String(),
				Status:        auditStatusFailure,
				IPAddress:     input.ClientIP,
				UserAgent:     input.UserAgent,
				Metadata:      map[string]any{"reason": "account_disabled"},
			},
		}, nil
	}
	return user, refreshOutcome{}, nil
}
