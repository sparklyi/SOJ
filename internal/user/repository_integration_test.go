package user

import (
	"slices"
	"strings"
	"testing"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

func TestIntegrationRegisterLoginAndAccountTransitions(t *testing.T) {
	pool := newUserIntegrationPool(t)
	ctx := t.Context()
	service := integrationService(t, pool)
	resolver := NewPostgresRoleRepository(pool)
	operator := auth.Actor{UserID: insertIntegrationUser(t, pool, "operator"), Permissions: []auth.Permission{authz.PermissionUserManage}}
	input := RegisterInput{Email: " Person@Example.test  ", Username: "  学生  ", Password: t.Name()}
	response, err := service.Register(ctx, auth.Actor{}, input)
	if err != nil {
		t.Fatal(err)
	}
	id := response.User.ID
	if response.User.Email != "person@example.test" || response.User.Username != "学生" || response.User.Status != StatusActive ||
		!slices.Equal(response.User.Roles, []auth.Role{auth.RoleUser}) || response.User.Permissions == nil || len(response.User.Permissions) > 0 || response.ExpiresIn != 120 {
		t.Fatal("incorrect registered user or access lifetime")
	}
	identity, err := service.jwt.ParseAccessToken(response.AccessToken)
	if err != nil || identity.UserID != id {
		t.Fatal("invalid access JWT")
	}
	var initial int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM role_assignments a JOIN roles r ON r.id=a.role_id
		JOIN audit_events e ON e.object_id=a.user_id AND e.object_type=1
		WHERE a.user_id=$1 AND a.contest_id IS NULL AND a.granted_by_user_id IS NULL AND r.code='user'
		  AND e.action='user.role.granted' AND e.actor_user_id IS NULL AND e.metadata->>'role'=r.code
	`, id).Scan(&initial); err != nil || initial != 1 {
		t.Fatalf("registration grants and audits=%d, err=%v", initial, err)
	}
	login := LoginInput{Email: input.Email, Password: input.Password}
	if _, err := service.Login(ctx, auth.Actor{}, login); err != nil {
		t.Fatalf("login: %v", err)
	}
	if _, err := service.Login(ctx, auth.Actor{}, LoginInput{Email: input.Email, Password: "incorrect"}); codeOfUserError(err) != "auth.invalid_credentials" {
		t.Fatalf("wrong password: %v", err)
	}
	transition := func(requested, expected string) User {
		t.Helper()
		user, err := service.UpdateUser(ctx, operator, id, UpdateUserInput{Status: &requested})
		if err != nil || user.Status != expected || !slices.Equal(user.Roles, []auth.Role{auth.RoleUser}) {
			t.Fatalf("set %s: status=%s err=%v", requested, user.Status, err)
		}
		state, err := resolver.ResolveActor(ctx, id)
		if err != nil || state.Status != expected {
			t.Fatalf("resolved status=%s err=%v", state.Status, err)
		}
		if expected != StatusActive {
			if len(state.Roles) != 0 || len(state.Permissions) != 0 {
				t.Fatal("inactive account received authorization state")
			}
			if _, err := service.Login(ctx, auth.Actor{}, login); codeOfUserError(err) != "auth.invalid_credentials" {
				t.Fatalf("login while %s: %v", expected, err)
			}
			if _, err := service.Me(ctx, identity); codeOfUserError(err) != "unauthorized" {
				t.Fatalf("old token while %s: %v", expected, err)
			}
		}
		return user
	}
	before := transition(StatusDisabled, StatusDisabled)
	after := transition(StatusDisabled, StatusDisabled)
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatal("no-op wrote updated_at")
	}
	transition(StatusDeleted, StatusDeleted)
	input.Email = "PERSON@example.test"
	if _, err := service.Register(ctx, auth.Actor{}, input); codeOfUserError(err) != "user.email_conflict" {
		t.Fatalf("deleted account released its email: %v", err)
	}
	disabled := StatusDisabled
	if _, err := service.UpdateUser(ctx, operator, id, UpdateUserInput{Status: &disabled}); codeOfUserError(err) != "user.deleted" {
		t.Fatalf("implicit restore: %v", err)
	}
	transition(StatusActive, StatusDisabled)
	transition(StatusActive, StatusActive)
	transition(StatusDeleted, StatusDeleted)
	transition(StatusActive, StatusActive)
	if _, err := service.Login(ctx, auth.Actor{}, login); err != nil {
		t.Fatalf("login after restore: %v", err)
	}
	name, bio := "  新名称  ", strings.Repeat("文", 500)
	profile, err := service.UpdateUser(ctx, operator, id, UpdateUserInput{Username: &name, Bio: &bio})
	if err != nil || profile.Username != "新名称" || profile.Bio != bio {
		t.Fatalf("profile update: %v", err)
	}
	var actions []string
	want := []string{"user.disabled", "user.deleted", "user.restored", "user.enabled", "user.deleted", "user.restored", "user.updated"}
	if err := pool.QueryRow(ctx, `SELECT array_agg(action ORDER BY id) FROM audit_events WHERE actor_user_id=$1 AND object_type=1 AND object_id=$2`, operator.UserID, id).Scan(&actions); err != nil || !slices.Equal(actions, want) {
		t.Fatalf("account audits=%v, err=%v", actions, err)
	}
	execUserFixture(t, pool, `UPDATE users SET status=99 WHERE id=$1`, id)
	if _, err := service.Login(ctx, auth.Actor{}, login); codeOfUserError(err) != "auth.invalid_credentials" {
		t.Fatalf("invalid status login: %v", err)
	}
	if state, err := resolver.ResolveActor(ctx, id); err == nil || state.Status == StatusActive {
		t.Fatal("unknown status accepted")
	}
}

func TestIntegrationAuthMutationsRollbackWhenAuditFails(t *testing.T) {
	pool := newUserIntegrationPool(t)
	ctx := t.Context()
	service := integrationService(t, pool)
	operator := auth.Actor{UserID: insertIntegrationUser(t, pool, "operator"), Permissions: seededPermissions("admin")}
	id := insertIntegrationUser(t, pool, "student")
	// The schema belongs only to this test. Make every audit insert fail after
	// the preceding user/role write, then inspect the committed state.
	execUserFixture(t, pool, `ALTER TABLE audit_events RENAME TO offline_audit_events`)
	if _, err := service.Register(ctx, auth.Actor{}, RegisterInput{Email: "new@example.test", Username: "student", Password: t.Name()}); err == nil {
		t.Fatal("registered without an audit")
	}
	if _, err := service.GrantRole(ctx, operator, id, GrantRoleInput{Role: "author", Reason: "grant"}); err == nil {
		t.Fatal("granted without an audit")
	}
	disabled := StatusDisabled
	if _, err := service.UpdateUser(ctx, operator, id, UpdateUserInput{Status: &disabled}); err == nil {
		t.Fatal("updated without an audit")
	}
	if _, err := service.ReplaceRolePermissions(ctx, operator, "author", ReplaceRolePermissionsInput{Permissions: []string{}, Reason: "clear"}); err == nil {
		t.Fatal("changed matrix without an audit")
	}
	var users, assignments, permissions int
	var status int16
	err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM users), (SELECT count(*) FROM role_assignments),
		(SELECT count(*) FROM role_permissions p JOIN roles r ON r.id=p.role_id WHERE r.code='author'),
		(SELECT status FROM users WHERE id=$1)`, id).Scan(&users, &assignments, &permissions, &status)
	if err != nil || users != 2 || assignments != 0 || permissions != 3 || status != 1 {
		t.Fatalf("failed writes persisted: users=%d assignments=%d permissions=%d status=%d err=%v", users, assignments, permissions, status, err)
	}
	execUserFixture(t, pool, `INSERT INTO role_assignments(user_id,role_id) SELECT $1,id FROM roles WHERE code='author'`, id)
	if err := service.RevokeRole(ctx, operator, id, "author", RevokeRoleInput{Reason: "remove"}); err == nil {
		t.Fatal("revoked without audit")
	}
	access, err := NewPostgresRoleRepository(pool).ListAccess(ctx, id)
	if err != nil || !slices.Equal(access.Roles, []auth.Role{"author"}) {
		t.Fatalf("failed removal persisted: %+v err=%v", access, err)
	}
}

