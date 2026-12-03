package account

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"tianshu/internal/platform/security"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
	"tianshu/internal/shared/query"
)

const maxIdentifierRunes = 255

func validateLoginInput(identifier, password string) []apperr.FieldError {
	var fields []apperr.FieldError
	switch {
	case identifier == "":
		fields = append(fields, apperr.FieldError{Field: "identifier", Message: apperr.FieldRequired})
	case utf8.RuneCountInString(identifier) > maxIdentifierRunes:
		fields = append(fields, apperr.FieldError{Field: "identifier", Message: apperr.FieldDefault})
	}
	switch {
	case password == "":
		fields = append(fields, apperr.FieldError{Field: "password", Message: apperr.FieldRequired})
	case utf8.RuneCountInString(password) > security.MaxPasswordLength:
		fields = append(fields, apperr.FieldError{Field: "password", Message: apperr.FieldDefault})
	}
	return fields
}

// Login authenticates a user by username or email, enforces per-account rate limiting and soft cooldown,
// creates a session, and issues tokens.
func (s *Service) Login(ctx context.Context, input LoginInput) (LoginResult, error) {
	identifier := strings.ToLower(strings.TrimSpace(input.Identifier))
	if fieldErrs := validateLoginInput(identifier, input.Password); len(fieldErrs) > 0 {
		return LoginResult{}, apperr.Validation(fieldErrs)
	}

	preKeys := preLookupFailKeys(input.ClientIP, identifier)
	retryAfter := s.checkLoginCooldownByKeys(ctx, s.cache, preKeys)
	if s.probes != s.cache {
		retryAfter = max(retryAfter, s.checkLoginCooldownByKeys(ctx, s.probes, preKeys))
	}
	if retryAfter > 0 {
		s.recordLoginFailureAudit(ctx, nil, identifier, input, "rate_limited", map[string]any{"retryAfter": retryAfter})
		return LoginResult{}, apperr.RateLimited().WithParams(map[string]any{"retry_after": retryAfter})
	}
	if retryAfter := s.peekAccountRate(ctx, s.probes, "ident:"+identifier); retryAfter > 0 {
		s.recordLoginFailureAudit(ctx, nil, identifier, input, "rate_limited", map[string]any{"retryAfter": retryAfter})
		return LoginResult{}, apperr.RateLimited().WithParams(map[string]any{"retry_after": retryAfter})
	}

	creds, err := s.lookupAuthCredentials(ctx, identifier)
	if err != nil {
		if errors.Is(err, errUserNotFound) {
			if allowed, retryAfter := s.allowAccountRate(ctx, s.probes, "ident:"+identifier); !allowed {
				s.recordLoginFailureAudit(ctx, nil, identifier, input, "rate_limited", map[string]any{"retryAfter": retryAfter})
				return LoginResult{}, apperr.RateLimited().WithParams(map[string]any{"retry_after": retryAfter})
			}
			s.hasher.VerifyDummy(input.Password)
			s.recordLoginFailureByKeys(ctx, s.probes, preKeys)
			s.recordLoginFailureAudit(ctx, nil, identifier, input, "invalid_credentials", nil)
			return LoginResult{}, invalidCredentialsError()
		}
		return LoginResult{}, apperr.Internal(fmt.Errorf("lookup user credentials: %w", err))
	}

	canonKeys := canonicalFailKeys(input.ClientIP, identifier, creds.User)
	if retryAfter := s.checkLoginCooldownByKeys(ctx, s.cache, canonKeys); retryAfter > 0 {
		s.recordLoginFailureAudit(ctx, &creds.User.ID, creds.User.Username, input, "rate_limited", map[string]any{"retryAfter": retryAfter})
		return LoginResult{}, apperr.RateLimited().WithParams(map[string]any{"retry_after": retryAfter})
	}
	if allowed, retryAfter := s.allowAccountRate(ctx, s.cache, "uid:"+creds.User.ID.String()); !allowed {
		s.recordLoginFailureAudit(ctx, &creds.User.ID, creds.User.Username, input, "rate_limited", map[string]any{"retryAfter": retryAfter})
		return LoginResult{}, apperr.RateLimited().WithParams(map[string]any{"retry_after": retryAfter})
	}

	matched, needsRehash, err := s.hasher.Verify(input.Password, creds.PasswordHash)
	if err != nil {
		s.log.Error("stored password hash invalid", "user_id", creds.User.ID, "error", err)
		s.recordLoginFailureAudit(ctx, &creds.User.ID, creds.User.Username, input, "invalid_credentials", nil)
		return LoginResult{}, invalidCredentialsError()
	}
	if !matched {
		s.recordLoginFailureByKeys(ctx, s.cache, canonKeys)
		s.recordLoginFailureAudit(ctx, &creds.User.ID, creds.User.Username, input, "invalid_credentials", nil)
		return LoginResult{}, invalidCredentialsError()
	}
	if creds.User.Status == StatusDisabled {
		s.recordLoginFailureAudit(ctx, &creds.User.ID, creds.User.Username, input, "account_disabled", nil)
		return LoginResult{}, accountDisabledError()
	}

	return s.finalizeLogin(ctx, creds, identifier, input, canonKeys, needsRehash)
}

