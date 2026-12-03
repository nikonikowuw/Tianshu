package account

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"tianshu/internal/platform/database"
	"tianshu/internal/platform/security"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
	"tianshu/internal/shared/pagination"
	"tianshu/internal/shared/query"
)

// ListUsers returns a paginated list of non-deleted users with their roles and audit actors.
func (s *Service) ListUsers(ctx context.Context, filter UserListFilter) (pagination.Result[UserDetail], error) {
	q := strings.TrimSpace(filter.Q)
	if !query.IsValidText(q) {
		return pagination.Result[UserDetail]{}, apperr.Validation([]apperr.FieldError{{
			Field:   "q",
			Message: apperr.FieldDefault,
		}})
	}

	pageParams := pagination.Normalize(filter.Pagination.Page, filter.Pagination.PageSize)

	var (
		filterIDs bool
		userIDs   []uuid.UUID
	)
	if len(filter.RoleIDs) > 0 && s.access != nil {
		filterIDs = true
		ids, err := s.access.ListUserIDsByRoleIDs(ctx, query.DedupeUUIDs(filter.RoleIDs))
		if err != nil {
			return pagination.Result[UserDetail]{}, wrapAppErr(err)
		}
		if len(ids) == 0 {
			return pagination.NewResult(make([]UserDetail, 0), 0, pageParams), nil
		}
		userIDs = ids
	}

	listQuery := listUsersQuery{
		Q:         q,
		Statuses:  normalizeStatusesFilter(filter.Statuses),
		FilterIDs: filterIDs,
		IDs:       userIDs,
		Sort:      normalizeUserSort(filter.Sort),
		Order:     normalizeUserOrder(filter.Order),
		Offset:    pageParams.Offset(),
		Limit:     pageParams.Limit(),
	}

	total, err := s.store.CountUsersFiltered(ctx, listQuery)
	if err != nil {
		return pagination.Result[UserDetail]{}, apperr.Internal(fmt.Errorf("count users: %w", err))
	}
	if total == 0 {
		return pagination.NewResult(make([]UserDetail, 0), 0, pageParams), nil
	}

	items, err := s.store.ListUsers(ctx, listQuery)
	if err != nil {
		return pagination.Result[UserDetail]{}, apperr.Internal(fmt.Errorf("list users: %w", err))
	}
	if err := s.attachUserRoles(ctx, items); err != nil {
		return pagination.Result[UserDetail]{}, err
	}
	return pagination.NewResult(items, total, pageParams), nil
}

// GetUser returns a single user detail with roles and audit actors.
func (s *Service) GetUser(ctx context.Context, id uuid.UUID) (UserDetail, error) {
	detail, err := s.store.GetUserDetailByID(ctx, id)
	if errors.Is(err, errUserNotFound) {
		return UserDetail{}, userNotFoundError()
	}
	if err != nil {
		return UserDetail{}, apperr.Internal(fmt.Errorf("get user detail %s: %w", id, err))
	}
	slice := []UserDetail{detail}
	if err := s.attachUserRoles(ctx, slice); err != nil {
		return UserDetail{}, err
	}
	return slice[0], nil
}

// CreateUser creates a new user account, assigns initial roles, and records an audit entry.
func (s *Service) CreateUser(ctx context.Context, input CreateUserInput) (UserDetail, error) {
	validated, err := s.validateCreateUserInput(ctx, input)
	if err != nil {
		return UserDetail{}, err
	}

	needsSuperAdmin := hasRoleCode(validated.roles, superAdminRoleCode)
	// Fast pre-checks before expensive 64 MiB Argon2id hashing; re-verified authoritatively inside tx.
	if _, err := s.verifyActiveActor(ctx, input.ActorID, input.ActorSessionID, false); err != nil {
		return UserDetail{}, err
	}
	if needsSuperAdmin {
		if err := s.ensureActorIsSuperAdmin(ctx, input.ActorID); err != nil {
			return UserDetail{}, err
		}
	}

	hash, hashErr := s.hashPassword(input.Password, "password", "hash user password")
	if hashErr != nil {
		return UserDetail{}, hashErr
	}

	userID, err := uuid.NewV7()
	if err != nil {
		return UserDetail{}, apperr.Internal(fmt.Errorf("generate user uuid: %w", err))
	}

	var created UserDetail
	err = s.withinTx(ctx, func(txCtx context.Context) error {
		detail, txErr := s.createUserInTx(txCtx, userID, hash, validated, input)
		if txErr != nil {
			return txErr
		}
		created = detail
		return nil
	})
	if err != nil {
		return UserDetail{}, err
	}
	return created, nil
}

