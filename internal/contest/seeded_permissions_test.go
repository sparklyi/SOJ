package contest

import (
	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

// Mirror the baseline. Global administrators exercise contest.manage_all,
// never an unscoped grant of any of the three per-contest permissions.
func seededPermissions(roles ...auth.Role) []authz.Permission {
	permissions := make([]authz.Permission, 0)
	for _, role := range roles {
		if role == "admin" || role == auth.RoleRoot {
			for _, spec := range authz.Catalog() {
				if spec.Scope == authz.ScopeGlobal {
					permissions = append(permissions, spec.Code)
				}
			}
		}
		permissions = append(permissions, seededRolePermissions[role]...)
	}
	return permissions
}

var seededRolePermissions = map[auth.Role][]authz.Permission{
	auth.RoleUser:     {},
	"author":          {authz.PermissionProblemCreate, authz.PermissionProblemEditOwn, authz.PermissionProblemSubmitReview},
	"reviewer":        {authz.PermissionProblemReview, authz.PermissionProblemPublish},
	"operator":        {authz.PermissionSubmissionRejudge, authz.PermissionJudgeInspect},
	"contest_staff":   {authz.PermissionContestRead},
	"contest_manager": {authz.PermissionContestRead, authz.PermissionContestManage},
	"contest_judge":   {authz.PermissionContestRead, authz.PermissionContestJudge},
}
