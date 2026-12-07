package access

import "slices"

// System role codes built into Tianshu.
const (
	RoleCodeSuperAdmin = "super_admin"
)

var systemRoleCatalog = []SystemRoleDef{
	{
		Code:           RoleCodeSuperAdmin,
		NameKey:        "ACCESS_ROLE_SUPER_ADMIN_NAME",
		DescriptionKey: "ACCESS_ROLE_SUPER_ADMIN_DESC",
		AllPermissions: true,
	},
}

// SystemRoles returns a defensive copy of all built-in system roles.
func SystemRoles() []SystemRoleDef {
	return slices.Clone(systemRoleCatalog)
}