func (s *Service) createUserInTx(
	txCtx context.Context,
	userID uuid.UUID,
	hash string,
	validated validatedCreateUser,
	input CreateUserInput,
) (UserDetail, error) {
	if err := database.AcquireAdvisoryXactLock(txCtx, usersSuperAdminGuardKey); err != nil {
		return UserDetail{}, apperr.Internal(err)
	}

	actorUsername, err := s.verifyActiveActor(txCtx, input.ActorID, input.ActorSessionID, true)
	if err != nil {
		return UserDetail{}, err
	}
	if hasRoleCode(validated.roles, superAdminRoleCode) {
		if err := s.ensureActorIsSuperAdmin(txCtx, input.ActorID); err != nil {
			return UserDetail{}, err
		}
	}

	user, createErr := s.store.CreateUser(txCtx, createUserRecord{
		ID:           userID,
		Username:     validated.username,
		Email:        validated.email,
		PasswordHash: hash,
		DisplayName:  validated.displayName,
		Status:       validated.status,
		CreatedBy:    ptrToNullUUID(input.ActorID),
		UpdatedBy:    ptrToNullUUID(input.ActorID),
	})
	if errors.Is(createErr, errUsernameConflict) {
		return UserDetail{}, usernameExistsError()
	}
	if errors.Is(createErr, errEmailConflict) {
		return UserDetail{}, emailExistsError()
	}
	if createErr != nil {
		return UserDetail{}, apperr.Internal(fmt.Errorf("create user %s: %w", validated.username, createErr))
	}

	if len(validated.roleIDs) > 0 && s.access != nil {
		if err := s.access.ReplaceUserRoles(txCtx, user.ID, validated.roleIDs); err != nil {
			return UserDetail{}, wrapAppErr(err)
		}
	}

	detail, detailErr := s.store.GetUserDetailByID(txCtx, user.ID)
	if detailErr != nil {
		return UserDetail{}, apperr.Internal(fmt.Errorf("load created user %s: %w", user.ID, detailErr))
	}
	detail.Roles = nonNilRoleRefs(validated.roles)

	if err := s.recordUserCreateAudit(txCtx, user, actorUsername, validated.roles, input); err != nil {
		return UserDetail{}, err
	}
	return detail, nil
}

func (s *Service) recordUserCreateAudit(
	txCtx context.Context,
	user User,
	actorUsername string,
	roles []RoleRef,
	input CreateUserInput,
) error {
	return s.recordAuditEntry(txCtx, auditlog.Entry{
		ActorID:       input.ActorID,
		ActorUsername: actorUsername,
		Action:        auditActionCreate,
		Resource:      auditResourceUser,
		ResourceID:    user.ID.String(),
		Status:        auditStatusSuccess,
		IPAddress:     input.Meta.IPAddress,
		UserAgent:     input.Meta.UserAgent,
		Metadata: map[string]any{
			"username": user.Username,
			"status":   user.Status,
			"roles":    roleCodes(roles),
		},
	})
}

// UpdateUser updates a user's profile, status, password, and/or roles with super-admin and self-operation guards.
func (s *Service) UpdateUser(ctx context.Context, input UpdateUserInput) (UserDetail, error) {
	validated, err := s.validateUpdateUserInput(ctx, input)
	if err != nil {
		return UserDetail{}, err
	}

	var newPasswordHash *string
	if input.Password != nil {
		// Fast actor and target pre-checks before burning 64 MiB Argon2id RAM; re-verified inside tx.
		if _, err := s.verifyActiveActor(ctx, input.ActorID, input.ActorSessionID, false); err != nil {
			return UserDetail{}, err
		}
		if err := s.precheckPasswordResetTarget(ctx, input.UserID, input.ActorID); err != nil {
			return UserDetail{}, err
		}
		hash, hashErr := s.hashPassword(*input.Password, "password", "hash reset password")
		if hashErr != nil {
			return UserDetail{}, hashErr
		}
		newPasswordHash = &hash
	}

	var updated UserDetail
	err = s.withinTx(ctx, func(txCtx context.Context) error {
		detail, txErr := s.updateUserInTx(txCtx, input, validated, newPasswordHash)
		if txErr != nil {
			return txErr
		}
		updated = detail
		return nil
	})
	if err != nil {
		return UserDetail{}, err
	}
	return updated, nil
}

