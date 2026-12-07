package app

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"tianshu/internal/modules/access"
	"tianshu/internal/modules/account"
	"tianshu/internal/modules/files"
	"tianshu/internal/modules/navigation"
	"tianshu/internal/modules/setup"
	"tianshu/internal/shared/apperr"
)

// Adapter convention:
//   - Only define an adapter when cross-module DTO translation or error-semantic mapping is needed.
//   - Every adapter holds its wrapped downstream module capabilities in `svc` or `svc<Name>` fields set
//     in the composite literal at construction time and never reassigned afterwards
//     (enforced by TestAppNoAdapterBackfill and TestModuleLayerDAG in arch_test.go).

// Compile-time proof that Layer-1 access satisfies navigation's read-only permission contract.
// No adapter is needed because the method sets match, and navigation never imports access.
var _ navigation.PermissionReader = (*access.AuthorizationService)(nil)

// accountAccessAdapter bridges Layer-1 roles and authorization into Layer-2 account.AccessManager
// with RoleRef DTO translation and 404 -> 422 roleIds validation mapping.
type accountAccessAdapter struct {
	svc     *access.RoleService
	svcAuth *access.AuthorizationService
}

var _ account.AccessManager = (*accountAccessAdapter)(nil)

func (a *accountAccessAdapter) GetUserAccess(ctx context.Context, userID uuid.UUID) (account.UserAccess, error) {
	if a.svcAuth == nil {
		return account.UserAccess{}, apperr.Internal(errors.New("account access adapter: access service not initialized"))
	}
	ua, err := a.svcAuth.GetUserAccess(ctx, userID)
	if err != nil {
		return account.UserAccess{}, err
	}
	return account.UserAccess{
		Roles:       ua.Roles,
		Permissions: ua.Permissions,
	}, nil
}

func (a *accountAccessAdapter) ResolveRoles(ctx context.Context, ids []uuid.UUID) ([]account.RoleRef, error) {
	if a.svc == nil {
		return nil, apperr.Internal(errors.New("account access adapter: access service not initialized"))
	}
	refs, err := a.svc.ResolveRoles(ctx, ids)
	if err != nil {
		return nil, err
	}
	return toAccountRoleRefs(refs), nil
}

func (a *accountAccessAdapter) ListRolesByUserIDs(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID][]account.RoleRef, error) {
	if a.svc == nil {
		return nil, apperr.Internal(errors.New("account access adapter: access service not initialized"))
	}
	m, err := a.svc.ListRolesByUserIDs(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][]account.RoleRef, len(m))
	for uid, refs := range m {
		out[uid] = toAccountRoleRefs(refs)
	}
	return out, nil
}

func (a *accountAccessAdapter) ListUserIDsByRoleIDs(ctx context.Context, roleIDs []uuid.UUID) ([]uuid.UUID, error) {
	if a.svc == nil {
		return nil, apperr.Internal(errors.New("account access adapter: access service not initialized"))
	}
	return a.svc.ListUserIDsByRoleIDs(ctx, roleIDs)
}

func (a *accountAccessAdapter) ListUserIDsByRoleCode(ctx context.Context, code string) ([]uuid.UUID, error) {
	if a.svc == nil {
		return nil, apperr.Internal(errors.New("account access adapter: access service not initialized"))
	}
	return a.svc.ListUserIDsByRoleCode(ctx, code)
}

func (a *accountAccessAdapter) ReplaceUserRoles(ctx context.Context, userID uuid.UUID, roleIDs []uuid.UUID) error {
	if a.svc == nil {
		return apperr.Internal(errors.New("account access adapter: access service not initialized"))
	}
	return mapReplaceUserRolesErr(a.svc.ReplaceUserRoles(ctx, userID, roleIDs))
}

func mapReplaceUserRolesErr(err error) error {
	if appErr, ok := apperr.As(err); ok && appErr.Code == access.ErrCodeRoleNotFound {
		return apperr.Validation([]apperr.FieldError{{
			Field:   "roleIds",
			Message: account.ErrCodeInvalidRole,
		}})
	}
	return err
}

func toAccountRoleRefs(in []access.RoleRef) []account.RoleRef {
	out := make([]account.RoleRef, 0, len(in))
	for _, r := range in {
		out = append(out, account.RoleRef{
			ID:       r.ID,
			Code:     r.Code,
			Name:     r.Name,
			NameKey:  r.NameKey,
			IsSystem: r.IsSystem,
		})
	}
	return out
}

// accountFilesAdapter bridges Layer-1 files.Service into Layer-2 account.AvatarFileManager
// with FILES_NOT_FOUND -> account.ErrInvalidAvatarFile error semantic translation.
type accountFilesAdapter struct {
	svc *files.Service
}

var _ account.AvatarFileManager = (*accountFilesAdapter)(nil)

func (a *accountFilesAdapter) ValidateAndLockAvatarFile(ctx context.Context, fileID, ownerID uuid.UUID) error {
	if a.svc == nil {
		return apperr.Internal(errors.New("account files adapter: files service not initialized"))
	}
	return mapValidateAvatarFileErr(a.svc.ValidateAndLockAvatarFile(ctx, fileID, ownerID))
}

func mapValidateAvatarFileErr(err error) error {
	if appErr, ok := apperr.As(err); ok && appErr.Code == files.ErrCodeNotFound {
		return account.ErrInvalidAvatarFile
	}
	return err
}

func (a *accountFilesAdapter) SignAvatarURL(ctx context.Context, fileID uuid.UUID) (string, error) {
	if a.svc == nil {
		return "", apperr.Internal(errors.New("account files adapter: files service not initialized"))
	}
	return a.svc.SignAvatarURL(ctx, fileID)
}

func (a *accountFilesAdapter) ScheduleAvatarDelete(ctx context.Context, fileID uuid.UUID) error {
	if a.svc == nil {
		return apperr.Internal(errors.New("account files adapter: files service not initialized"))
	}
	return a.svc.ScheduleAvatarDelete(ctx, fileID)
}

// setupAccountAdapter bridges Layer-2 account.Service into Layer-3 setup.IdentityManager.
type setupAccountAdapter struct {
	svc *account.Service
}

var _ setup.IdentityManager = (*setupAccountAdapter)(nil)

func (a *setupAccountAdapter) CountUsers(ctx context.Context) (int64, error) {
	if a.svc == nil {
		return 0, apperr.Internal(errors.New("setup account adapter: account service not initialized"))
	}
	return a.svc.CountUsers(ctx)
}

func (a *setupAccountAdapter) CreateInitialAdmin(ctx context.Context, p setup.CreateAdminParams) (setup.CreatedAdmin, error) {
	if a.svc == nil {
		return setup.CreatedAdmin{}, apperr.Internal(errors.New("setup account adapter: account service not initialized"))
	}
	user, err := a.svc.CreateInitialAdmin(ctx, account.CreateInitialAdminInput{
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
