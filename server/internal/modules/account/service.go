package account

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/config"
	"tianshu/internal/platform/database"
	"tianshu/internal/platform/security"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
	"tianshu/internal/shared/query"
)

const (
	// usersSuperAdminGuardKey serializes concurrent mutations that could remove the last active super_admin
	// or concurrently demote/disable an administrator performing user mutations.
	usersSuperAdminGuardKey = int64(0x7469616e73687502)

	superAdminRoleCode                  = "super_admin"
	auditResourceUser                   = "user"
	auditResourceSession                = "session"
	auditActionCreate                   = "user.create"
	auditActionUpdate                   = "user.update"
	auditActionDelete                   = "user.delete"
	auditActionProfileUpdate            = "profile.update"
	auditActionProfileChangePassword    = "profile.change_password"
	auditActionProfileSessionRevoke     = "profile.session_revoke"
	auditActionProfileSessionsRevokeAll = "profile.sessions_revoke_others"
	auditStatusSuccess                  = "success"
	auditStatusFailure                  = "failure"

	minUsernameLen                = 3
	maxUsernameLen                = 64
	maxEmailLen                   = 255
	maxDisplayRunes               = 100
	maxLoginAccountRequestsPerMin = 10
	loginAccountRateWindow        = time.Minute
	maxUserAgentBytes             = 512
	defaultSessionPurgeBatch      = int32(5000)
)

var usernamePattern = regexp.MustCompile(`^[a-z0-9._-]+$`)

// Service owns account lifecycle, authentication, refresh rotation, session management,
// user administration, and self-service profile invariants.
type Service struct {
	cfg            config.AuthConfig
	store          store
	access         AccessManager
	files          AvatarFileManager
	hasher         PasswordHasher
	jwt            *security.JWTManager
	tx             TxRunner
	cache          cache.Cache
	probes         cache.Cache
	audit          auditlog.Recorder
	log            *slog.Logger
	now            func() time.Time
	purgeBatchSize int32
}

// NewService creates a PostgreSQL-backed account Service.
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
	// Login throttling is a security baseline; never run without counter stores.
	throttle := deps.Cache
	if throttle == nil {
		throttle = cache.NewMemory()
	}
	probes := deps.ProbeCache
	if probes == nil {
		probes = cache.NewMemory()
	}
	return &Service{
		cfg:            cfg,
		store:          s,
		access:         deps.Access,
		files:          deps.Files,
		hasher:         deps.Hasher,
		jwt:            deps.JWT,
		tx:             deps.Tx,
		cache:          throttle,
		probes:         probes,
		audit:          deps.Audit,
		log:            log,
		now:            time.Now,
		purgeBatchSize: defaultSessionPurgeBatch,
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

// CountUsers returns the number of non-deleted user accounts.
func (s *Service) CountUsers(ctx context.Context) (int64, error) {
	count, err := s.store.CountUsers(ctx)
	if err != nil {
		return 0, apperr.Internal(fmt.Errorf("count users: %w", err))
	}
	return count, nil
}

// CreateInitialAdmin creates the first active administrator account using UUIDv7 and Argon2id.
// Callers are expected to coordinate transaction and advisory locking at the orchestration boundary.
func (s *Service) CreateInitialAdmin(ctx context.Context, input CreateInitialAdminInput) (User, error) {
	var fieldErrs []apperr.FieldError
	username, ok := normalizeUsername(input.Username)
	if !ok {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "username", Message: ErrCodeInvalidUsername})
	}
	email, ok := normalizeEmail(input.Email)
	if !ok {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "email", Message: ErrCodeInvalidEmail})
	}
	displayName, ok := normalizeDisplayName(input.DisplayName, username)
	if !ok {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "displayName", Message: ErrCodeInvalidDisplay})
	}
	if err := security.ValidatePasswordLength(input.Password); errors.Is(err, security.ErrInvalidPasswordLength) {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "password", Message: ErrCodeInvalidPassword})
	}
	if len(fieldErrs) > 0 {
		return User{}, apperr.Validation(fieldErrs)
	}

	hash, err := s.hashPassword(input.Password, "password", "hash initial admin password")
	if err != nil {
		return User{}, err
	}

	userID, err := uuid.NewV7()
	if err != nil {
		return User{}, apperr.Internal(fmt.Errorf("generate user uuid: %w", err))
	}

	user, err := s.store.CreateUser(ctx, createUserRecord{
		ID:           userID,
		Username:     username,
		Email:        email,
		PasswordHash: hash,
		DisplayName:  displayName,
		Status:       StatusActive,
	})
	if errors.Is(err, errUsernameConflict) {
		return User{}, usernameExistsError()
	}
	if errors.Is(err, errEmailConflict) {
		return User{}, emailExistsError()
	}
	if err != nil {
		return User{}, apperr.Internal(fmt.Errorf("create initial admin: %w", err))
	}
	return user, nil
}