func (s *Service) updateUserInTx(
	txCtx context.Context,
	input UpdateUserInput,
	validated validatedUpdateUser,
	newPasswordHash *string,
) (UserDetail, error) {
	if err := database.AcquireAdvisoryXactLock(txCtx, usersSuperAdminGuardKey); err != nil {
		return UserDetail{}, apperr.Internal(err)
	}

	existing, actorUsername, err := s.lockTargetAndVerifyActor(txCtx, targetLockRequest{
		targetID:       input.UserID,
		actorID:        input.ActorID,
		actorSessionID: input.ActorSessionID,
		op:             "update",
	})
	if err != nil {
		return UserDetail{}, err
	}

	currentRoles, err := s.getUserRoles(txCtx, existing.ID)
	if err != nil {
		return UserDetail{}, err
	}
	finalRoles := currentRoles
	if validated.updateRoles {
		finalRoles = nonNilRoleRefs(validated.roles)
	}
	rolesChanged := validated.updateRoles && !sameRoleSet(currentRoles, finalRoles)

	finalStatus := existing.Status
	if validated.status != nil {
		finalStatus = *validated.status
	}
	if err := s.enforceUserUpdateGuards(txCtx, userUpdateGuardState{
		existing:     existing,
		currentRoles: currentRoles,
		finalRoles:   finalRoles,
		finalStatus:  finalStatus,
		actorID:      input.ActorID,
	}); err != nil {
		return UserDetail{}, err
	}

	finalEmail, finalDisplay := resolveFinalEmailAndDisplay(existing, validated.email, validated.displayName)
	updateIn := applyUserUpdatesInput{
		existing:        existing,
		finalEmail:      finalEmail,
		finalDisplay:    finalDisplay,
		finalStatus:     finalStatus,
		newPasswordHash: newPasswordHash,
		rolesChanged:    rolesChanged,
		validated:       validated,
		input:           input,
	}
	if err := s.applyUserUpdates(txCtx, updateIn); err != nil {
		return UserDetail{}, err
	}

	detail, detailErr := s.store.GetUserDetailByID(txCtx, existing.ID)
	if detailErr != nil {
		return UserDetail{}, apperr.Internal(fmt.Errorf("reload user %s: %w", existing.ID, detailErr))
	}
	detail.Roles = finalRoles

	if err := s.recordUserUpdateAudit(txCtx, actorUsername, updateIn, currentRoles, finalRoles); err != nil {
		return UserDetail{}, err
	}
	return detail, nil
}

func (s *Service) recordUserUpdateAudit(
	txCtx context.Context,
	actorUsername string,
	in applyUserUpdatesInput,
	currentRoles, finalRoles []RoleRef,
) error {
	meta := buildUserUpdateAuditMeta(userUpdateAuditDiff{
		existing:      in.existing,
		finalEmail:    in.finalEmail,
		finalDisplay:  in.finalDisplay,
		finalStatus:   in.finalStatus,
		emailSet:      in.validated.email != nil,
		displaySet:    in.validated.displayName != nil,
		statusSet:     in.validated.status != nil,
		passwordReset: in.newPasswordHash != nil,
		rolesChanged:  in.rolesChanged,
		currentRoles:  currentRoles,
		finalRoles:    finalRoles,
	})
	return s.recordAuditEntry(txCtx, auditlog.Entry{
		ActorID:       in.input.ActorID,
		ActorUsername: actorUsername,
		Action:        auditActionUpdate,
		Resource:      auditResourceUser,
		ResourceID:    in.existing.ID.String(),
		Status:        auditStatusSuccess,
		IPAddress:     in.input.Meta.IPAddress,
		UserAgent:     in.input.Meta.UserAgent,
		Metadata:      meta,
	})
}

type applyUserUpdatesInput struct {
	existing        User
	finalEmail      string
	finalDisplay    string
	finalStatus     string
	newPasswordHash *string
	rolesChanged    bool
	validated       validatedUpdateUser
	input           UpdateUserInput
}

