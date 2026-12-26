package user

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/postgres/db"
)

func TestNormalizeRolePermissions(t *testing.T) {
	permissions, err := normalizeRolePermissions("global", []string{
		"problem.submit_review",
		"problem.create",
		"problem.create",
	})
	if err != nil {
		t.Fatalf("normalizeRolePermissions() error = %v", err)
	}
	want := []string{"problem.create", "problem.submit_review"}
	if !slices.Equal(permissions, want) {
		t.Fatalf("normalizeRolePermissions() = %v, want %v", permissions, want)
	}

	cleared, err := normalizeRolePermissions("global", []string{})
	if err != nil {
		t.Fatalf("normalizeRolePermissions(empty) error = %v", err)
	}
	if len(cleared) != 0 {
		t.Fatalf("normalizeRolePermissions(empty) = %v, want empty", cleared)
	}
}

func TestNormalizeRolePermissionsAllowsGlobalContestCapabilities(t *testing.T) {
	// contest.create and contest.manage_all are global capabilities even though
	// they carry the contest prefix; a global role may hold them.
	permissions, err := normalizeRolePermissions("global", []string{"contest.create", "contest.manage_all"})
	if err != nil {
		t.Fatalf("normalizeRolePermissions(contest.create, contest.manage_all) error = %v", err)
	}
	if len(permissions) != 2 {
		t.Fatalf("permissions = %v, want both contest capabilities", permissions)
	}
}

func TestNormalizeRolePermissionsRejectsInvalidRules(t *testing.T) {
	tests := []struct {
		name  string
		scope string
		codes []string
		code  string
	}{
		{"unknown permission", "global", []string{"problem.explode"}, "role.permission_invalid"},
		{"not delegable", "global", []string{"audit.read"}, "role.permission_not_delegable"},
		{"global role with contest permission", "global", []string{"contest.read"}, "role.permission_scope_mismatch"},
		{"contest role with global permission", "contest", []string{"problem.create"}, "role.permission_scope_mismatch"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := normalizeRolePermissions(tc.scope, tc.codes)
			if code := codeOfUserError(err); code != tc.code {
				t.Fatalf("error code = %q, want %q (err=%v)", code, tc.code, err)
			}
		})
	}
}

func TestIntegrationReplaceRolePermissionsValidationChain(t *testing.T) {
	pool := newUserIntegrationPool(t)
	manager := auth.Actor{UserID: insertIntegrationUser(t, pool, "manager"), Permissions: []auth.Permission{authz.PermissionRolePermissionManage}}
	service := NewService(nil, nil, WithRolePermissionStore(NewPostgresRolePermissionStore(pool)))

	tests := []struct {
		name   string
		role   string
		input  ReplaceRolePermissionsInput
		code   string
		status int
	}{
		{
			name:   "role not found",
			role:   "wizard",
			input:  ReplaceRolePermissionsInput{Permissions: []string{}, Reason: "why"},
			code:   "role.not_found",
			status: http.StatusNotFound,
		},
		{
			name:   "admin locked",
			role:   "admin",
			input:  ReplaceRolePermissionsInput{Permissions: []string{}, Reason: "why"},
			code:   "role.locked",
			status: http.StatusConflict,
		},
		{
			name:   "root locked",
			role:   "root",
			input:  ReplaceRolePermissionsInput{Permissions: []string{"problem.create"}, Reason: "why"},
			code:   "role.locked",
			status: http.StatusConflict,
		},
		{
			name:   "permissions missing",
			role:   "author",
			input:  ReplaceRolePermissionsInput{Reason: "why"},
			code:   "role.permissions_required",
			status: http.StatusBadRequest,
		},
		{
			name:   "unknown permission",
			role:   "author",
			input:  ReplaceRolePermissionsInput{Permissions: []string{"problem.explode"}, Reason: "why"},
			code:   "role.permission_invalid",
			status: http.StatusBadRequest,
		},
		{
			name:   "not delegable",
			role:   "author",
			input:  ReplaceRolePermissionsInput{Permissions: []string{"audit.read"}, Reason: "why"},
			code:   "role.permission_not_delegable",
			status: http.StatusBadRequest,
		},
		{
			name:   "scope mismatch",
			role:   "author",
			input:  ReplaceRolePermissionsInput{Permissions: []string{"contest.read"}, Reason: "why"},
			code:   "role.permission_scope_mismatch",
			status: http.StatusBadRequest,
		},
		{
			name:   "reason empty",
			role:   "author",
			input:  ReplaceRolePermissionsInput{Permissions: []string{"problem.create"}},
			code:   "role.permission_reason_required",
			status: http.StatusBadRequest,
		},
		{
			name:   "reason too long",
			role:   "author",
			input:  ReplaceRolePermissionsInput{Permissions: []string{"problem.create"}, Reason: strings.Repeat("x", 501)},
			code:   "role.permission_reason_required",
			status: http.StatusBadRequest,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {

			_, err := service.ReplaceRolePermissions(context.Background(), manager, tc.role, tc.input)
			appErr, ok := apperror.From(err)
			if !ok || appErr.Code != tc.code || appErr.HTTPStatus != tc.status {
				t.Fatalf("error = %v, want %s/%d", err, tc.code, tc.status)
			}
		})
	}
}

