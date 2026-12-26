package contest

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"

	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresContestRoleWritesScopedAudit(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	const actorID, targetID, contestID, unknownActorID int64 = 1, 2, 1, 99
	contestExec(t, pool, `INSERT INTO contests(owner_user_id,title,visibility,start_at,end_at,freeze_at)
		VALUES (1,'Contest role audit',1,now(),now()+interval '2 hours',now()+interval '1 hour')`)

	roles := NewPostgresContestRoleStore(pool)
	role := auth.Role("contest_manager")
	assignment, err := roles.GrantContestRole(ctx, contestID, targetID, role, actorID, "  assign manager  ")
	if err != nil {
		t.Fatalf("grant role: %v", err)
	}
	if assignment.ContestID != contestID || assignment.UserID != targetID || assignment.Role != role {
		t.Fatalf("assignment = %+v", assignment)
	}
	if _, err := roles.GrantContestRole(ctx, contestID, targetID, role, actorID, "duplicate"); err == nil {
		t.Fatal("duplicate grant unexpectedly succeeded")
	}

	store := audit.NewPostgresStore(db.New(pool))
	service := audit.NewService(store)
	filter := audit.ListFilter{ObjectType: audit.ObjectContest, ObjectID: contestID, Page: 1, PageSize: 10}
	access, err := roles.ListContestAccess(ctx, contestID, targetID)
	if err != nil || !slices.Contains(access.Permissions, authz.PermissionContestManage) {
		t.Fatalf("contest access = %+v, %v, want contest.manage", access, err)
	}
	scopedActor := auth.Actor{UserID: targetID, Roles: access.Roles, Permissions: access.Permissions}
	if _, err := service.ListEvents(ctx, scopedActor, filter); err == nil {
		t.Fatal("contest manager unexpectedly gained access to the shared audit log")
	}

	// Revoke itself does not reference the actor. A missing actor instead
	// fails the audit foreign key, so the audit failure must roll it back.
	err = roles.RevokeContestRole(ctx, contestID, targetID, role, unknownActorID, "must roll back")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("revoke with unregistered actor = %v, want foreign key failure", err)
	}
	active, err := roles.ListContestRoleAssignments(ctx, contestID)
	if err != nil || len(active) != 1 || active[0].ID != assignment.ID {
		t.Fatalf("assignments after failed audit = %+v, %v, want the original grant", active, err)
	}

	if err := roles.RevokeContestRole(ctx, contestID, targetID, role, actorID, "  remove manager  "); err != nil {
		t.Fatalf("revoke role: %v", err)
	}
	if err := roles.RevokeContestRole(ctx, contestID, targetID, role, actorID, "already removed"); err == nil {
		t.Fatal("duplicate revoke unexpectedly succeeded")
	}

	admin := auth.Actor{UserID: actorID, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}
	page, err := service.ListEvents(ctx, admin, filter)
	if err != nil || page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("contest audit = %+v, %v, want one grant and one revoke", page, err)
	}
	for i, want := range []struct {
		action audit.Action
		reason string
	}{
		{audit.ActionContestRoleRevoked, "remove manager"},
		{audit.ActionContestRoleGranted, "assign manager"},
	} {
		event := page.Items[i]
		if event.Action != want.action || event.ObjectType != audit.ObjectContest ||
			event.ObjectID != contestID ||
			event.ActorUserID == nil || *event.ActorUserID != actorID || event.Reason != want.reason {
			t.Fatalf("audit event %d = %+v, want %s on contest %d by actor %d (%q)", i, event, want.action, contestID, actorID, want.reason)
		}
		var metadata map[string]string
		if err := json.Unmarshal(event.Metadata, &metadata); err != nil {
			t.Fatalf("decode contest role audit metadata: %v", err)
		}
		if metadata["user_id"] != strconv.FormatInt(targetID, 10) || metadata["role"] != string(role) {
			t.Fatalf("contest role audit metadata = %v, want target %d and role %s", metadata, targetID, role)
		}
	}

	filter.Action = audit.ActionContestRoleGranted
	page, err = service.ListEvents(ctx, admin, filter)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Action != filter.Action {
		t.Fatalf("grant-only audit = %+v, %v, want one grant", page, err)
	}
}

