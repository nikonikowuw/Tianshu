package app

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"tianshu/internal/modules/access"
	"tianshu/internal/modules/auth"
	"tianshu/internal/modules/files"
	"tianshu/internal/modules/identity"
	"tianshu/internal/modules/setup"
	"tianshu/internal/shared/apperr"
)

// Adapter convention: every adapter holds its wrapped module component in a field named `svc`
// that is set in the composite literal at construction time and never reassigned afterwards
// (enforced by TestAppNoAdapterBackfill in arch_test.go).

// setupIdentityAdapter bridges identity.Service into setup.IdentityManager without coupling modules.
type setupIdentityAdapter struct {
	svc *identity.Service
}

var _ setup.IdentityManager = (*setupIdentityAdapter)(nil)

func (a *setupIdentityAdapter) CountUsers(ctx context.Context) (int64, error) {
	if a.svc == nil {
		return 0, apperr.Internal(errors.New("setup identity adapter: identity service not initialized"))
	}
	return a.svc.CountUsers(ctx)
}

func (a *setupIdentityAdapter) CreateInitialAdmin(ctx context.Context, p setup.CreateAdminParams) (setup.CreatedAdmin, error) {
	if a.svc == nil {
		return setup.CreatedAdmin{}, apperr.Internal(errors.New("setup identity adapter: identity service not initialized"))
	}
	user, err := a.svc.CreateInitialAdmin(ctx, identity.CreateInitialAdminInput{
		Username:    p.Username,
		Email:       p.Email,
		DisplayName: p.DisplayName,
		Password:    p.Password,
	})
	if err != nil {
		return setup.CreatedAdmin{}, err
	}
	return setup.CreatedAdmin{
		ID:          user.ID,
		Username:    user.Username,
		Email:       user.Email,
		DisplayName: user.DisplayName,
	}, nil
}

// authIdentityAdapter bridges identity.Service into auth.IdentityProvider.
type authIdentityAdapter struct {
	svc *identity.Service
}

var _ auth.IdentityProvider = (*authIdentityAdapter)(nil)

func (a *authIdentityAdapter) GetAuthCredentials(ctx context.Context, identifier string) (auth.UserCredentials, error) {
	if a.svc == nil {
		return auth.UserCredentials{}, apperr.Internal(errors.New("auth identity adapter: identity service not initialized"))
	}
	creds, err := a.svc.GetAuthCredentials(ctx, identifier)
	if err != nil {
		return auth.UserCredentials{}, err
	}
	return auth.UserCredentials{
		User: auth.User{
			ID:           creds.ID,
			Username:     creds.Username,
			Email:        creds.Email,
			DisplayName:  creds.DisplayName,
			AvatarFileID: creds.AvatarFileID,
			Status:       creds.Status,
		},
		PasswordHash: creds.PasswordHash,
	}, nil
}

func (a *authIdentityAdapter) GetByID(ctx context.Context, userID uuid.UUID) (auth.User, error) {
	if a.svc == nil {
		return auth.User{}, apperr.Internal(errors.New("auth identity adapter: identity service not initialized"))
	}
	u, err := a.svc.GetByID(ctx, userID)
	if err != nil {
		return auth.User{}, err
	}
	return auth.User{
		ID:           u.ID,
		Username:     u.Username,
		Email:        u.Email,
		DisplayName:  u.DisplayName,
		AvatarFileID: u.AvatarFileID,
		Status:       u.Status,
	}, nil
}

func (a *authIdentityAdapter) CompleteLogin(ctx context.Context, input auth.CompleteLoginInput) error {
	if a.svc == nil {
		return apperr.Internal(errors.New("auth identity adapter: identity service not initialized"))
	}
	return a.svc.CompleteLogin(ctx, identity.CompleteLoginInput{
		UserID:               input.UserID,
		ExpectedPasswordHash: input.ExpectedPasswordHash,
		UpgradedPasswordHash: input.UpgradedPasswordHash,
	})
}