func (s *Service) applyUserUpdates(txCtx context.Context, in applyUserUpdatesInput) error {
	if err := s.store.UpdateUserProfile(txCtx, updateUserProfileRecord{
		ID:          in.existing.ID,
		Email:       in.finalEmail,
		DisplayName: in.finalDisplay,
		Status:      in.finalStatus,
		UpdatedBy:   in.input.ActorID,
	}); err != nil {
		if errors.Is(err, errUserNotFound) {
			return userNotFoundError()
		}
		if errors.Is(err, errEmailConflict) {
			return emailExistsError()
		}
		return apperr.Internal(fmt.Errorf("update user profile %s: %w", in.existing.ID, err))
	}

	if in.newPasswordHash != nil {
		if err := s.store.UpdateUserPasswordWithActor(txCtx, in.existing.ID, *in.newPasswordHash, in.input.ActorID); err != nil {
			return apperr.Internal(fmt.Errorf("reset user password %s: %w", in.existing.ID, err))
		}
	}

	if in.rolesChanged && s.access != nil {
		if err := s.access.ReplaceUserRoles(txCtx, in.existing.ID, in.validated.roleIDs); err != nil {
			return wrapAppErr(err)
		}
	}

	if in.finalStatus == StatusDisabled || in.newPasswordHash != nil {
		if err := s.revokeAllUserSessions(txCtx, in.existing.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) precheckPasswordResetTarget(ctx context.Context, targetID uuid.UUID, actorID *uuid.UUID) error {
	if _, err := s.store.GetUserByID(ctx, targetID); err != nil {
		if errors.Is(err, errUserNotFound) {
			return userNotFoundError()
		}
		return apperr.Internal(fmt.Errorf("precheck target user %s: %w", targetID, err))
	}
	roles, err := s.getUserRoles(ctx, targetID)
	if err != nil {
		return err
	}
	if hasRoleCode(roles, superAdminRoleCode) {
		return s.ensureActorIsSuperAdmin(ctx, actorID)
	}
	return nil
}

func (s *Service) ensureActorIsSuperAdmin(ctx context.Context, actorID *uuid.UUID) error {
	isSuper, err := s.actorIsSuperAdmin(ctx, actorID)
	if err != nil {
		return err
	}
	if !isSuper {
		return superAdminProtectedError()
	}
	return nil
}

// DeleteUser soft-deletes a user, clears role bindings, revokes all sessions, schedules avatar cleanup, and writes an audit entry.
func (s *Service) DeleteUser(ctx context.Context, input DeleteUserInput) error {
	return s.withinTx(ctx, func(txCtx context.Context) error {
		return s.deleteUserInTx(txCtx, input)
	})
}

func (s *Service) deleteUserInTx(txCtx context.Context, input DeleteUserInput) error {
	if err := database.AcquireAdvisoryXactLock(txCtx, usersSuperAdminGuardKey); err != nil {
		return apperr.Internal(err)
	}

	existing, actorUsername, err := s.lockTargetAndVerifyActor(txCtx, targetLockRequest{
		targetID:       input.UserID,
		actorID:        input.ActorID,
		actorSessionID: input.ActorSessionID,
		op:             "delete",
	})
	if err != nil {
		return err
	}
	if input.ActorID != nil && *input.ActorID == existing.ID {
		return selfOperationError()
	}

	currentRoles, err := s.enforceDeleteUserGuards(txCtx, existing, input.ActorID)
	if err != nil {
		return err
	}

	if s.access != nil {
		if err := s.access.ReplaceUserRoles(txCtx, existing.ID, nil); err != nil {
			return wrapAppErr(err)
		}
	}
	if err := s.revokeAllUserSessions(txCtx, existing.ID); err != nil {
		return err
	}
	if err := s.store.SoftDeleteUser(txCtx, existing.ID, input.ActorID); err != nil {
		return apperr.Internal(fmt.Errorf("soft delete user %s: %w", existing.ID, err))
	}
	if s.files != nil && existing.AvatarFileID != nil && *existing.AvatarFileID != uuid.Nil {
		if err := s.files.ScheduleAvatarDelete(txCtx, *existing.AvatarFileID); err != nil {
			return wrapAppErr(err)
		}
	}

	return s.recordAuditEntry(txCtx, auditlog.Entry{
		ActorID:       input.ActorID,
		ActorUsername: actorUsername,
		Action:        auditActionDelete,
		Resource:      auditResourceUser,
		ResourceID:    existing.ID.String(),
		Status:        auditStatusSuccess,
		IPAddress:     input.Meta.IPAddress,
		UserAgent:     input.Meta.UserAgent,
		Metadata: map[string]any{
			"username":     existing.Username,
			"removedRoles": roleCodes(currentRoles),
		},
	})
}

func (s *Service) enforceDeleteUserGuards(txCtx context.Context, existing User, actorID *uuid.UUID) ([]RoleRef, error) {
	currentRoles, err := s.getUserRoles(txCtx, existing.ID)
	if err != nil {
		return nil, err
	}
	if hasRoleCode(currentRoles, superAdminRoleCode) {
		if err := s.ensureActorIsSuperAdmin(txCtx, actorID); err != nil {
			return nil, err
		}
		if existing.Status == StatusActive {
			if err := s.ensureOtherActiveSuperAdmin(txCtx, existing.ID); err != nil {
				return nil, err
			}
		}
	}
	return currentRoles, nil
}

type validatedCreateUser struct {
	username    string
	email       string
	displayName string
	status      string
	roleIDs     []uuid.UUID
	roles       []RoleRef
}

func (s *Service) validateCreateUserInput(ctx context.Context, input CreateUserInput) (validatedCreateUser, error) {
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
	status := strings.TrimSpace(input.Status)
	if status == "" {
		status = StatusActive
	}
	if status != StatusActive && status != StatusDisabled {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "status", Message: ErrCodeInvalidStatus})
	}
	if err := security.ValidatePasswordLength(input.Password); errors.Is(err, security.ErrInvalidPasswordLength) {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "password", Message: ErrCodeInvalidPassword})
	}

	roleIDs := query.DedupeUUIDs(input.RoleIDs)
	resolvedRoles, rolesValid, roleErr := s.resolveValidatedRoles(ctx, roleIDs)
	if roleErr != nil {
		return validatedCreateUser{}, roleErr
	}
	if !rolesValid {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "roleIds", Message: ErrCodeInvalidRole})
	}

	if len(fieldErrs) > 0 {
		return validatedCreateUser{}, apperr.Validation(fieldErrs)
	}
	return validatedCreateUser{
		username:    username,
		email:       email,
		displayName: displayName,
		status:      status,
		roleIDs:     roleIDs,
		roles:       sortRoleRefs(resolvedRoles),
	}, nil
}

