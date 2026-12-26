package user

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests exercise committed transactions and concurrent connections.
// A separate search path keeps role changes and audit history local to each test.
func newUserIntegrationPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SOJ_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("SOJ_TEST_DATABASE_DSN is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid test database configuration")
	}
	schema := fmt.Sprintf("soj_auth_%d", time.Now().UnixNano())
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("cannot open test database")
	}
	t.Cleanup(pool.Close)
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(t.Context(), "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal("cannot create isolated auth test schema")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error("cannot remove auth test schema", err)
		}
	})
	migration, err := os.ReadFile("../migrations/000001_initial.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), string(migration)); err != nil {
		t.Fatal("migrate auth schema:", err)
	}
	return pool
}

func insertIntegrationUser(t *testing.T, pool *pgxpool.Pool, name string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO users (email, password_hash, username)
		VALUES ($1, 'hash', $2) RETURNING id
	`, name+"@example.test", name).Scan(&id); err != nil {
		t.Fatal("seed user:", err)
	}
	return id
}

func execUserFixture(t *testing.T, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func integrationService(t *testing.T, pool *pgxpool.Pool) *Service {
	t.Helper()
	return NewService(NewPostgresRepository(db.New(pool), pool), auth.NewJWTManager(t.Name(), 2*time.Minute),
		WithRoleStore(NewPostgresRoleRepository(pool)), WithRolePermissionStore(NewPostgresRolePermissionStore(pool)))
}

func TestIntegrationRolePermissionSeedMatchesDirectory(t *testing.T) {
	pool := newUserIntegrationPool(t)
	manager := auth.Actor{UserID: 1, Permissions: []auth.Permission{authz.PermissionRolePermissionManage}}
	matrix, err := integrationService(t, pool).RolePermissionMatrix(t.Context(), manager)
	if err != nil {
		t.Fatal(err)
	}
	if len(matrix.Permissions) != len(authz.Catalog()) || len(matrix.Roles) != len(seededRolePermissions) {
		t.Fatalf("unexpected permission matrix size: %d roles, %d permissions", len(matrix.Roles), len(matrix.Permissions))
	}
	for _, role := range matrix.Roles {
		permissions, ok := seededRolePermissions[auth.Role(role.Code)]
		if !ok || !role.IsSystem || role.DisplayName == "" || role.ID <= 0 {
			t.Fatalf("unexpected role: %+v", role)
		}
		want := make([]string, len(permissions))
		for i, permission := range permissions {
			spec, ok := authz.Lookup(permission)
			if !ok || string(spec.Scope) != role.Scope {
				t.Fatalf("invalid permission scope for %s: %s", role.Code, permission)
			}
			want[i] = string(permission)
		}
		slices.Sort(want)
		if !slices.Equal(role.Permissions, want) || role.Locked != (role.Code == "admin" || role.Code == "root") {
			t.Fatalf("role %s = %+v, want codes %v", role.Code, role, want)
		}
	}
}

func TestIntegrationReplaceRolePermissionsWritesAuditOnce(t *testing.T) {
	pool := newUserIntegrationPool(t)
	ctx := t.Context()
	service := integrationService(t, pool)
	manager := auth.Actor{UserID: insertIntegrationUser(t, pool, "manager"), Permissions: []auth.Permission{authz.PermissionRolePermissionManage}}
	input := ReplaceRolePermissionsInput{
		Permissions: []string{"problem.submit_review", "problem.create", "problem.create"},
		Reason:      "  " + strings.Repeat("改", 500) + "  ",
	}
	for range 2 {
		view, err := service.ReplaceRolePermissions(ctx, manager, "operator", input)
		if err != nil {
			t.Fatal(err)
		}
		if view.Locked || view.Scope != "global" || !slices.Equal(view.Permissions, []string{"problem.create", "problem.submit_review"}) {
			t.Fatalf("unexpected normalized role: %+v", view)
		}
	}
	var metadata []byte
	var reason string
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT e.metadata, e.reason, count(*) OVER ()
		FROM audit_events AS e JOIN roles AS r ON e.object_id = r.id
		WHERE e.actor_user_id = $1 AND e.action = 'role.permissions.updated'
		  AND e.object_type = 2 AND r.code = 'operator'
	`, manager.UserID).Scan(&metadata, &reason, &count); err != nil {
		t.Fatal(err)
	}
	var diff struct {
		Role           string
		Added, Removed []string
	}
	if err := json.Unmarshal(metadata, &diff); err != nil {
		t.Fatal(err)
	}
	if count != 1 || reason != strings.TrimSpace(input.Reason) || diff.Role != "operator" ||
		!slices.Equal(diff.Added, []string{"problem.create", "problem.submit_review"}) ||
		!slices.Equal(diff.Removed, []string{"judge.inspect", "submission.rejudge"}) {
		t.Fatalf("unexpected audit changes: %+v, events=%d", diff, count)
	}
	input.Permissions = []string{}
	view, err := service.ReplaceRolePermissions(ctx, manager, "operator", input)
	if err != nil || view.Permissions == nil || len(view.Permissions) != 0 {
		t.Fatalf("clear failed: %+v %v", view, err)
	}
}