// completeLoginInTx locks the user row FOR UPDATE inside the login transaction,
// re-verifies that the user is active and non-deleted with an unchanged password hash,
// optionally applies a compare-and-swap password rehash, and updates last_login_at.
func (s *Service) completeLoginInTx(ctx context.Context, userID uuid.UUID, expectedHash, upgradedHash string) error {
	locked, err := s.store.GetUserPasswordHashByIDForUpdate(ctx, userID)
	if errors.Is(err, errUserNotFound) {
		return userNotFoundError()
	}
	if err != nil {
		return apperr.Internal(fmt.Errorf("lock user %s for login: %w", userID, err))
	}
	if locked.Status == StatusDisabled {
		return accountDisabledError()
	}
	if locked.PasswordHash != expectedHash {
		return apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	if upgradedHash != "" {
		updated, upErr := s.store.UpdateUserPasswordHashIfMatches(ctx, locked.ID, expectedHash, upgradedHash)
		if upErr != nil {
			return apperr.Internal(fmt.Errorf("upgrade password hash %s: %w", locked.ID, upErr))
		}
		if updated == 0 {
			return apperr.Unauthorized(apperr.CodeUnauthorized)
		}
	}
	if err := s.store.UpdateUserLastLogin(ctx, locked.ID); err != nil {
		return apperr.Internal(fmt.Errorf("update last login %s: %w", locked.ID, err))
	}
	return nil
}

func (s *Service) verifyActiveActor(ctx context.Context, actorID *uuid.UUID, sessionID uuid.UUID, lockSession bool) (string, error) {
	if actorID == nil || *actorID == uuid.Nil {
		return "", nil
	}
	actor, err := s.store.GetUserByID(ctx, *actorID)
	if errors.Is(err, errUserNotFound) {
		return "", apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	if err != nil {
		return "", apperr.Internal(fmt.Errorf("load actor %s: %w", *actorID, err))
	}
	if actor.Status == StatusDisabled {
		return "", accountDisabledError()
	}
	if err := s.ensureActiveSession(ctx, actor.ID, sessionID, lockSession); err != nil {
		return "", err
	}
	return actor.Username, nil
}

func (s *Service) lockActiveProfileUser(txCtx context.Context, userID, currentSessionID uuid.UUID, op string) (User, error) {
	user, lockErr := s.store.GetUserByIDForUpdate(txCtx, userID)
	if errors.Is(lockErr, errUserNotFound) {
		return User{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	if lockErr != nil {
		return User{}, apperr.Internal(fmt.Errorf("lock user %s for %s: %w", userID, op, lockErr))
	}
	if user.Status == StatusDisabled {
		return User{}, accountDisabledError()
	}
	if err := s.ensureActiveSession(txCtx, user.ID, currentSessionID, true); err != nil {
		return User{}, err
	}
	return user, nil
}

func (s *Service) resolveValidatedRoles(ctx context.Context, ids []uuid.UUID) ([]RoleRef, bool, error) {
	if len(ids) == 0 {
		return make([]RoleRef, 0), true, nil
	}
	if slices.Contains(ids, uuid.Nil) || s.access == nil {
		return nil, false, nil
	}
	refs, err := s.access.ResolveRoles(ctx, ids)
	if err != nil {
		return nil, false, wrapAppErr(err)
	}
	if len(refs) != len(ids) {
		return nil, false, nil
	}
	return refs, true, nil
}

func (s *Service) attachUserRoles(ctx context.Context, users []UserDetail) error {
	if len(users) == 0 || s.access == nil {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(users))
	for _, u := range users {
		ids = append(ids, u.ID)
	}
	roleMap, err := s.access.ListRolesByUserIDs(ctx, ids)
	if err != nil {
		return wrapAppErr(err)
	}
	for i := range users {
		users[i].Roles = nonNilRoleRefs(roleMap[users[i].ID])
	}
	return nil
}

func (s *Service) getUserRoles(ctx context.Context, userID uuid.UUID) ([]RoleRef, error) {
	if s.access == nil {
		return make([]RoleRef, 0), nil
	}
	m, err := s.access.ListRolesByUserIDs(ctx, []uuid.UUID{userID})
	if err != nil {
		return nil, wrapAppErr(err)
	}
	return nonNilRoleRefs(m[userID]), nil
}

func (s *Service) actorIsSuperAdmin(ctx context.Context, actorID *uuid.UUID) (bool, error) {
	if actorID == nil || *actorID == uuid.Nil || s.access == nil {
		return false, nil
	}
	roles, err := s.getUserRoles(ctx, *actorID)
	if err != nil {
		return false, err
	}
	return hasRoleCode(roles, superAdminRoleCode), nil
}

func (s *Service) ensureOtherActiveSuperAdmin(ctx context.Context, excludeUserID uuid.UUID) error {
	if s.access == nil {
		return nil
	}
	ids, err := s.access.ListUserIDsByRoleCode(ctx, superAdminRoleCode)
	if err != nil {
		return wrapAppErr(err)
	}
	remaining := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if id != excludeUserID {
			remaining = append(remaining, id)
		}
	}
	if len(remaining) == 0 {
		return lastSuperAdminError()
	}
	count, err := s.store.CountActiveUsersByIDs(ctx, remaining)
	if err != nil {
		return apperr.Internal(fmt.Errorf("count remaining active super admins: %w", err))
	}
	if count == 0 {
		return lastSuperAdminError()
	}
	return nil
}

func (s *Service) lookupUsernameBestEffort(ctx context.Context, userID uuid.UUID) string {
	if userID == uuid.Nil {
		return ""
	}
	u, err := s.store.GetUserByID(ctx, userID)
	if err != nil {
		return ""
	}
	return u.Username
}

func (s *Service) resolveAvatarURL(ctx context.Context, fileID *uuid.UUID) *string {
	if s.files == nil || fileID == nil || *fileID == uuid.Nil {
		return nil
	}
	url, err := s.files.SignAvatarURL(ctx, *fileID)
	if err != nil {
		s.log.Warn("sign avatar url failed", "file_id", fileID.String(), "error", err)
		return nil
	}
	if strings.TrimSpace(url) == "" {
		return nil
	}
	return &url
}

func (s *Service) recordAuditEntry(ctx context.Context, entry auditlog.Entry) error {
	if s.audit == nil {
		return nil
	}
	if err := s.audit.Record(ctx, entry); err != nil {
		return apperr.Internal(fmt.Errorf("record audit %s: %w", entry.Action, err))
	}
	return nil
}

func (s *Service) recordAuditBestEffort(ctx context.Context, entry auditlog.Entry) {
	if s.audit == nil {
		return
	}
	if err := s.audit.Record(ctx, entry); err != nil {
		s.log.Warn("record account audit best effort failed", "action", entry.Action, "error", err)
	}
}

func (s *Service) withinTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if s.tx == nil {
		return apperr.Internal(errors.New("account service: tx runner not configured"))
	}
	return wrapAppErr(s.tx.WithinTx(ctx, fn))
}

func wrapAppErr(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := apperr.As(err); ok {
		return err
	}
	return apperr.Internal(err)
}

func cloneUUIDPtr(id *uuid.UUID) *uuid.UUID {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	copied := *id
	return &copied
}

func sameUUIDPtr(a, b *uuid.UUID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func normalizeUsername(raw string) (string, bool) {
	u := strings.ToLower(strings.TrimSpace(raw))
	if len(u) < minUsernameLen || len(u) > maxUsernameLen || !usernamePattern.MatchString(u) {
		return "", false
	}
	return u, true
}

func normalizeEmail(raw string) (string, bool) {
	e := strings.ToLower(strings.TrimSpace(raw))
	if e == "" || len(e) > maxEmailLen {
		return "", false
	}
	addr, err := mail.ParseAddress(e)
	if err != nil || addr.Address != e || !strings.Contains(e, "@") {
		return "", false
	}
	return e, true
}

func normalizeDisplayName(raw, fallback string) (string, bool) {
	d := strings.TrimSpace(raw)
	if !query.IsValidText(d) || utf8.RuneCountInString(d) > maxDisplayRunes {
		return "", false
	}
	if d == "" {
		return fallback, true
	}
	return d, true
}

func validateOptionalEmailAndDisplay(email, displayName *string) (*string, *string, []apperr.FieldError) {
	var (
		fieldErrs   []apperr.FieldError
		nextEmail   *string
		nextDisplay *string
	)
	if email != nil {
		normalized, ok := normalizeEmail(*email)
		if !ok {
			fieldErrs = append(fieldErrs, apperr.FieldError{Field: "email", Message: ErrCodeInvalidEmail})
		} else {
			nextEmail = &normalized
		}
	}
	if displayName != nil {
		trimmed := strings.TrimSpace(*displayName)
		if !query.IsValidText(trimmed) || utf8.RuneCountInString(trimmed) > maxDisplayRunes {
			fieldErrs = append(fieldErrs, apperr.FieldError{Field: "displayName", Message: ErrCodeInvalidDisplay})
		} else {
			nextDisplay = &trimmed
		}
	}
	return nextEmail, nextDisplay, fieldErrs
}

func resolveFinalEmailAndDisplay(existing User, nextEmail, nextDisplay *string) (string, string) {
	finalEmail := existing.Email
	if nextEmail != nil {
		finalEmail = *nextEmail
	}
	finalDisplay := existing.DisplayName
	if nextDisplay != nil {
		if *nextDisplay == "" {
			finalDisplay = existing.Username
		} else {
			finalDisplay = *nextDisplay
		}
	}
	return finalEmail, finalDisplay
}

func hasRoleCode(roles []RoleRef, code string) bool {
	for _, r := range roles {
		if r.Code == code {
			return true
		}
	}
	return false
}

func sortRoleRefs(in []RoleRef) []RoleRef {
	if len(in) == 0 {
		return make([]RoleRef, 0)
	}
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b RoleRef) int {
		if a.IsSystem != b.IsSystem {
			if a.IsSystem {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Code, b.Code)
	})
	return out
}

func sameRoleSet(a, b []RoleRef) bool {
	if len(a) != len(b) {
		return false
	}
	aIDs := make([]string, len(a))
	for i, r := range a {
		aIDs[i] = r.ID.String()
	}
	bIDs := make([]string, len(b))
	for i, r := range b {
		bIDs[i] = r.ID.String()
	}
	slices.Sort(aIDs)
	slices.Sort(bIDs)
	return slices.Equal(aIDs, bIDs)
}

func roleCodes(roles []RoleRef) []string {
	out := make([]string, 0, len(roles))
	for _, r := range roles {
		out = append(out, r.Code)
	}
	slices.Sort(out)
	return out
}

func (s *Service) hashPassword(password, field, op string) (string, error) {
	hash, err := s.hasher.Hash(password)
	if errors.Is(err, security.ErrInvalidPasswordLength) {
		return "", apperr.Validation([]apperr.FieldError{{Field: field, Message: ErrCodeInvalidPassword}})
	}
	if err != nil {
		return "", apperr.Internal(fmt.Errorf("%s: %w", op, err))
	}
	return hash, nil
}

func nonNilRoleRefs(in []RoleRef) []RoleRef {
	if in == nil {
		return make([]RoleRef, 0)
	}
	return in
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
