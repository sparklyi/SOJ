package user

import (
	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

// Test fixture kept in sync with the fresh migration by the integration tests.
func seededPermissions(roles ...auth.Role) []authz.Permission {
	permissions := make([]authz.Permission, 0)
	for _, role := range roles {
		permissions = append(permissions, seededRolePermissions[role]...)
	}
	return permissions
}

var seededAdminPermissions = []authz.Permission{
	authz.PermissionAuditRead, authz.PermissionContestCreate, authz.PermissionContestManageAll,
	authz.PermissionJudgeInspect, authz.PermissionProblemCreate, authz.PermissionProblemEditOwn,
	authz.PermissionProblemManageAll, authz.PermissionProblemPublish, authz.PermissionProblemReview,
	authz.PermissionProblemSubmitReview, authz.PermissionRoleGrant, authz.PermissionRolePermissionManage,
	authz.PermissionRoleRevoke, authz.PermissionSubmissionRejudge, authz.PermissionSystemManage, authz.PermissionUserManage,
}

var seededRolePermissions = map[auth.Role][]authz.Permission{
	auth.RoleUser:     {},
	auth.RoleRoot:     seededAdminPermissions,
	"admin":           seededAdminPermissions,
	"author":          {authz.PermissionProblemCreate, authz.PermissionProblemEditOwn, authz.PermissionProblemSubmitReview},
	"reviewer":        {authz.PermissionProblemReview, authz.PermissionProblemPublish},
	"operator":        {authz.PermissionSubmissionRejudge, authz.PermissionJudgeInspect},
	"contest_staff":   {authz.PermissionContestRead},
	"contest_manager": {authz.PermissionContestRead, authz.PermissionContestManage},
	"contest_judge":   {authz.PermissionContestRead, authz.PermissionContestJudge},
}