func TestIntegrationResolveActorJoinsRolePermissions(t *testing.T) {
	pool := newUserIntegrationPool(t)
	ctx := t.Context()
	repo := NewPostgresRoleRepository(pool)
	authorID := insertIntegrationUser(t, pool, "author")
	adminID := insertIntegrationUser(t, pool, "admin")
	for role, id := range map[string]int64{"author": authorID, "admin": adminID} {
		execUserFixture(t, pool, `INSERT INTO role_assignments(user_id,role_id) SELECT $1,id FROM roles WHERE code=$2`, id, role)
		state, err := repo.ResolveActor(ctx, id)
		if err != nil || state.Status != StatusActive || !slices.Equal(state.Roles, []auth.Role{auth.Role(role)}) || !equalPermissionSet(state.Permissions, seededPermissions(auth.Role(role))) {
			t.Fatalf("actor %s = %+v, err = %v", role, state, err)
		}
	}
	// A database-provisioned custom role can carry an administrative grant.
	// The name of the original role contributes nothing once its rows are gone.
	execUserFixture(t, pool, `
        INSERT INTO roles(code,display_name,scope) VALUES ('provisioned','Provisioned',1);
        INSERT INTO role_permissions(role_id, permission_code)
            SELECT id,'audit.read' FROM roles WHERE code='provisioned';
        DELETE FROM role_permissions WHERE role_id=(SELECT id FROM roles WHERE code='admin')`)
	state, err := repo.ResolveActor(ctx, adminID)
	if err != nil || len(state.Permissions) != 0 || !slices.Equal(state.Roles, []auth.Role{"admin"}) {
		t.Fatalf("admin permissions were synthesized: %+v, err = %v", state, err)
	}
	execUserFixture(t, pool, `INSERT INTO role_assignments(user_id,role_id) SELECT $1,id FROM roles WHERE code='provisioned'`, adminID)
	state, err = repo.ResolveActor(ctx, adminID)
	if err != nil || !slices.Equal(state.Permissions, []auth.Permission{authz.PermissionAuditRead}) {
		t.Fatalf("expected only the custom grant: %+v, err = %v", state, err)
	}
	manager := auth.Actor{UserID: authorID, Permissions: []auth.Permission{authz.PermissionRolePermissionManage}}
	if _, err := integrationService(t, pool).ReplaceRolePermissions(ctx, manager, "provisioned", ReplaceRolePermissionsInput{Permissions: []string{}, Reason: "clear"}); codeOfUserError(err) != "role.locked" {
		t.Fatalf("provisioned role lost non-delegable permissions: %v", err)
	}
	if _, err := repo.ResolveActor(ctx, adminID+1000); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown account returned %v", err)
	}
}

func TestIntegrationResolveActorRejectsInvalidPermissions(t *testing.T) {
	pool := newUserIntegrationPool(t)
	id := insertIntegrationUser(t, pool, "invalid")
	execUserFixture(t, pool, `INSERT INTO role_assignments(user_id,role_id) SELECT $1,id FROM roles WHERE code='author'`, id)
	repo := NewPostgresRoleRepository(pool)
	for _, code := range []string{"problem.explode", "contest.manage"} {
		execUserFixture(t, pool, `INSERT INTO role_permissions(role_id,permission_code) SELECT id,$1 FROM roles WHERE code='author'`, code)
		if _, err := repo.ResolveActor(t.Context(), id); err == nil || !strings.Contains(err.Error(), "invalid permission assignment") {
			t.Fatalf("ResolveActor with %s returned %v", code, err)
		}
		execUserFixture(t, pool, `DELETE FROM role_permissions WHERE role_id=(SELECT id FROM roles WHERE code='author') AND permission_code=$1`, code)
	}
}