type validatedUpdateUser struct {
	email       *string
	displayName *string
	status      *string
	updateRoles bool
	roleIDs     []uuid.UUID
	roles       []RoleRef
}

func (s *Service) validateUpdateUserInput(ctx context.Context, input UpdateUserInput) (validatedUpdateUser, error) {
	nextEmail, nextDisplay, fieldErrs := validateOptionalEmailAndDisplay(input.Email, input.DisplayName)

	var nextStatus *string
	if input.Status != nil {
		st := strings.TrimSpace(*input.Status)
		if st != StatusActive && st != StatusDisabled {
			fieldErrs = append(fieldErrs, apperr.FieldError{Field: "status", Message: ErrCodeInvalidStatus})
		} else {
			nextStatus = &st
		}
	}

	if input.Password != nil {
		if err := security.ValidatePasswordLength(*input.Password); errors.Is(err, security.ErrInvalidPasswordLength) {
			fieldErrs = append(fieldErrs, apperr.FieldError{Field: "password", Message: ErrCodeInvalidPassword})
		}
	}

	var (
		nextRoleIDs   []uuid.UUID
		resolvedRoles []RoleRef
		updateRoles   bool
	)
	if input.RoleIDs != nil {
		updateRoles = true
		nextRoleIDs = query.DedupeUUIDs(*input.RoleIDs)
		var (
			rolesValid bool
			roleErr    error
		)
		resolvedRoles, rolesValid, roleErr = s.resolveValidatedRoles(ctx, nextRoleIDs)
		if roleErr != nil {
			return validatedUpdateUser{}, roleErr
		}
		if !rolesValid {
			fieldErrs = append(fieldErrs, apperr.FieldError{Field: "roleIds", Message: ErrCodeInvalidRole})
		}
	}

	if len(fieldErrs) > 0 {
		return validatedUpdateUser{}, apperr.Validation(fieldErrs)
	}
	return validatedUpdateUser{
		email:       nextEmail,
		displayName: nextDisplay,
		status:      nextStatus,
		updateRoles: updateRoles,
		roleIDs:     nextRoleIDs,
		roles:       sortRoleRefs(resolvedRoles),
	}, nil
}

