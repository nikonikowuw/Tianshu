package navigation

import (
	"errors"

	"tianshu/internal/shared/apperr"
)

// Domain error codes used by navigation. The permission code key remains in the access locale catalog.
const (
	ErrCodeInvalidPermissionCode = "ACCESS_INVALID_PERMISSION_CODE"

	ErrCodeMenuNotFound         = "MENUS_NOT_FOUND"
	ErrCodeMenuCodeConflict     = "MENUS_CODE_CONFLICT"
	ErrCodeMenuSystemImmutable  = "MENUS_SYSTEM_IMMUTABLE"
	ErrCodeMenuHasChildren      = "MENUS_HAS_CHILDREN"
	ErrCodeMenuCycleDetected    = "MENUS_CYCLE_DETECTED"
	ErrCodeMenuInvalidParent    = "MENUS_INVALID_PARENT"
	ErrCodeInvalidMenuCode      = "ACCESS_INVALID_MENU_CODE"
	ErrCodeMenuCodeImmutable    = "ACCESS_MENU_CODE_IMMUTABLE"
	ErrCodeInvalidMenuType      = "ACCESS_INVALID_MENU_TYPE"
	ErrCodeInvalidMenuTitle     = "ACCESS_INVALID_MENU_TITLE"
	ErrCodeInvalidMenuPath      = "ACCESS_INVALID_MENU_PATH"
	ErrCodeInvalidMenuIcon      = "ACCESS_INVALID_MENU_ICON"
	ErrCodeInvalidMenuStatus    = "ACCESS_INVALID_MENU_STATUS"
	ErrCodeDuplicateMenuReorder = "ACCESS_DUPLICATE_MENU_ID"
)

// Internal store sentinels translated by Service into apperr.Error.
var (
	errMenuNotFound      = errors.New("menu not found")
	errMenuCodeConflict  = errors.New("menu code already exists")
	errMenuInvalidParent = errors.New("menu parent not found")
	errMenuHasChildren   = errors.New("menu still has children")
	errInvalidPermission = errors.New("permission code not found")
)

func menuNotFoundError() *apperr.Error {
	return apperr.NotFound(ErrCodeMenuNotFound)
}

func menuCodeConflictError() *apperr.Error {
	return apperr.Conflict(ErrCodeMenuCodeConflict)
}

func menuSystemImmutableError() *apperr.Error {
	return apperr.Conflict(ErrCodeMenuSystemImmutable)
}

func menuHasChildrenError() *apperr.Error {
	return apperr.Conflict(ErrCodeMenuHasChildren)
}

func menuCycleDetectedError() *apperr.Error {
	return apperr.Conflict(ErrCodeMenuCycleDetected)
}
