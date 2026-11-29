package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"tianshu/internal/platform/security"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
)

// GetProfile returns the authenticated user's profile including localized roles and signed avatar URL.
func (s *Service) GetProfile(ctx context.Context, userID, currentSessionID uuid.UUID) (Profile, error) {
	detail, err := s.store.GetUserDetailByID(ctx, userID)
	if errors.Is(err, errUserNotFound) {
		return Profile{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	if err != nil {
		return Profile{}, apperr.Internal(fmt.Errorf("get profile %s: %w", userID, err))
	}
	if detail.Status == StatusDisabled {
		return Profile{}, accountDisabledError()
	}
	if err := s.ensureActiveSession(ctx, userID, currentSessionID, false); err != nil {
		return Profile{}, err
	}

	slice := []UserDetail{detail}
	if err := s.attachUserRoles(ctx, slice); err != nil {
		return Profile{}, err
	}
	return s.toProfile(ctx, slice[0]), nil
}

// UpdateProfile updates the authenticated user's display name, email, and/or avatar with FOR SHARE file locking.
func (s *Service) UpdateProfile(ctx context.Context, input UpdateProfileInput) (Profile, error) {
	nextEmail, nextDisplay, fieldErrs := validateOptionalEmailAndDisplay(input.Email, input.DisplayName)
	if len(fieldErrs) > 0 {
		return Profile{}, apperr.Validation(fieldErrs)
	}

	var updated UserDetail
	err := s.withinTx(ctx, func(txCtx context.Context) error {
		detail, txErr := s.updateProfileInTx(txCtx, input, nextEmail, nextDisplay)
		if txErr != nil {
			return txErr
		}
		updated = detail
		return nil
	})
	if err != nil {
		return Profile{}, err
	}
	return s.toProfile(ctx, updated), nil
}

func (s *Service) updateProfileInTx(
	txCtx context.Context,
	input UpdateProfileInput,
	nextEmail, nextDisplay *string,
) (UserDetail, error) {
	existing, err := s.lockActiveProfileUser(txCtx, input.UserID, input.CurrentSessionID, "profile update")
	if err != nil {
		return UserDetail{}, err
	}

	finalEmail, finalDisplay := resolveFinalEmailAndDisplay(existing, nextEmail, nextDisplay)
	finalAvatar, avatarChanged, err := s.resolveProfileAvatar(txCtx, existing, input.AvatarFileID, input.ClearAvatar)
	if err != nil {
		return UserDetail{}, err
	}

	if err := s.store.UpdateOwnProfile(txCtx, updateOwnProfileRecord{
		ID:           existing.ID,
		Email:        finalEmail,
		DisplayName:  finalDisplay,
		AvatarFileID: finalAvatar,
	}); err != nil {
		if errors.Is(err, errUserNotFound) {
			return UserDetail{}, apperr.Unauthorized(apperr.CodeUnauthorized)
		}
		if errors.Is(err, errEmailConflict) {
			return UserDetail{}, emailExistsError()
		}
		return UserDetail{}, apperr.Internal(fmt.Errorf("update own profile %s: %w", existing.ID, err))
	}

	detail, detailErr := s.store.GetUserDetailByID(txCtx, existing.ID)
	if detailErr != nil {
		return UserDetail{}, apperr.Internal(fmt.Errorf("reload profile %s: %w", existing.ID, detailErr))
	}
	slice := []UserDetail{detail}
	if err := s.attachUserRoles(txCtx, slice); err != nil {
		return UserDetail{}, err
	}

	changed := collectProfileChangedFields(existing, nextEmail, finalEmail, nextDisplay, finalDisplay, avatarChanged)
	actorID := existing.ID
	if err := s.recordAuditEntry(txCtx, auditlog.Entry{
		ActorID:       &actorID,
		ActorUsername: existing.Username,
		Action:        auditActionProfileUpdate,
		Resource:      auditResourceUser,
		ResourceID:    existing.ID.String(),
		Status:        auditStatusSuccess,
		IPAddress:     input.Meta.IPAddress,
		UserAgent:     input.Meta.UserAgent,
		Metadata:      map[string]any{"changedFields": changed},
	}); err != nil {
		return UserDetail{}, err
	}
	return slice[0], nil
}

func collectProfileChangedFields(
	existing User,
	nextEmail *string,
	finalEmail string,
	nextDisplay *string,
	finalDisplay string,
	avatarChanged bool,
) []string {
	changed := make([]string, 0, 3)
	if nextEmail != nil && finalEmail != existing.Email {
		changed = append(changed, "email")
	}
	if nextDisplay != nil && finalDisplay != existing.DisplayName {
		changed = append(changed, "displayName")
	}
	if avatarChanged {
		changed = append(changed, "avatarFileId")
	}
	return changed
}

// ChangePassword verifies the caller's current password, stores the new Argon2id hash,
// and optionally revokes all other active sessions.
func (s *Service) ChangePassword(ctx context.Context, input ChangePasswordInput) (ChangePasswordResult, error) {
	if err := validateChangePasswordInput(input); err != nil {
		return ChangePasswordResult{}, err
	}

	creds, err := s.verifyCurrentPasswordSnapshot(ctx, input)
	if err != nil {
		return ChangePasswordResult{}, err
	}

	newHash, hashErr := s.hashPassword(input.NewPassword, "newPassword", fmt.Sprintf("hash new password %s", input.UserID))
	if hashErr != nil {
		return ChangePasswordResult{}, hashErr
	}

	revokeOthers := input.RevokeOtherSessions == nil || *input.RevokeOtherSessions
	var (
		revokedCount      int64
		stalePasswordHash bool
	)
	err = s.withinTx(ctx, func(txCtx context.Context) error {
		n, stale, txErr := s.changePasswordInTx(txCtx, input, creds.PasswordHash, newHash, revokeOthers)
		stalePasswordHash = stale
		if txErr != nil {
			return txErr
		}
		revokedCount = n
		return nil
	})
	if err != nil {
		if stalePasswordHash {
			s.recordPasswordFailureAudit(ctx, creds, input.Meta, "password_changed_concurrently")
		}
		return ChangePasswordResult{}, err
	}
	return ChangePasswordResult{RevokedSessions: revokedCount}, nil
}

func (s *Service) changePasswordInTx(
	txCtx context.Context,
	input ChangePasswordInput,
	expectedHash, newHash string,
	revokeOthers bool,
) (int64, bool, error) {
	locked, lockErr := s.store.GetUserPasswordHashByIDForUpdate(txCtx, input.UserID)
	if errors.Is(lockErr, errUserNotFound) {
		return 0, false, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	if lockErr != nil {
		return 0, false, apperr.Internal(fmt.Errorf("lock user %s for password change: %w", input.UserID, lockErr))
	}
	if locked.Status == StatusDisabled {
		return 0, false, accountDisabledError()
	}
	if err := s.ensureActiveSession(txCtx, locked.ID, input.CurrentSessionID, true); err != nil {
		return 0, false, err
	}
	if locked.PasswordHash != expectedHash {
		return 0, true, invalidCurrentPasswordError()
	}

	actorID := locked.ID
	if err := s.store.UpdateUserPasswordWithActor(txCtx, locked.ID, newHash, &actorID); err != nil {
		return 0, false, apperr.Internal(fmt.Errorf("update own password %s: %w", locked.ID, err))
	}
	var revokedCount int64
	if revokeOthers && s.sessions != nil {
		n, revErr := s.sessions.RevokeOtherUserSessions(txCtx, locked.ID, input.CurrentSessionID)
		if revErr != nil {
			return 0, false, wrapAppErr(revErr)
		}
		revokedCount = n
	}
	if err := s.recordAuditEntry(txCtx, auditlog.Entry{
		ActorID:       &actorID,
		ActorUsername: locked.Username,
		Action:        auditActionProfileChangePassword,
		Resource:      auditResourceUser,
		ResourceID:    locked.ID.String(),
		Status:        auditStatusSuccess,
		IPAddress:     input.Meta.IPAddress,
		UserAgent:     input.Meta.UserAgent,
		Metadata: map[string]any{
			"revokeOtherSessions": revokeOthers,
			"revokedSessionCount": revokedCount,
		},
	}); err != nil {
		return 0, false, err
	}
	return revokedCount, false, nil
}

func (s *Service) resolveProfileAvatar(
	txCtx context.Context,
	existing User,
	requestedID *uuid.UUID,
	clearAvatar bool,
) (*uuid.UUID, bool, error) {
	finalAvatar := cloneUUIDPtr(existing.AvatarFileID)
	switch {
	case clearAvatar:
		return nil, existing.AvatarFileID != nil, nil
	case requestedID != nil && !sameUUIDPtr(existing.AvatarFileID, requestedID):
		if s.files == nil {
			return nil, false, apperr.Validation([]apperr.FieldError{{
				Field:   "avatarFileId",
				Message: ErrCodeProfileInvalidAvatar,
			}})
		}
		if err := s.files.ValidateAndLockAvatarFile(txCtx, *requestedID, existing.ID); err != nil {
			if errors.Is(err, ErrInvalidAvatarFile) {
				return nil, false, apperr.Validation([]apperr.FieldError{{
					Field:   "avatarFileId",
					Message: ErrCodeProfileInvalidAvatar,
				}})
			}
			return nil, false, wrapAppErr(err)
		}
		return cloneUUIDPtr(requestedID), true, nil
	default:
		return finalAvatar, false, nil
	}
}

func validateChangePasswordInput(input ChangePasswordInput) error {
	var fieldErrs []apperr.FieldError
	if input.CurrentPassword == "" {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "currentPassword", Message: apperr.FieldRequired})
	}
	if err := security.ValidatePasswordLength(input.NewPassword); errors.Is(err, security.ErrInvalidPasswordLength) {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "newPassword", Message: ErrCodeInvalidPassword})
	}
	if len(fieldErrs) > 0 {
		return apperr.Validation(fieldErrs)
	}
	return nil
}

