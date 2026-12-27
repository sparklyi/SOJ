package authz

import (
	"slices"

	"SOJ/internal/auth"
)

// Permission is the site permission code. It is an alias for auth.Permission so
// an Actor can carry the resolved set without authz importing itself into auth.
type Permission = auth.Permission

const (
	// PermissionAuditRead gates the audit console's read surface.
	PermissionAuditRead Permission = "audit.read"

	PermissionProblemCreate       Permission = "problem.create"
	PermissionProblemEditOwn      Permission = "problem.edit_own"
	PermissionProblemSubmitReview Permission = "problem.submit_review"
	PermissionProblemReview       Permission = "problem.review"
	PermissionProblemPublish      Permission = "problem.publish"
	PermissionProblemManageAll    Permission = "problem.manage_all"

	PermissionSubmissionRejudge Permission = "submission.rejudge"

	PermissionContestCreate    Permission = "contest.create"
	PermissionContestRead      Permission = "contest.read"
	PermissionContestManage    Permission = "contest.manage"
	PermissionContestJudge     Permission = "contest.judge"
	PermissionContestManageAll Permission = "contest.manage_all"

	PermissionJudgeInspect Permission = "judge.inspect"

	PermissionUserManage Permission = "user.manage"
	PermissionRoleGrant  Permission = "role.grant"
	PermissionRoleRevoke Permission = "role.revoke"

	// PermissionRolePermissionManage gates the role permission matrix.
	PermissionRolePermissionManage Permission = "role.permission.manage"

	// PermissionSystemManage gates language catalog administration. Audit reads
	// have their own permission (audit.read), so this name now describes its
	// only consumer.
	PermissionSystemManage Permission = "system.manage"
)

var allPermissions = []Permission{
	PermissionAuditRead,
	PermissionContestCreate,
	PermissionContestJudge,
	PermissionContestManage,
	PermissionContestManageAll,
	PermissionContestRead,
	PermissionJudgeInspect,
	PermissionProblemCreate,
	PermissionProblemEditOwn,
	PermissionProblemManageAll,
	PermissionProblemPublish,
	PermissionProblemReview,
	PermissionProblemSubmitReview,
	PermissionRoleGrant,
	PermissionRolePermissionManage,
	PermissionRoleRevoke,
	PermissionSubmissionRejudge,
	PermissionSystemManage,
	PermissionUserManage,
}

func AllPermissions() []Permission {
	return append([]Permission(nil), allPermissions...)
}

// PermissionScope records whether a permission applies site-wide or only to a
// contest. Both permission assignment and resolution enforce this scope.
type PermissionScope string

const (
	ScopeGlobal  PermissionScope = "global"
	ScopeContest PermissionScope = "contest"
)

// PermissionSpec is one row of the exported permission directory. Consumer names
// the production gate that actually reads the permission, so a zero-consumer
// permission is a visible defect rather than a surprise.
type PermissionSpec struct {
	Code      Permission
	Scope     PermissionScope
	Delegable bool   // false prevents changes through the role permission matrix
	Consumer  string // real gate, must be non-empty
}

// permissionConsumers maps every permission to the production call site that
// authorizes on it. See docs/authz.md for the same table in prose.
var permissionConsumers = map[Permission]string{
	PermissionAuditRead:            "audit.Service.ListEvents",
	PermissionContestCreate:        "contest.requireContestCreator",
	PermissionContestJudge:         "contest.AuthorizeContestRejudge",
	PermissionContestManage:        "contest.canManageContest",
	PermissionContestManageAll:     "contest.requireContestCreator/canManageAllContests",
	PermissionContestRead:          "contest.ContestReader",
	PermissionJudgeInspect:         "submission.SubmissionReader (任意提交/diagnostics) + submission.RunService.GetRun",
	PermissionProblemCreate:        "problem.RBACProblemPolicy.CanCreate",
	PermissionProblemEditOwn:       "problem.RBACProblemPolicy.CanEdit",
	PermissionProblemManageAll:     "problem.RBACProblemPolicy (bypass) + problem.canReadProblem",
	PermissionProblemPublish:       "problem.RBACProblemPolicy.CanDecideReview",
	PermissionProblemReview:        "problem.RBACProblemPolicy.CanViewReviewQueue/CanDecideReview/CanViewReviewEvents",
	PermissionProblemSubmitReview:  "problem.RBACProblemPolicy.CanSubmitReview",
	PermissionRoleGrant:            "user.Service.GrantRole",
	PermissionRolePermissionManage: "user.Service.RolePermissionMatrix/ReplaceRolePermissions",
	PermissionRoleRevoke:           "user.Service.RevokeRole",
	PermissionSubmissionRejudge:    "problem.RBACProblemPolicy.CanRejudge + submission.RejudgeService",
	PermissionSystemManage:         "submission.LanguageService (语言管理)",
	PermissionUserManage:           "user.Service.ListUsers/ListUsersByCursor/UpdateUser",
}

// These permissions can be provisioned explicitly in the database only.
var nonDelegablePermissions = map[Permission]struct{}{
	PermissionAuditRead:            {},
	PermissionRoleGrant:            {},
	PermissionRolePermissionManage: {},
	PermissionRoleRevoke:           {},
	PermissionSystemManage:         {},
	PermissionUserManage:           {},
}

// contestScopedPermissions can only be held by contest roles. contest.create
// and contest.manage_all stay global: creating a contest and administering
// every contest are site-wide capabilities with no single contest context.
var contestScopedPermissions = map[Permission]struct{}{
	PermissionContestRead:   {},
	PermissionContestManage: {},
	PermissionContestJudge:  {},
}

func permissionScope(code Permission) PermissionScope {
	if _, ok := contestScopedPermissions[code]; ok {
		return ScopeContest
	}
	return ScopeGlobal
}

// Catalog returns a copy of the permission directory in allPermissions order.
func Catalog() []PermissionSpec {
	catalog := make([]PermissionSpec, 0, len(allPermissions))
	for _, code := range allPermissions {
		catalog = append(catalog, permissionSpec(code))
	}
	return catalog
}

// Lookup returns the directory entry for a permission code. The second result
// is false when the code is not part of the directory.
func Lookup(code Permission) (PermissionSpec, bool) {
	if !slices.Contains(allPermissions, code) {
		return PermissionSpec{}, false
	}
	return permissionSpec(code), true
}

func permissionSpec(code Permission) PermissionSpec {
	_, nonDelegable := nonDelegablePermissions[code]
	return PermissionSpec{
		Code: code, Scope: permissionScope(code), Delegable: !nonDelegable, Consumer: permissionConsumers[code],
	}
}

// permissionCombos are the named permission combinations shared with SOJ-web
// (lib/auth/gates.ts). They are not permission points: each combination is an
// "any of" set unless its consumer documents a stricter rule.
var permissionCombos = map[string][]Permission{
	"problem.authoring.access": {
		PermissionProblemCreate,
		PermissionProblemReview,
		PermissionProblemManageAll,
	},
	"problem.review.queue": {
		PermissionProblemReview,
		PermissionProblemManageAll,
	},
	"problem.review.decide": {
		PermissionProblemReview,
		PermissionProblemPublish,
		PermissionProblemManageAll,
	},
}

// Combos returns a copy of the named permission combinations shared with SOJ-web
// (lib/auth/gates.ts). Keys are stable; each repo locks its own copy by test.
func Combos() map[string][]Permission {
	combos := make(map[string][]Permission, len(permissionCombos))
	for name, permissions := range permissionCombos {
		combos[name] = append([]Permission(nil), permissions...)
	}
	return combos
}