type userUpdateGuardState struct {
	existing     User
	currentRoles []RoleRef
	finalRoles   []RoleRef
	finalStatus  string
	actorID      *uuid.UUID
}

func (s *Service) enforceUserUpdateGuards(ctx context.Context, st userUpdateGuardState) error {
	targetIsSuper := hasRoleCode(st.currentRoles, superAdminRoleCode)
	nextIsSuper := hasRoleCode(st.finalRoles, superAdminRoleCode)

	if st.actorID != nil && *st.actorID == st.existing.ID {
		if st.finalStatus == StatusDisabled {
			return selfOperationError()
		}
		if targetIsSuper && !nextIsSuper {
			return selfOperationError()
		}
	}

	if targetIsSuper || nextIsSuper {
		isSuper, err := s.actorIsSuperAdmin(ctx, st.actorID)
		if err != nil {
			return err
		}
		if !isSuper {
			return superAdminProtectedError()
		}
	}

	wasActiveSuper := st.existing.Status == StatusActive && targetIsSuper
	willBeActiveSuper := st.finalStatus == StatusActive && nextIsSuper
	if wasActiveSuper && !willBeActiveSuper {
		if err := s.ensureOtherActiveSuperAdmin(ctx, st.existing.ID); err != nil {
			return err
		}
	}
	return nil
}

type userUpdateAuditDiff struct {
	existing      User
	finalEmail    string
	finalDisplay  string
	finalStatus   string
	emailSet      bool
	displaySet    bool
	statusSet     bool
	passwordReset bool
	rolesChanged  bool
	currentRoles  []RoleRef
	finalRoles    []RoleRef
}

func buildUserUpdateAuditMeta(d userUpdateAuditDiff) map[string]any {
	changed := make([]string, 0, 5)
	meta := map[string]any{"username": d.existing.Username}
	if d.emailSet && d.finalEmail != d.existing.Email {
		changed = append(changed, "email")
	}
	if d.displaySet && d.finalDisplay != d.existing.DisplayName {
		changed = append(changed, "displayName")
	}
	if d.statusSet && d.finalStatus != d.existing.Status {
		changed = append(changed, "status")
		meta["status"] = map[string]string{"from": d.existing.Status, "to": d.finalStatus}
	}
	if d.passwordReset {
		changed = append(changed, "password")
		meta["passwordReset"] = true
	}
	if d.rolesChanged {
		changed = append(changed, "roles")
		meta["roles"] = map[string]any{
			"before": roleCodes(d.currentRoles),
			"after":  roleCodes(d.finalRoles),
		}
	}
	meta["changedFields"] = changed
	return meta
}

type targetLockRequest struct {
	targetID       uuid.UUID
	actorID        *uuid.UUID
	actorSessionID uuid.UUID
	op             string
}

func (s *Service) lockTargetAndVerifyActor(txCtx context.Context, req targetLockRequest) (User, string, error) {
	if req.actorID != nil && *req.actorID == req.targetID {
		// Self-mutation locks the user row before FOR SHARE on user_sessions, matching /profile* lock order.
		existing, err := s.lockActiveProfileUser(txCtx, req.targetID, req.actorSessionID, req.op)
		if err != nil {
			return User{}, "", err
		}
		return existing, existing.Username, nil
	}

	actorUsername, err := s.verifyActiveActor(txCtx, req.actorID, req.actorSessionID, true)
	if err != nil {
		return User{}, "", err
	}

	existing, lockErr := s.store.GetUserByIDForUpdate(txCtx, req.targetID)
	if errors.Is(lockErr, errUserNotFound) {
		return User{}, "", userNotFoundError()
	}
	if lockErr != nil {
		return User{}, "", apperr.Internal(fmt.Errorf("lock user %s for %s: %w", req.targetID, req.op, lockErr))
	}
	return existing, actorUsername, nil
}

func normalizeStatusesFilter(in []string) []string {
	if len(in) == 0 {
		return make([]string, 0)
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == StatusActive || s == StatusDisabled {
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	return out
}

func isAllowedUserSort(sort string) bool {
	switch sort {
	case "created_at", "updated_at", "username", "last_login_at":
		return true
	default:
		return false
	}
}

func normalizeUserSort(sort string) string {
	if isAllowedUserSort(sort) {
		return sort
	}
	return "created_at"
}

func normalizeUserOrder(order string) string {
	if strings.EqualFold(order, "asc") {
		return "asc"
	}
	return "desc"
}