func (s *Service) verifyCurrentPasswordSnapshot(ctx context.Context, input ChangePasswordInput) (userPasswordRecord, error) {
	creds, err := s.store.GetUserPasswordHashByID(ctx, input.UserID)
	if errors.Is(err, errUserNotFound) {
		return userPasswordRecord{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}
	if err != nil {
		return userPasswordRecord{}, apperr.Internal(fmt.Errorf("load password hash %s: %w", input.UserID, err))
	}
	if creds.Status == StatusDisabled {
		return userPasswordRecord{}, accountDisabledError()
	}
	if err := s.ensureActiveSession(ctx, creds.ID, input.CurrentSessionID, false); err != nil {
		return userPasswordRecord{}, err
	}

	matched, _, verifyErr := s.hasher.Verify(input.CurrentPassword, creds.PasswordHash)
	if verifyErr != nil {
		return userPasswordRecord{}, apperr.Internal(fmt.Errorf("verify current password %s: %w", creds.ID, verifyErr))
	}
	if !matched {
		s.recordPasswordFailureAudit(ctx, creds, input.Meta, "invalid_current_password")
		return userPasswordRecord{}, invalidCurrentPasswordError()
	}

	if input.NewPassword == input.CurrentPassword {
		return userPasswordRecord{}, apperr.Validation([]apperr.FieldError{{
			Field:   "newPassword",
			Message: ErrCodeProfilePasswordUnchanged,
		}})
	}
	return creds, nil
}

func (s *Service) recordPasswordFailureAudit(ctx context.Context, creds userPasswordRecord, meta RequestMeta, reason string) {
	actorID := creds.ID
	s.recordAuditBestEffort(ctx, auditlog.Entry{
		ActorID:       &actorID,
		ActorUsername: creds.Username,
		Action:        auditActionProfileChangePassword,
		Resource:      auditResourceUser,
		ResourceID:    creds.ID.String(),
		Status:        auditStatusFailure,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
		Metadata: map[string]any{
			"reason": reason,
		},
	})
}

func (s *Service) toProfile(ctx context.Context, detail UserDetail) Profile {
	var avatarURL *string
	if s.files != nil && detail.AvatarFileID != nil && *detail.AvatarFileID != uuid.Nil {
		url, err := s.files.SignAvatarURL(ctx, *detail.AvatarFileID)
		if err != nil {
			s.log.Warn("sign profile avatar url failed", "user_id", detail.ID.String(), "file_id", detail.AvatarFileID.String(), "error", err)
		} else if strings.TrimSpace(url) != "" {
			avatarURL = &url
		}
	}
	return Profile{
		ID:           detail.ID,
		Username:     detail.Username,
		Email:        detail.Email,
		DisplayName:  detail.DisplayName,
		AvatarFileID: cloneUUIDPtr(detail.AvatarFileID),
		AvatarURL:    avatarURL,
		Status:       detail.Status,
		LastLoginAt:  detail.LastLoginAt,
		Roles:        nonNilRoleRefs(detail.Roles),
		CreatedAt:    detail.CreatedAt,
		UpdatedAt:    detail.UpdatedAt,
	}
}
