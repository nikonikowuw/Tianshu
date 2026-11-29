package app

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"tianshu/internal/modules/access"
	"tianshu/internal/modules/auth"
	"tianshu/internal/modules/files"
	"tianshu/internal/modules/identity"
	"tianshu/internal/modules/setup"
	"tianshu/internal/shared/apperr"
)

func TestIdentityFilesAdapterMapsNotFoundToDomainErr(t *testing.T) {
	if got := mapValidateAvatarFileErr(apperr.NotFound(files.ErrCodeNotFound)); got != identity.ErrInvalidAvatarFile {
		t.Fatalf("mapValidateAvatarFileErr(FILES_NOT_FOUND) = %v, want identity.ErrInvalidAvatarFile", got)
	}
	other := apperr.Internal(context.Canceled)
	if got := mapValidateAvatarFileErr(other); got != other {
		t.Fatalf("expected non-not-found error to pass through unchanged, got %v", got)
	}
}

func TestIdentityAccessAdapterMapsMissingRoleToValidationError(t *testing.T) {
	// Verify the adapter maps ACCESS_ROLE_NOT_FOUND into 422 roleIds: USERS_INVALID_ROLE.
	mapped := mapReplaceUserRolesErr(apperr.NotFound(access.ErrCodeRoleNotFound))
	appErr, ok := apperr.As(mapped)
	if !ok || appErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("mapped error = %+v, want 422 VALIDATION_FAILED", mapped)
	}
	if len(appErr.Fields) != 1 || appErr.Fields[0].Field != "roleIds" || appErr.Fields[0].Message != identity.ErrCodeInvalidRole {
		t.Fatalf("unexpected field errors: %+v", appErr.Fields)
	}

	other := apperr.Internal(context.Canceled)
	if got := mapReplaceUserRolesErr(other); got != other {
		t.Fatalf("expected non-role-not-found error to pass through unchanged, got %v", got)
	}
}

func TestToIdentityRoleRefsPreservesFields(t *testing.T) {
	id := uuid.New()
	got := toIdentityRoleRefs([]access.RoleRef{{
		ID:       id,
		Code:     "admin",
		Name:     "Admin",
		NameKey:  "roles.admin",
		IsSystem: true,
	}})
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1", len(got))
	}
	if got[0].ID != id || got[0].Code != "admin" || got[0].Name != "Admin" || got[0].NameKey != "roles.admin" || !got[0].IsSystem {
		t.Fatalf("unexpected converted RoleRef: %+v", got[0])
	}
}

func TestAdaptersRejectNilServices(t *testing.T) {
	ctx := t.Context()
	uid := uuid.New()
	sid := uuid.New()

	assertInternal := func(t *testing.T, name string, err error) {
		t.Helper()
		appErr, ok := apperr.As(err)
		if !ok || appErr.Status != http.StatusInternalServerError || appErr.Code != apperr.CodeInternal {
			t.Fatalf("%s err = %v, want 500 INTERNAL_ERROR", name, err)
		}
	}

	accessAdapter := &identityAccessAdapter{}
	_, err := accessAdapter.ResolveRoles(ctx, []uuid.UUID{uid})
	assertInternal(t, "ResolveRoles", err)
	_, err = accessAdapter.ListRolesByUserIDs(ctx, []uuid.UUID{uid})
	assertInternal(t, "ListRolesByUserIDs", err)
	_, err = accessAdapter.ListUserIDsByRoleIDs(ctx, []uuid.UUID{uid})
	assertInternal(t, "ListUserIDsByRoleIDs", err)
	_, err = accessAdapter.ListUserIDsByRoleCode(ctx, "admin")
	assertInternal(t, "ListUserIDsByRoleCode", err)
	assertInternal(t, "ReplaceUserRoles", accessAdapter.ReplaceUserRoles(ctx, uid, []uuid.UUID{uid}))

	sessionAdapter := &identitySessionAdapter{}
	assertInternal(t, "RevokeAllUserSessions", sessionAdapter.RevokeAllUserSessions(ctx, uid))
	_, err = sessionAdapter.IsSessionActive(ctx, uid, sid)
	assertInternal(t, "IsSessionActive", err)
	_, err = sessionAdapter.LockActiveSessionForShare(ctx, uid, sid)
	assertInternal(t, "LockActiveSessionForShare", err)
	_, err = sessionAdapter.RevokeOtherUserSessions(ctx, uid, sid)
	assertInternal(t, "RevokeOtherUserSessions", err)

	filesAdapter := &identityFilesAdapter{}
	assertInternal(t, "ValidateAndLockAvatarFile", filesAdapter.ValidateAndLockAvatarFile(ctx, uid, uid))
	_, err = filesAdapter.SignAvatarURL(ctx, uid)
	assertInternal(t, "identityFilesAdapter.SignAvatarURL", err)

	signerAdapter := &authAvatarSignerAdapter{}
	_, err = signerAdapter.SignAvatarURL(ctx, uid)
	assertInternal(t, "authAvatarSignerAdapter.SignAvatarURL", err)

	setupAdapter := &setupIdentityAdapter{}
	_, err = setupAdapter.CountUsers(ctx)
	assertInternal(t, "setupIdentityAdapter.CountUsers", err)
	_, err = setupAdapter.CreateInitialAdmin(ctx, setup.CreateAdminParams{})
	assertInternal(t, "setupIdentityAdapter.CreateInitialAdmin", err)

	authIDAdapter := &authIdentityAdapter{}
	_, err = authIDAdapter.GetAuthCredentials(ctx, "admin")
	assertInternal(t, "authIdentityAdapter.GetAuthCredentials", err)
	_, err = authIDAdapter.GetByID(ctx, uid)
	assertInternal(t, "authIdentityAdapter.GetByID", err)
	assertInternal(t, "authIdentityAdapter.CompleteLogin", authIDAdapter.CompleteLogin(ctx, auth.CompleteLoginInput{UserID: uid}))

	authAccAdapter := &authAccessAdapter{}
	_, err = authAccAdapter.GetUserAccess(ctx, uid)
	assertInternal(t, "authAccessAdapter.GetUserAccess", err)

	actorAdapter := &filesActorAdapter{}
	_, err = actorAdapter.ListUsernamesByIDs(ctx, []uuid.UUID{uid})
	assertInternal(t, "filesActorAdapter.ListUsernamesByIDs", err)

	avatarRefAdapter := &filesAvatarRefAdapter{}
	_, err = avatarRefAdapter.IsAvatarFileInUse(ctx, uid)
	assertInternal(t, "filesAvatarRefAdapter.IsAvatarFileInUse", err)
}