// authAccessAdapter bridges access.Service into auth.AccessProvider.
type authAccessAdapter struct {
	svc *access.Service
}

var _ auth.AccessProvider = (*authAccessAdapter)(nil)

func (a *authAccessAdapter) GetUserAccess(ctx context.Context, userID uuid.UUID) (auth.UserAccess, error) {
	if a.svc == nil {
		return auth.UserAccess{}, apperr.Internal(errors.New("auth access adapter: access service not initialized"))
	}
	ua, err := a.svc.GetUserAccess(ctx, userID)
	if err != nil {
		return auth.UserAccess{}, err
	}
	return auth.UserAccess{
		Roles:       ua.Roles,
		Permissions: ua.Permissions,
	}, nil
}

// identityAccessAdapter bridges access.Service into identity.RoleManager.
type identityAccessAdapter struct {
	svc *access.Service
}

var _ identity.RoleManager = (*identityAccessAdapter)(nil)

func (a *identityAccessAdapter) ResolveRoles(ctx context.Context, ids []uuid.UUID) ([]identity.RoleRef, error) {
	if a.svc == nil {
		return nil, apperr.Internal(errors.New("identity access adapter: access service not initialized"))
	}
	refs, err := a.svc.ResolveRoles(ctx, ids)
	if err != nil {
		return nil, err
	}
	return toIdentityRoleRefs(refs), nil
}

func (a *identityAccessAdapter) ListRolesByUserIDs(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID][]identity.RoleRef, error) {
	if a.svc == nil {
		return nil, apperr.Internal(errors.New("identity access adapter: access service not initialized"))
	}
	m, err := a.svc.ListRolesByUserIDs(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][]identity.RoleRef, len(m))
	for uid, refs := range m {
		out[uid] = toIdentityRoleRefs(refs)
	}
	return out, nil
}

func (a *identityAccessAdapter) ListUserIDsByRoleIDs(ctx context.Context, roleIDs []uuid.UUID) ([]uuid.UUID, error) {
	if a.svc == nil {
		return nil, apperr.Internal(errors.New("identity access adapter: access service not initialized"))
	}
	return a.svc.ListUserIDsByRoleIDs(ctx, roleIDs)
}

func (a *identityAccessAdapter) ListUserIDsByRoleCode(ctx context.Context, code string) ([]uuid.UUID, error) {
	if a.svc == nil {
		return nil, apperr.Internal(errors.New("identity access adapter: access service not initialized"))
	}
	return a.svc.ListUserIDsByRoleCode(ctx, code)
}

func (a *identityAccessAdapter) ReplaceUserRoles(ctx context.Context, userID uuid.UUID, roleIDs []uuid.UUID) error {
	if a.svc == nil {
		return apperr.Internal(errors.New("identity access adapter: access service not initialized"))
	}
	return mapReplaceUserRolesErr(a.svc.ReplaceUserRoles(ctx, userID, roleIDs))
}

func mapReplaceUserRolesErr(err error) error {
	if appErr, ok := apperr.As(err); ok && appErr.Code == access.ErrCodeRoleNotFound {
		return apperr.Validation([]apperr.FieldError{{
			Field:   "roleIds",
			Message: identity.ErrCodeInvalidRole,
		}})
	}
	return err
}

func toIdentityRoleRefs(in []access.RoleRef) []identity.RoleRef {
	out := make([]identity.RoleRef, 0, len(in))
	for _, r := range in {
		out = append(out, identity.RoleRef{
			ID:       r.ID,
			Code:     r.Code,
			Name:     r.Name,
			NameKey:  r.NameKey,
			IsSystem: r.IsSystem,
		})
	}
	return out
}

// identitySessionAdapter bridges auth.SessionRegistry into identity.SessionManager.
// SessionRegistry has no identity dependency, so it is constructed first and never backfilled.
type identitySessionAdapter struct {
	svc *auth.SessionRegistry
}

