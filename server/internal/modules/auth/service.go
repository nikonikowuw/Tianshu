package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/config"
	"tianshu/internal/platform/database"
	"tianshu/internal/platform/ratelimit"
	"tianshu/internal/platform/security"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
)

const (
	userStatusActive              = "active"
	userStatusDisabled            = "disabled"
	maxLoginAccountRequestsPerMin = 10
	loginAccountRateWindow        = time.Minute
	accountRateMaxEntries         = 16384
	failLockShardCount            = 64
	maxUserAgentBytes             = 512
	defaultSessionPurgeBatch      = int32(5000)
)

// Service implements authentication, session lifecycle, token rotation, replay detection, and soft cooldown.
type Service struct {
	cfg            config.AuthConfig
	store          store
	sessions       *SessionRegistry
	identity       IdentityProvider
	access         AccessProvider
	hasher         PasswordVerifier
	jwt            *security.JWTManager
	tx             TxRunner
	cache          cache.Cache
	audit          auditlog.Recorder
	avatarSigner   AvatarURLSigner
	log            *slog.Logger
	now            func() time.Time
	purgeBatchSize int32
	failLocks      [failLockShardCount]sync.Mutex
	userRateLim    *ratelimit.FixedWindow
	identRateLim   *ratelimit.FixedWindow
}

// NewService creates a PostgreSQL-backed auth Service.
func NewService(cfg config.AuthConfig, pool *pgxpool.Pool, deps ServiceDeps) *Service {
	if deps.Tx == nil && pool != nil {
		deps.Tx = database.NewTxManager(pool)
	}
	return newServiceWithStore(cfg, newStore(pool), deps)
}

func newServiceWithStore(cfg config.AuthConfig, s store, deps ServiceDeps) *Service {
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	if cfg.RefreshTokenTTL <= 0 {
		cfg.RefreshTokenTTL = 7 * 24 * time.Hour
	}
	sessions := deps.Sessions
	if sessions == nil {
		sessions = newSessionRegistryWithStore(s)
	}
	return &Service{
		cfg:            cfg,
		store:          s,
		sessions:       sessions,
		identity:       deps.Identity,
		access:         deps.Access,
		hasher:         deps.Hasher,
		jwt:            deps.JWT,
		tx:             deps.Tx,
		cache:          deps.Cache,
		audit:          deps.Audit,
		avatarSigner:   deps.AvatarSigner,
		log:            log,
		now:            time.Now,
		purgeBatchSize: defaultSessionPurgeBatch,
		userRateLim: ratelimit.NewFixedWindow(ratelimit.Config{
			Limit:      maxLoginAccountRequestsPerMin,
			Window:     loginAccountRateWindow,
			MaxBuckets: accountRateMaxEntries,
		}),
		identRateLim: ratelimit.NewFixedWindow(ratelimit.Config{
			Limit:      maxLoginAccountRequestsPerMin,
			Window:     loginAccountRateWindow,
			MaxBuckets: accountRateMaxEntries,
		}),
	}
}

func (s *Service) refreshTokenTTL() time.Duration {
	return s.cfg.RefreshTokenTTL
}

func (s *Service) cookieSecure() bool {
	return s.cfg.CookieSecure
}

func (s *Service) loginRateLimit() int {
	if s.cfg.LoginRateLimit < 1 {
		return 5
	}
	return s.cfg.LoginRateLimit
}

func (s *Service) refreshRateLimit() int {
	if s.cfg.RefreshRateLimit < 1 {
		return 30
	}
	return s.cfg.RefreshRateLimit
}

func (s *Service) logoutRateLimit() int {
	if s.cfg.LogoutRateLimit < 1 {
		return 30
	}
	return s.cfg.LogoutRateLimit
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
			Resource:      "session",
			ResourceID:    rev.ID.String(),
			Status:        "success",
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
	active, err := s.IsSessionActive(ctx, userID, sessionID)
	if err != nil {
		return MeResult{}, err
	}
	if !active {
		// Session revoked/expired: surface as unauthenticated so the client clears local state.
		return MeResult{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}

	user, err := s.identity.GetByID(ctx, userID)
	if err != nil {
		if appErr, ok := apperr.As(err); ok && appErr.Status == http.StatusNotFound {
			return MeResult{}, apperr.Unauthorized(apperr.CodeUnauthorized)
		}
		return MeResult{}, wrapAppErr(err)
	}
	if user.Status == userStatusDisabled {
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

func (s *Service) lookupUsernameBestEffort(ctx context.Context, userID uuid.UUID) string {
	if userID == uuid.Nil || s.identity == nil {
		return ""
	}
	u, err := s.identity.GetByID(ctx, userID)
	if err != nil {
		return ""
	}
	return u.Username
}

func (s *Service) recordAuditBestEffort(ctx context.Context, entry auditlog.Entry) {
	if s.audit == nil {
		return
	}
	if err := s.audit.Record(ctx, entry); err != nil {
		s.log.Warn("record auth audit log failed", "action", entry.Action, "error", err)
	}
}

// wrapAppErr ensures cross-module dependency failures always cross auth.Service boundaries as *apperr.Error.
func wrapAppErr(err error) error {
	if err == nil {
		return nil
	}
	if appErr, ok := apperr.As(err); ok {
		return appErr
	}
	return apperr.Internal(err)
}

func (s *Service) resolveAvatarURL(ctx context.Context, fileID *uuid.UUID) *string {
	if s.avatarSigner == nil || fileID == nil || *fileID == uuid.Nil {
		return nil
	}
	url, err := s.avatarSigner.SignAvatarURL(ctx, *fileID)
	if err != nil {
		s.log.Warn("sign avatar url failed", "file_id", fileID.String(), "error", err)
		return nil
	}
	if strings.TrimSpace(url) == "" {
		return nil
	}
	return &url
}

func (s *Service) withinTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if s.tx == nil {
		return apperr.Internal(errors.New("auth service: tx runner not configured"))
	}
	err := s.tx.WithinTx(ctx, fn)
	if err != nil {
		if _, ok := apperr.As(err); !ok {
			return apperr.Internal(err)
		}
	}
	return err
}

func truncateUA(ua string) string {
	if ua == "" {
		return ""
	}
	cleaned := strings.ReplaceAll(ua, "\x00", "")
	if !utf8.ValidString(cleaned) {
		cleaned = strings.ToValidUTF8(cleaned, "")
	}
	cleaned = strings.TrimSpace(cleaned)
	if len(cleaned) <= maxUserAgentBytes {
		return cleaned
	}
	cut := maxUserAgentBytes
	// Step back to a rune boundary; guard cut >= len in case maxUserAgentBytes is later retuned.
	for cut > 0 && (cut >= len(cleaned) || !utf8.RuneStart(cleaned[cut])) {
		cut--
	}
	return cleaned[:cut]
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return make([]string, 0)
	}
	return in
}