func (s *Service) lookupAuthCredentials(ctx context.Context, normalizedIdentifier string) (authCredentials, error) {
	if normalizedIdentifier == "" || !query.IsValidText(normalizedIdentifier) {
		return authCredentials{}, errUserNotFound
	}
	return s.store.GetUserForAuthByIdentifier(ctx, normalizedIdentifier)
}

func (s *Service) finalizeLogin(
	ctx context.Context,
	creds authCredentials,
	identifier string,
	input LoginInput,
	canonKeys []string,
	needsRehash bool,
) (LoginResult, error) {
	var upgradedHash string
	if needsRehash {
		if upgraded, hashErr := s.hasher.Hash(input.Password); hashErr != nil {
			s.log.Warn("transparent password rehash failed", "user_id", creds.User.ID, "error", hashErr)
		} else {
			upgradedHash = upgraded
		}
	}

	sessionID, err := uuid.NewV7()
	if err != nil {
		return LoginResult{}, apperr.Internal(fmt.Errorf("generate session uuid: %w", err))
	}
	rawRefresh, err := security.GenerateOpaqueToken(security.DefaultOpaqueTokenBytes)
	if err != nil {
		return LoginResult{}, apperr.Internal(err)
	}
	refreshHash := security.HashTokenSHA256(rawRefresh)

	accessToken, expiresAt, err := s.jwt.SignWithUsername(creds.User.ID, sessionID, creds.User.Username)
	if err != nil {
		return LoginResult{}, apperr.Internal(fmt.Errorf("sign access token: %w", err))
	}
	ua, err := s.access.GetUserAccess(ctx, creds.User.ID)
	if err != nil {
		return LoginResult{}, wrapAppErr(err)
	}

	err = s.withinTx(ctx, func(txCtx context.Context) error {
		if completeErr := s.completeLoginInTx(txCtx, creds.User.ID, creds.PasswordHash, upgradedHash); completeErr != nil {
			return completeErr
		}
		if createErr := s.store.CreateSession(txCtx, sessionRecord{
			ID:               sessionID,
			UserID:           creds.User.ID,
			RefreshTokenHash: refreshHash,
			UserAgent:        truncateUA(input.UserAgent),
			IPAddress:        input.ClientIP,
			ExpiresAt:        s.now().UTC().Add(s.cfg.RefreshTokenTTL),
		}); createErr != nil {
			return apperr.Internal(fmt.Errorf("create session: %w", createErr))
		}
		if s.audit != nil {
			userID := creds.User.ID
			if auditErr := s.audit.Record(txCtx, auditlog.Entry{
				ActorID:       &userID,
				ActorUsername: creds.User.Username,
				Action:        "auth.login",
				Resource:      auditResourceSession,
				ResourceID:    sessionID.String(),
				Status:        auditStatusSuccess,
				IPAddress:     input.ClientIP,
				UserAgent:     input.UserAgent,
				Metadata:      map[string]any{"identifier": identifier},
			}); auditErr != nil {
				return auditErr
			}
		}
		return nil
	})
	if err != nil {
		if appErr, ok := apperr.As(err); ok {
			switch {
			case appErr.Code == ErrCodeAccountDisabled:
				s.recordLoginFailureAudit(ctx, &creds.User.ID, creds.User.Username, input, "account_disabled", nil)
				return LoginResult{}, accountDisabledError()
			case appErr.Status == http.StatusNotFound || appErr.Status == http.StatusUnauthorized:
				s.recordLoginFailureAudit(ctx, &creds.User.ID, creds.User.Username, input, "invalid_credentials", nil)
				return LoginResult{}, invalidCredentialsError()
			}
		}
		return LoginResult{}, err
	}

	s.clearLoginFailuresByKeys(ctx, canonKeys)

	user := creds.User
	user.AvatarURL = s.resolveAvatarURL(ctx, user.AvatarFileID)

	return LoginResult{
		AccessToken:  accessToken,
		RefreshToken: rawRefresh,
		ExpiresAt:    expiresAt,
		User:         user,
		Roles:        nonNilStrings(ua.Roles),
		Permissions:  nonNilStrings(ua.Permissions),
	}, nil
}