var _ identity.SessionManager = (*identitySessionAdapter)(nil)

func (a *identitySessionAdapter) RevokeAllUserSessions(ctx context.Context, userID uuid.UUID) error {
	if a.svc == nil {
		return apperr.Internal(errors.New("identity session adapter: auth session registry not initialized"))
	}
	return a.svc.RevokeAllUserSessions(ctx, userID)
}

func (a *identitySessionAdapter) IsSessionActive(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	if a.svc == nil {
		return false, apperr.Internal(errors.New("identity session adapter: auth session registry not initialized"))
	}
	return a.svc.IsSessionActive(ctx, userID, sessionID)
}

func (a *identitySessionAdapter) LockActiveSessionForShare(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	if a.svc == nil {
		return false, apperr.Internal(errors.New("identity session adapter: auth session registry not initialized"))
	}
	return a.svc.LockActiveSessionForShare(ctx, userID, sessionID)
}

func (a *identitySessionAdapter) RevokeOtherUserSessions(ctx context.Context, userID, keepSessionID uuid.UUID) (int64, error) {
	if a.svc == nil {
		return 0, apperr.Internal(errors.New("identity session adapter: auth session registry not initialized"))
	}
	return a.svc.RevokeOtherUserSessions(ctx, userID, keepSessionID)
}

// identityFilesAdapter bridges files.AvatarGateway into identity.AvatarFileManager.
// AvatarGateway has no identity dependency, so it is constructed first and never backfilled.
type identityFilesAdapter struct {
	svc *files.AvatarGateway
}

var _ identity.AvatarFileManager = (*identityFilesAdapter)(nil)

func (a *identityFilesAdapter) ValidateAndLockAvatarFile(ctx context.Context, fileID, ownerID uuid.UUID) error {
	if a.svc == nil {
		return apperr.Internal(errors.New("identity files adapter: files avatar gateway not initialized"))
	}
	return mapValidateAvatarFileErr(a.svc.ValidateAndLockAvatarFile(ctx, fileID, ownerID))
}

func mapValidateAvatarFileErr(err error) error {
	if appErr, ok := apperr.As(err); ok && appErr.Code == files.ErrCodeNotFound {
		return identity.ErrInvalidAvatarFile
	}
	return err
}

func (a *identityFilesAdapter) SignAvatarURL(ctx context.Context, fileID uuid.UUID) (string, error) {
	if a.svc == nil {
		return "", apperr.Internal(errors.New("identity files adapter: files avatar gateway not initialized"))
	}
	return a.svc.SignAvatarURL(ctx, fileID)
}

// files.AvatarGateway satisfies auth.AvatarURLSigner directly; no adapter is needed.
var _ auth.AvatarURLSigner = (*files.AvatarGateway)(nil)

// filesActorAdapter bridges identity.Service into files.ActorResolver.
type filesActorAdapter struct {
	svc *identity.Service
}

var _ files.ActorResolver = (*filesActorAdapter)(nil)

func (a *filesActorAdapter) ListUsernamesByIDs(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	if a.svc == nil {
		return nil, apperr.Internal(errors.New("files actor adapter: identity service not initialized"))
	}
	return a.svc.ListUsernamesByIDs(ctx, userIDs)
}

// filesAvatarRefAdapter bridges identity.Service into files.AvatarRefChecker.
type filesAvatarRefAdapter struct {
	svc *identity.Service
}

var _ files.AvatarRefChecker = (*filesAvatarRefAdapter)(nil)

func (a *filesAvatarRefAdapter) IsAvatarFileInUse(ctx context.Context, fileID uuid.UUID) (bool, error) {
	if a.svc == nil {
		return false, apperr.Internal(errors.New("files avatar ref adapter: identity service not initialized"))
	}
	return a.svc.IsAvatarFileInUse(ctx, fileID)
}