func TestRolePermissionViewUsesStoredScopeAndGrants(t *testing.T) {
	for _, tc := range []struct {
		code      string
		scope     int16
		system    bool
		codes     []string
		locked    bool
		wantScope string
	}{
		{"my_judges", 2, false, []string{"contest.judge"}, false, "contest"},
		{"custom", 1, false, []string{"audit.read"}, true, "global"},
		{"admin", 1, true, []string{"problem.create"}, false, "global"},
		{"root", 1, true, nil, false, "global"},
	} {
		view, err := newRolePermissionView(db.Role{ID: 41, Code: tc.code, Scope: tc.scope, DisplayName: "Example", IsSystem: tc.system}, tc.codes)
		if err != nil || view.ID != 41 || view.Code != tc.code || view.Scope != tc.wantScope || view.Locked != tc.locked || view.IsSystem != tc.system || view.DisplayName != "Example" || view.Permissions == nil || !slices.Equal(view.Permissions, tc.codes) {
			t.Fatalf("view = %+v, err = %v", view, err)
		}
	}
	for _, tc := range []struct {
		role  db.Role
		codes []string
	}{
		{db.Role{Code: "x", Scope: 3}, nil},
		{db.Role{Code: "x", Scope: 1}, []string{"contest.judge"}},
		{db.Role{Code: "x", Scope: 2}, []string{"contest.manage_all"}},
		{db.Role{Code: "x", Scope: 1}, []string{"unknown"}},
		{db.Role{Code: "Invalid", Scope: 1}, nil},
	} {
		if _, err := newRolePermissionView(tc.role, tc.codes); err == nil {
			t.Fatal("invalid role data accepted")
		}
	}
}

func TestRolePermissionMatrixRequiresManagePermission(t *testing.T) {
	service := NewService(nil, nil)
	_, err := service.RolePermissionMatrix(context.Background(), auth.Actor{UserID: 7})
	appErr, ok := apperror.From(err)
	if !ok || appErr.HTTPStatus != http.StatusForbidden || appErr.Code != "forbidden" {
		t.Fatalf("RolePermissionMatrix() error = %v, want 403 forbidden", err)
	}
}

func TestRolePermissionMatrixHandlerStatuses(t *testing.T) {
	tests := []struct {
		name    string
		service fakeService
		status  int
	}{
		{
			name: "unauthorized",
			service: fakeService{rolePermissionMatrix: func(context.Context, auth.Actor) (PermissionMatrix, error) {
				return PermissionMatrix{}, apperror.Unauthorized("unauthorized", "unauthorized")
			}},
			status: http.StatusUnauthorized,
		},
		{
			name: "forbidden",
			service: fakeService{rolePermissionMatrix: func(context.Context, auth.Actor) (PermissionMatrix, error) {
				return PermissionMatrix{}, apperror.Forbidden("forbidden", "missing")
			}},
			status: http.StatusForbidden,
		},
		{
			name: "success",
			service: fakeService{rolePermissionMatrix: func(context.Context, auth.Actor) (PermissionMatrix, error) {
				return PermissionMatrix{Roles: []RolePermissionView{}}, nil
			}},
			status: http.StatusOK,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			router := testRouter(tc.service)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/admin/roles", nil)
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, tc.status, rec.Body.String())
			}
		})
	}
}

func TestReplaceRolePermissionsHandlerStatuses(t *testing.T) {
	tests := []struct {
		name    string
		service fakeService
		body    string
		status  int
	}{
		{
			name:    "bad json",
			service: fakeService{},
			body:    `{`,
			status:  http.StatusBadRequest,
		},
		{
			name: "bad request",
			service: fakeService{replaceRolePermissions: func(context.Context, auth.Actor, string, ReplaceRolePermissionsInput) (RolePermissionView, error) {
				return RolePermissionView{}, apperror.BadRequest("role.permissions_required", "permissions is required")
			}},
			body:   `{}`,
			status: http.StatusBadRequest,
		},
		{
			name: "forbidden",
			service: fakeService{replaceRolePermissions: func(context.Context, auth.Actor, string, ReplaceRolePermissionsInput) (RolePermissionView, error) {
				return RolePermissionView{}, apperror.Forbidden("forbidden", "missing")
			}},
			body:   `{"permissions":[],"reason":"why"}`,
			status: http.StatusForbidden,
		},
		{
			name: "success",
			service: fakeService{replaceRolePermissions: func(_ context.Context, _ auth.Actor, role string, _ ReplaceRolePermissionsInput) (RolePermissionView, error) {
				return RolePermissionView{Code: role, Scope: "global", Permissions: []string{}}, nil
			}},
			body:   `{"permissions":[],"reason":"clear"}`,
			status: http.StatusOK,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			router := testRouter(tc.service)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPut, "/admin/roles/author/permissions", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, tc.status, rec.Body.String())
			}
		})
	}
}