func TestPostgresContestRolesRespectScopeAndMatrixChanges(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	contestExec(t, pool, `
		INSERT INTO contests(owner_user_id,title,visibility,start_at,freeze_at,end_at)
		SELECT 1, 'Draft ' || n, 1, now(),now()+interval '1 hour',now()+interval '2 hours' FROM generate_series(1,2) n;
		INSERT INTO roles(code,display_name,scope) VALUES ('local_helper','Local helper',2);
		INSERT INTO role_permissions(role_id,permission_code)
		SELECT id,'contest.read' FROM roles WHERE code='local_helper';`)
	service := postgresContestService(pool, nil)
	owner := auth.Actor{UserID: 1}
	viewer := auth.Actor{UserID: 2}
	grant := ContestRoleGrantInput{UserID: 2, Role: "admin", Reason: "scope validation"}
	if _, err := service.GrantContestRole(ctx, owner, 1, grant); codeOf(err) != "contest.role_invalid" {
		t.Fatalf("assigned global role to contest: %v", err)
	}
	grant.Role = "local_helper"
	assignment, err := service.GrantContestRole(ctx, owner, 1, grant)
	if err != nil || assignment.GrantedByUserID == nil || *assignment.GrantedByUserID != owner.UserID {
		t.Fatalf("custom assignment=%+v err=%v", assignment, err)
	}
	list, err := service.ListContestsByCursor(ctx, viewer, ListContestFilter{})
	if err != nil || len(list.Items) != 1 || list.Items[0].ID != 1 || !slices.Equal(list.Items[0].CurrentUserRoles, []auth.Role{"local_helper"}) {
		t.Fatalf("custom read role: count=%d err=%v", len(list.Items), err)
	}
	if !slices.Equal(list.Items[0].CurrentUserPermissions, []authz.Permission{authz.PermissionContestRead}) {
		t.Fatalf("unexpected viewer permissions: %v", list.Items[0].CurrentUserPermissions)
	}
	for _, actor := range []auth.Actor{owner, {UserID: 3, Permissions: seededPermissions("admin")}} {
		record, err := service.GetContest(ctx, actor, 1)
		if err != nil || record.CurrentUserPermissions == nil || len(record.CurrentUserPermissions) != 0 || record.CurrentUserRoles == nil || len(record.CurrentUserRoles) != 0 {
			t.Fatalf("synthesized owner/global permissions: %v %v err=%v", record.CurrentUserRoles, record.CurrentUserPermissions, err)
		}
	}
	if _, err := service.ListContestRolePage(ctx, viewer, 1); codeOf(err) != "contest.not_allowed" {
		t.Fatalf("reader could see assignment catalog: %v", err)
	}
	if err := service.AuthorizeContestRejudge(ctx, viewer, 1); codeOf(err) != "contest.not_allowed" {
		t.Fatalf("unexpected judge: %v", err)
	}
	contestExec(t, pool, `INSERT INTO role_permissions(role_id,permission_code) SELECT id,'contest.judge' FROM roles WHERE code='local_helper'`)
	if err := service.AuthorizeContestRejudge(ctx, viewer, 1); err != nil {
		t.Fatalf("updated judge access: %v", err)
	}
	detail, err := service.GetContest(ctx, viewer, 1)
	if err != nil || !slices.Equal(detail.CurrentUserPermissions, []authz.Permission{authz.PermissionContestJudge, authz.PermissionContestRead}) {
		t.Fatalf("matrix change missing from detail: %v err=%v", detail.CurrentUserPermissions, err)
	}
	contestExec(t, pool, `INSERT INTO role_permissions(role_id,permission_code) SELECT id,'contest.manage' FROM roles WHERE code='local_helper'`)
	catalog, err := service.ListContestRolePage(ctx, viewer, 1)
	if err != nil || catalog.Total != 1 || len(catalog.Items) != 1 || len(catalog.AvailableRoles) != 4 || !slices.Contains(catalog.AvailableRoles, AvailableContestRole{Code: "local_helper", DisplayName: "Local helper"}) {
		t.Fatalf("manager catalog without global permissions: %+v err=%v", catalog, err)
	}
	if err := service.AuthorizeContestRejudge(ctx, viewer, 2); codeOf(err) != "contest.not_allowed" {
		t.Fatalf("cross-contest grant: %v", err)
	}
	contestExec(t, pool, `DELETE FROM role_permissions WHERE role_id=(SELECT id FROM roles WHERE code='local_helper') AND permission_code='contest.read'`)
	page, err := service.ListContests(ctx, viewer, ListContestFilter{})
	if err != nil || page.Total != 0 {
		t.Fatalf("revoked read still visible: total=%d err=%v", page.Total, err)
	}
	contestExec(t, pool, `INSERT INTO role_permissions(role_id,permission_code) SELECT id,'contest.manage_all' FROM roles WHERE code='local_helper'`)
	if _, err := service.roles.ListContestAccess(ctx, 1, viewer.UserID); err == nil {
		t.Fatal("invalid global grant on scoped role did not fail closed")
	}
	if err := service.RevokeContestRole(ctx, owner, 1, 2, grant.Role, ContestRoleRevokeInput{Reason: "finished"}); err != nil {
		t.Fatal(err)
	}
	access, err := service.roles.ListContestAccess(ctx, 1, viewer.UserID)
	if err != nil || len(access.Roles) != 0 || len(access.Permissions) != 0 {
		t.Fatalf("revoked access=%+v err=%v", access, err)
	}
}
