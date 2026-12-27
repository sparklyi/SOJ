package problem

import (
	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

// Only global grants are resolved onto the actor.
func seededPermissions(roles ...auth.Role) []authz.Permission {
	for _, role := range roles {
		if role == "admin" || role == auth.RoleRoot {
			var global []authz.Permission
			for _, spec := range authz.Catalog() {
				if spec.Scope == authz.ScopeGlobal {
					global = append(global, spec.Code)
				}
			}
			return global
		}
	}
	permissions := make([]authz.Permission, 0)
	for _, role := range roles {
		permissions = append(permissions, seededRolePermissions[role]...)
	}
	return permissions
}

var seededRolePermissions = map[auth.Role][]authz.Permission{
	auth.RoleUser: {},
	"author":      {authz.PermissionProblemCreate, authz.PermissionProblemEditOwn, authz.PermissionProblemSubmitReview},
	"reviewer":    {authz.PermissionProblemReview, authz.PermissionProblemPublish},
	"operator":    {authz.PermissionSubmissionRejudge, authz.PermissionJudgeInspect},
}
