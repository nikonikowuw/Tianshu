package account

import (
	"errors"
	"net/http"

	"tianshu/internal/shared/apperr"
)

// Domain error codes owned by the account module.
const (
	ErrCodeInvalidCredentials          = "AUTH_INVALID_CREDENTIALS"
	ErrCodeAccountDisabled             = "AUTH_ACCOUNT_DISABLED"
	ErrCodeTokenExpired                = "AUTH_TOKEN_EXPIRED"
	ErrCodeRefreshReused               = "AUTH_REFRESH_REUSED"
	ErrCodeOriginRejected              = "AUTH_ORIGIN_REJECTED"
	ErrCodeProfileSessionNotFound      = "PROFILE_SESSION_NOT_FOUND"
	ErrCodeProfileCurrentSessionRevoke = "PROFILE_CURRENT_SESSION_REVOKE_FORBIDDEN"

	ErrCodeUsernameConflict   = "USERS_USERNAME_CONFLICT"
	ErrCodeEmailConflict      = "USERS_EMAIL_CONFLICT"
	ErrCodeInvalidPassword    = "USERS_INVALID_PASSWORD"
	ErrCodeUserNotFound       = "USERS_NOT_FOUND"
	ErrCodeLastSuperAdmin     = "USERS_LAST_SUPER_ADMIN"
	ErrCodeSelfOperation      = "USERS_SELF_OPERATION_FORBIDDEN"
	ErrCodeSuperAdminProtect  = "USERS_SUPER_ADMIN_PROTECTED"
	ErrCodeInvalidRole        = "USERS_INVALID_ROLE"
	ErrCodeInvalidUsername    = "USERS_INVALID_USERNAME"
	ErrCodeInvalidEmail       = "USERS_INVALID_EMAIL"
	ErrCodeInvalidDisplay     = "USERS_INVALID_DISPLAY_NAME"
	ErrCodeInvalidStatus      = "USERS_INVALID_STATUS"
	ErrCodeInvalidPage        = "USERS_INVALID_PAGE"
	ErrCodeInvalidPageSize    = "USERS_INVALID_PAGE_SIZE"
	ErrCodeQueryTooLong       = "USERS_QUERY_TOO_LONG"
	ErrCodeTooManyRoleFilters = "USERS_TOO_MANY_ROLE_FILTERS"

	ErrCodeProfileInvalidCurrentPassword = "PROFILE_INVALID_CURRENT_PASSWORD"
	ErrCodeProfilePasswordUnchanged      = "PROFILE_PASSWORD_UNCHANGED"
	ErrCodeProfileInvalidAvatar          = "PROFILE_INVALID_AVATAR"
)

// accountErrorCodes enumerates every module error code so tests can assert each has a
// matching zh-CN and en-US translation. Add new codes here when declaring them above.
var accountErrorCodes = []string{
	ErrCodeInvalidCredentials,
	ErrCodeAccountDisabled,
	ErrCodeTokenExpired,
	ErrCodeRefreshReused,
	ErrCodeOriginRejected,
	ErrCodeProfileSessionNotFound,
	ErrCodeProfileCurrentSessionRevoke,
	ErrCodeUsernameConflict,
	ErrCodeEmailConflict,
	ErrCodeInvalidPassword,
	ErrCodeUserNotFound,
	ErrCodeLastSuperAdmin,
	ErrCodeSelfOperation,
	ErrCodeSuperAdminProtect,
	ErrCodeInvalidRole,
	ErrCodeInvalidUsername,
	ErrCodeInvalidEmail,
	ErrCodeInvalidDisplay,
	ErrCodeInvalidStatus,
	ErrCodeInvalidPage,
	ErrCodeInvalidPageSize,
	ErrCodeQueryTooLong,
	ErrCodeTooManyRoleFilters,
	ErrCodeProfileInvalidCurrentPassword,
	ErrCodeProfilePasswordUnchanged,
	ErrCodeProfileInvalidAvatar,
}

// Internal sentinels used to translate storage conditions. They never escape the package.
var (
	errUsernameConflict = errors.New("username conflict")
	errEmailConflict    = errors.New("email conflict")
	errUserNotFound     = errors.New("user not found")
	errSessionNotFound  = errors.New("session not found")
	errHistoryNotFound  = errors.New("refresh token history not found")
)

func invalidCredentialsError() *apperr.Error {
	return apperr.New(http.StatusUnauthorized, ErrCodeInvalidCredentials)
}

func accountDisabledError() *apperr.Error {
	return apperr.New(http.StatusForbidden, ErrCodeAccountDisabled)
}

func tokenExpiredError() *apperr.Error {
	return apperr.New(http.StatusUnauthorized, ErrCodeTokenExpired)
}

func refreshReusedError() *apperr.Error {
	return apperr.New(http.StatusUnauthorized, ErrCodeRefreshReused)
}

func originRejectedError() *apperr.Error {
	return apperr.New(http.StatusForbidden, ErrCodeOriginRejected)
}

func profileSessionNotFoundError() *apperr.Error {
	return apperr.NotFound(ErrCodeProfileSessionNotFound)
}

func currentSessionRevokeError() *apperr.Error {
	return apperr.Conflict(ErrCodeProfileCurrentSessionRevoke)
}

func usernameExistsError() *apperr.Error {
	return apperr.Conflict(ErrCodeUsernameConflict)
}

func emailExistsError() *apperr.Error {
	return apperr.Conflict(ErrCodeEmailConflict)
}

func userNotFoundError() *apperr.Error {
	return apperr.NotFound(ErrCodeUserNotFound)
}

func lastSuperAdminError() *apperr.Error {
	return apperr.Conflict(ErrCodeLastSuperAdmin)
}

func selfOperationError() *apperr.Error {
	return apperr.Conflict(ErrCodeSelfOperation)
}

func superAdminProtectedError() *apperr.Error {
	return apperr.Forbidden(ErrCodeSuperAdminProtect)
}

func invalidCurrentPasswordError() *apperr.Error {
	return apperr.BadRequest(ErrCodeProfileInvalidCurrentPassword, nil)
}