func (s *Service) recordLoginFailureAudit(
	ctx context.Context,
	actorID *uuid.UUID,
	actorUsername string,
	input LoginInput,
	reason string,
	extra map[string]any,
) {
	meta := map[string]any{"reason": reason}
	for k, v := range extra {
		meta[k] = v
	}
	var actorPtr *uuid.UUID
	if actorID != nil && *actorID != uuid.Nil {
		idCopy := *actorID
		actorPtr = &idCopy
	}
	s.recordAuditBestEffort(ctx, auditlog.Entry{
		ActorID:       actorPtr,
		ActorUsername: actorUsername,
		Action:        "auth.login",
		Resource:      auditResourceSession,
		Status:        auditStatusFailure,
		IPAddress:     input.ClientIP,
		UserAgent:     input.UserAgent,
		Metadata:      meta,
	})
}

// Logout revokes the current session identified by refresh token (current or historical) or access token/session ID
// and writes an audit entry only when an active session was actually revoked.
func (s *Service) Logout(ctx context.Context, input LogoutInput) error {
	sessionID := input.SessionID
	if sessionID == uuid.Nil && input.AccessToken != "" && s.jwt != nil {
		if claims, err := s.jwt.Verify(input.AccessToken); err == nil {
			sessionID = claims.SessionID
		}
	}

	var revoked []revokedSession
	err := s.withinTx(ctx, func(txCtx context.Context) error {
		seen := make(map[uuid.UUID]struct{}, 2)
		recordRevoked := func(rev revokedSession) {
			if _, dup := seen[rev.ID]; dup {
				return
			}
			seen[rev.ID] = struct{}{}
			revoked = append(revoked, rev)
		}

		if trimmed := strings.TrimSpace(input.RefreshToken); trimmed != "" {
			hash := security.HashTokenSHA256(trimmed)
			rev, ok, revErr := s.store.RevokeSessionByRefreshHash(txCtx, hash)
			if revErr != nil {
				return apperr.Internal(fmt.Errorf("revoke session by token: %w", revErr))
			}
			if ok {
				recordRevoked(rev)
			} else {
				hist, histErr := s.store.GetRefreshTokenHistoryByHash(txCtx, hash)
				if histErr != nil && !errors.Is(histErr, errHistoryNotFound) {
					return apperr.Internal(fmt.Errorf("lookup refresh history for logout: %w", histErr))
				}
				if histErr == nil {
					histRev, histOK, revHistErr := s.store.RevokeSession(txCtx, hist.SessionID)
					if revHistErr != nil {
						return apperr.Internal(fmt.Errorf("revoke session by historical token: %w", revHistErr))
					}
					if histOK {
						recordRevoked(histRev)
					}
				}
			}
		}

		if sessionID != uuid.Nil {
			if _, alreadyRevoked := seen[sessionID]; !alreadyRevoked {
				rev, ok, revErr := s.store.RevokeSession(txCtx, sessionID)
				if revErr != nil {
					return apperr.Internal(fmt.Errorf("revoke session by id: %w", revErr))
				}
				if ok {
					recordRevoked(rev)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	for _, rev := range revoked {
		actorID := rev.UserID
		if actorID == uuid.Nil {
			actorID = input.UserID
		}
		var actorPtr *uuid.UUID
		var actorUsername string
		if actorID != uuid.Nil {
			idCopy := actorID
			actorPtr = &idCopy
			actorUsername = s.lookupUsernameBestEffort(ctx, actorID)
		}
		s.recordAuditBestEffort(ctx, auditlog.Entry{
			ActorID:       actorPtr,
			ActorUsername: actorUsername,
			Action:        "auth.logout",
			Resource:      auditResourceSession,
			ResourceID:    rev.ID.String(),
			Status:        auditStatusSuccess,
			IPAddress:     input.ClientIP,
			UserAgent:     input.UserAgent,
		})
	}

	return nil
}

// Me returns the authenticated user's profile together with fresh roles and permissions.
// It verifies the caller's session_id is still active so a device kicked offline during the
// residual access-token window cannot keep using this endpoint to restore an authenticated state.
func (s *Service) Me(ctx context.Context, userID, sessionID uuid.UUID) (MeResult, error) {
	if err := s.ensureActiveSession(ctx, userID, sessionID, false); err != nil {
		return MeResult{}, err
	}

	user, err := s.store.GetUserByID(ctx, userID)
	if errors.Is(err, errUserNotFound) {
		return MeResult{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	if err != nil {
		return MeResult{}, apperr.Internal(fmt.Errorf("get user %s for me: %w", userID, err))
	}
	if user.Status == StatusDisabled {
		return MeResult{}, accountDisabledError()
	}

	ua, err := s.access.GetUserAccess(ctx, userID)
	if err != nil {
		return MeResult{}, wrapAppErr(err)
	}

	user.AvatarURL = s.resolveAvatarURL(ctx, user.AvatarFileID)

	return MeResult{
		User:        user,
		Roles:       nonNilStrings(ua.Roles),
		Permissions: nonNilStrings(ua.Permissions),
	}, nil
}