func TestIntegrationCustomRolesRespectStoredScopeAndCurrentGrants(t *testing.T) {
	pool := newUserIntegrationPool(t)
	ctx := t.Context()
	service := integrationService(t, pool)
	repo := NewPostgresRoleRepository(pool)
	manager := auth.Actor{UserID: insertIntegrationUser(t, pool, "manager"), Permissions: []auth.Permission{
		authz.PermissionRoleGrant, authz.PermissionRoleRevoke, authz.PermissionRolePermissionManage,
	}}
	id := insertIntegrationUser(t, pool, "student")
	execUserFixture(t, pool, `INSERT INTO roles(code,display_name,scope) VALUES
		('guest_writer','Guest writer',1),('school_staff','Staff',2),('wrong_scope','Invalid scope',3)`)
	const role = "guest_writer"
	for _, code := range []string{"school_staff", "wrong_scope"} {
		if _, err := service.GrantRole(ctx, manager, id, GrantRoleInput{Role: code, Reason: "test scope"}); codeOfUserError(err) != "role.invalid_role" {
			t.Fatalf("grant %s: %v", code, err)
		}
		if err := service.RevokeRole(ctx, manager, id, code, RevokeRoleInput{Reason: "test scope"}); codeOfUserError(err) != "role.invalid_role" {
			t.Fatalf("revoke %s: %v", code, err)
		}
	}
	grant := GrantRoleInput{Role: role, Reason: strings.Repeat("字", 500)}
	a, err := service.GrantRole(ctx, manager, id, grant)
	if err != nil || a.UserID != id || a.Role != role || a.GrantedByUserID == nil || *a.GrantedByUserID != manager.UserID {
		t.Fatalf("grant failed: %+v %v", a, err)
	}
	if _, err := service.GrantRole(ctx, manager, id, grant); codeOfUserError(err) != "role.already_assigned" {
		t.Fatalf("duplicate grant: %v", err)
	}
	assertState := func(wantRoles []auth.Role, wantPermissions []auth.Permission) {
		t.Helper()
		state, err := repo.ResolveActor(ctx, id)
		if err != nil || !slices.Equal(state.Roles, wantRoles) || !slices.Equal(state.Permissions, wantPermissions) {
			t.Fatalf("state=%+v, err=%v, want roles %v and permissions %v", state, err, wantRoles, wantPermissions)
		}
		access, err := repo.ListAccessForUsers(ctx, []int64{manager.UserID, id})
		if err != nil || !slices.Equal(access[id].Roles, wantRoles) || !slices.Equal(access[id].Permissions, wantPermissions) || len(access[manager.UserID].Roles) != 0 {
			t.Fatalf("list access mismatch: %+v, err=%v", access, err)
		}
	}
	assertState([]auth.Role{role}, nil)
	for _, permission := range []auth.Permission{authz.PermissionProblemCreate, authz.PermissionJudgeInspect} {
		input := ReplaceRolePermissionsInput{Permissions: []string{string(permission)}, Reason: "update grants"}
		if _, err := service.ReplaceRolePermissions(ctx, manager, role, input); err != nil {
			t.Fatal(err)
		}
		assertState([]auth.Role{role}, []auth.Permission{permission})
	}
	if _, err := service.ReplaceRolePermissions(ctx, manager, "school_staff", ReplaceRolePermissionsInput{Permissions: []string{"contest.read"}, Reason: "scoped grant"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReplaceRolePermissions(ctx, manager, "school_staff", ReplaceRolePermissionsInput{Permissions: []string{"contest.manage_all"}, Reason: "invalid"}); codeOfUserError(err) != "role.permission_scope_mismatch" {
		t.Fatalf("contest role received global grant: %v", err)
	}
	// A valid contest grant and malformed cross-scope rows must never add
	// permissions to the actor returned by the global resolver.
	var contestID int64
	if err := pool.QueryRow(ctx, `INSERT INTO contests(owner_user_id,title,visibility,start_at,freeze_at,end_at)
		VALUES ($1,'Example',1,now(),now()+interval '1 hour',now()+interval '2 hours') RETURNING id`, manager.UserID).Scan(&contestID); err != nil {
		t.Fatal(err)
	}
	execUserFixture(t, pool, `INSERT INTO role_assignments(user_id,role_id,contest_id)
		SELECT $1,id,$2 FROM roles WHERE code IN ('school_staff','admin')`, id, contestID)
	execUserFixture(t, pool, `INSERT INTO role_assignments(user_id,role_id)
		SELECT $1,id FROM roles WHERE code='school_staff'`, id)
	assertState([]auth.Role{role}, []auth.Permission{authz.PermissionJudgeInspect})
	if err := service.RevokeRole(ctx, manager, id, role, RevokeRoleInput{Reason: "completed"}); err != nil {
		t.Fatal(err)
	}
	assertState(nil, nil)
	if err := service.RevokeRole(ctx, manager, id, role, RevokeRoleInput{Reason: "repeat"}); codeOfUserError(err) != "role.not_found" {
		t.Fatalf("repeated removal: %v", err)
	}
	var actions []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(action ORDER BY id) FROM audit_events WHERE object_type=1 AND object_id=$1 AND actor_user_id=$2 AND metadata->>'role'=$3`, id, manager.UserID, role).Scan(&actions); err != nil || !slices.Equal(actions, []string{"user.role.granted", "user.role.revoked"}) {
		t.Fatalf("role audits=%v err=%v", actions, err)
	}
	again, err := service.GrantRole(ctx, manager, id, grant)
	if err != nil || again.ID == a.ID {
		t.Fatalf("expected a fresh assignment after revoke, err=%v", err)
	}
}

func TestIntegrationConcurrentRootRemovalKeepsAnActiveAccount(t *testing.T) {
	pool := newUserIntegrationPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	service := integrationService(t, pool)
	manager := auth.Actor{UserID: insertIntegrationUser(t, pool, "manager"), Permissions: []auth.Permission{authz.PermissionUserManage, authz.PermissionRoleRevoke}}
	first := insertIntegrationUser(t, pool, "first")
	second := insertIntegrationUser(t, pool, "second")
	disabled := insertIntegrationUser(t, pool, "disabled")
	deleted := insertIntegrationUser(t, pool, "deleted")
	execUserFixture(t, pool, `UPDATE users SET status=0 WHERE id=$1`, disabled)
	execUserFixture(t, pool, `UPDATE users SET deleted_at=now() WHERE id=$1`, deleted)
	execUserFixture(t, pool, `INSERT INTO role_assignments(user_id,role_id)
		SELECT u.id,r.id FROM users u CROSS JOIN roles r WHERE r.code='root' AND u.id<>$1`, manager.UserID)

	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		status := StatusDisabled
		_, err := service.UpdateUser(ctx, manager, first, UpdateUserInput{Status: &status})
		results <- err
	}()
	go func() {
		<-start
		results <- service.RevokeRole(ctx, manager, second, "root", RevokeRoleInput{Reason: "retire"})
	}()
	close(start)
	var successes, conflicts int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			successes++
		case codeOfUserError(err) == "role.last_root" || codeOfUserError(err) == "user.last_root":
			conflicts++
		default:
			t.Fatalf("unexpected removal error: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes=%d conflicts=%d", successes, conflicts)
	}
	var active []int64
	if err := pool.QueryRow(ctx, `SELECT array_agg(u.id) FROM users u JOIN role_assignments a ON a.user_id=u.id
		JOIN roles r ON r.id=a.role_id WHERE r.code='root' AND u.status=1 AND u.deleted_at IS NULL AND a.contest_id IS NULL`).Scan(&active); err != nil || len(active) != 1 {
		t.Fatalf("active roots=%v err=%v", active, err)
	}
	for _, status := range []string{StatusDisabled, StatusDeleted} {
		if _, err := service.UpdateUser(ctx, manager, active[0], UpdateUserInput{Status: &status}); codeOfUserError(err) != "user.last_root" {
			t.Fatalf("last root %s: %v", status, err)
		}
	}
	if err := service.RevokeRole(ctx, manager, active[0], "root", RevokeRoleInput{Reason: "last"}); codeOfUserError(err) != "role.last_root" {
		t.Fatalf("last root revoke: %v", err)
	}
	var events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events`).Scan(&events); err != nil || events != 1 {
		t.Fatalf("audit count=%d, err=%v", events, err)
	}
}