func TestIntegrationUserListCustomRoleCatalog(t *testing.T) {
	pool := newUserIntegrationPool(t)
	ctx := t.Context()
	service := integrationService(t, pool)
	managerID := insertIntegrationUser(t, pool, "manager")
	studentID := insertIntegrationUser(t, pool, "student")
	execUserFixture(t, pool, `INSERT INTO roles(code,display_name,scope) VALUES
		('role_manager','Role manager',1),('guest_writer','Guest writer',1),('local_helper','Local helper',2)`)
	execUserFixture(t, pool, `INSERT INTO role_permissions(role_id,permission_code)
		SELECT id, unnest(ARRAY['user.manage','role.grant']) FROM roles WHERE code='role_manager'`)
	execUserFixture(t, pool, `INSERT INTO role_assignments(user_id,role_id)
		SELECT $1,id FROM roles WHERE code='role_manager'`, managerID)
	resolveManager := func() auth.Actor {
		t.Helper()
		access, err := service.roles.ListAccess(ctx, managerID)
		if err != nil {
			t.Fatal(err)
		}
		return auth.Actor{UserID: managerID, Roles: access.Roles, Permissions: access.Permissions}
	}

	manager := resolveManager()
	if _, err := service.RolePermissionMatrix(ctx, manager); codeOfUserError(err) != "forbidden" {
		t.Fatalf("matrix access: %v", err)
	}
	input := ListUsersInput{Keyword: "student"}
	offset, err := service.ListUsers(ctx, manager, input)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := service.ListUsersByCursor(ctx, manager, input)
	if err != nil || !slices.Equal(offset.AvailableRoles, cursor.AvailableRoles) {
		t.Fatalf("inconsistent catalogs: offset=%v cursor=%v err=%v", offset.AvailableRoles, cursor.AvailableRoles, err)
	}
	writer := AvailableGlobalRole{Code: "guest_writer", DisplayName: "Guest writer"}
	if !slices.Contains(offset.AvailableRoles, writer) ||
		slices.ContainsFunc(offset.AvailableRoles, func(role AvailableGlobalRole) bool { return role.Code == "local_helper" }) {
		t.Fatalf("unexpected catalog: %v", offset.AvailableRoles)
	}
	grant := GrantRoleInput{Role: writer.Code, Reason: "guest contribution"}
	if _, err := service.GrantRole(ctx, manager, studentID, grant); err != nil {
		t.Fatal(err)
	}

	// Revocation depends on the assignment and role.revoke, even with an empty catalog.
	execUserFixture(t, pool, `UPDATE role_permissions SET permission_code='role.revoke'
		WHERE role_id=(SELECT id FROM roles WHERE code='role_manager') AND permission_code='role.grant'`)
	manager = resolveManager()
	page, err := service.ListUsersByCursor(ctx, manager, input)
	if err != nil || page.AvailableRoles == nil || len(page.AvailableRoles) != 0 ||
		len(page.Items) != 1 || !slices.Equal(page.Items[0].Roles, []auth.Role{"guest_writer"}) {
		t.Fatalf("revoke-only view: %+v err=%v", page, err)
	}
	if _, err := service.GrantRole(ctx, manager, studentID, grant); codeOfUserError(err) != "forbidden" {
		t.Fatalf("grant without permission: %v", err)
	}
	if err := service.RevokeRole(ctx, manager, studentID, writer.Code, RevokeRoleInput{Reason: "contribution ended"}); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationUserCursorMatchesFilteredPages(t *testing.T) {
	pool := newUserIntegrationPool(t)
	service := integrationService(t, pool)
	manager := auth.Actor{UserID: insertIntegrationUser(t, pool, "manager"), Permissions: []auth.Permission{authz.PermissionUserManage}}
	ctx := t.Context()
	execUserFixture(t, pool, `INSERT INTO users(email, password_hash, username, status, deleted_at)
		SELECT 'example-' || n || '@example.test', 'hash', 'same name', (n % 2)::smallint,
			CASE WHEN n>4 THEN now() END FROM generate_series(1,6) AS x(n)`)
	for status, want := range map[string]int{"": 6, StatusActive: 2, StatusDisabled: 2, StatusDeleted: 2} {
		input := ListUsersInput{Status: status, Keyword: "SAME", PageSize: 10}
		offset, err := service.ListUsers(ctx, manager, input)
		if err != nil || len(offset.Items) != want || offset.Total != int64(want) {
			t.Fatalf("offset %q: %d rows, total=%d err=%v", status, len(offset.Items), offset.Total, err)
		}
		input.PageSize = 1
		for i, row := range offset.Items {
			page, err := service.ListUsersByCursor(ctx, manager, input)
			if err != nil || len(page.Items) != 1 || page.Items[0].ID != row.ID || (status != "" && page.Items[0].Status != status) {
				t.Fatalf("cursor %q page %d: %+v err=%v", status, i, page, err)
			}
			if (page.NextCursor == nil) != (i == want-1) {
				t.Fatalf("cursor termination %q at %d", status, i)
			}
			input.Cursor = page.NextCursor
		}
	}
	bad := ListUsersInput{Status: "other"}
	if _, err := service.ListUsers(ctx, manager, bad); codeOfUserError(err) != "user.invalid_status" {
		t.Fatalf("unknown page filter: %v", err)
	}
	if _, err := service.ListUsersByCursor(ctx, manager, bad); codeOfUserError(err) != "user.invalid_status" {
		t.Fatalf("unknown cursor filter: %v", err)
	}
}
