package contest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/postgres/db"
	"SOJ/internal/submission"

	"github.com/gin-gonic/gin"
)

func contestRequest(t *testing.T, service *Service, actor auth.Actor, method, path, body string, wantStatus int, data any) {
	t.Helper()
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("auth.actor", actor) })
	NewModule(service).RegisterRoutes(router.Group("/api"))
	requestJSON(t, router, method, "/api/contests"+path, body, wantStatus, data)
}

func requestJSON(t *testing.T, router http.Handler, method, path, body string, wantStatus int, data any) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		t.Fatalf("%s %s status=%d want %d", method, path, rec.Code, wantStatus)
	}
	if data == nil {
		return
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(envelope.Data, data); err != nil {
		t.Fatal(err)
	}
}

func TestContestHTTPRegistrationAndFields(t *testing.T) {
	now := time.Date(2026, 7, 5, 9, 0, 0, 0, time.UTC)
	repo := newMemoryRepository()
	service := newContestService(repo, func() time.Time { return now })
	admin, user := contestAdmin(), auth.Actor{UserID: 2}
	var created struct {
		Roles       []string         `json:"current_user_roles"`
		Permissions []string         `json:"current_user_permissions"`
		Problems    []map[string]any `json:"problems"`
	}
	contestRequest(t, service, admin, http.MethodPost, "", `{
		"title":"Round","visibility":"public","status":"published",
		"start_at":"2026-07-05T10:00:00Z","freeze_at":"2026-07-05T11:00:00Z","end_at":"2026-07-05T12:00:00Z",
		"problems":[{"problem_id":1,"label":"P2"}]}`, 201, &created)
	if created.Roles == nil || created.Permissions == nil || len(created.Permissions) != 0 || len(created.Problems) != 1 {
		t.Fatalf("missing create fields: %+v", created)
	}
	problem := created.Problems[0]
	if problem["label"] != "P2" || problem["display_order"] != float64(1) || problem["alias"] != nil || problem["sort_order"] != nil {
		t.Fatalf("unexpected problem fields: %v", problem)
	}
	var registration map[string]any
	contestRequest(t, service, user, http.MethodPost, "/101/registrations", `{"display_name":"  昵称  "}`, 201, &registration)
	if len(registration) != 4 || registration["display_name"] != "昵称" || registration["contest_id"] != float64(101) || registration["user_id"] != float64(2) || registration["registered_at"] == nil {
		t.Fatalf("unexpected registration fields: %v", registration)
	}
	contestRequest(t, service, user, http.MethodDelete, "/101/registrations", "", 204, nil)
	contestRequest(t, service, user, http.MethodDelete, "/101/registrations", "", 404, nil)
	contestRequest(t, service, user, http.MethodPost, "/101/registrations", `{"display_name":"again"}`, 201, nil)
	now = now.Add(time.Hour)
	contestRequest(t, service, user, http.MethodDelete, "/101/registrations", "", 409, nil)
	var board struct {
		Rows []map[string]json.RawMessage `json:"rows"`
	}
	contestRequest(t, service, user, http.MethodGet, "/101/scoreboard", "", 200, &board)
	if len(board.Rows) != 1 || string(board.Rows[0]["solved_count"]) != "0" || board.Rows[0]["accepted_count"] != nil {
		t.Fatalf("unexpected scoreboard fields: %v", board.Rows)
	}
	var cells []ScoreboardCell
	if err := json.Unmarshal(board.Rows[0]["cells"], &cells); err != nil || len(cells) != 1 || cells[0].Alias != "P2" {
		t.Fatalf("missing computed cell alias: %+v err=%v", cells, err)
	}
}

func TestPostgresContestHTTPRoleCatalogAndPermissions(t *testing.T) {
	pool := contestTestPool(t)
	contestExec(t, pool, `
		INSERT INTO contests(owner_user_id,title,visibility,status,start_at,freeze_at,end_at)
		VALUES (1,'Published',1,1,now(),now()+interval '1 hour',now()+interval '2 hours');
		INSERT INTO roles(code,display_name,scope) VALUES ('local_editor','Local editor',2);
		INSERT INTO role_permissions(role_id,permission_code)
		SELECT id,'contest.manage' FROM roles WHERE code='local_editor';
		INSERT INTO role_assignments(user_id,contest_id,role_id) SELECT 2,1,id FROM roles WHERE code='local_editor';`)
	service := postgresContestService(pool, nil)
	manager := auth.Actor{UserID: 2}
	var page ContestRoleAssignmentPage
	contestRequest(t, service, manager, http.MethodGet, "/1/roles", "", 200, &page)
	if len(page.AvailableRoles) != 4 || !slices.Contains(page.AvailableRoles, AvailableContestRole{Code: "local_editor", DisplayName: "Local editor"}) ||
		page.Total != 1 || len(page.Items) != 1 || page.Items[0].Role != "local_editor" {
		t.Fatalf("role page: %+v", page)
	}
	contestRequest(t, service, auth.Actor{UserID: 3}, http.MethodGet, "/1/roles", "", 403, nil)
	var record ContestRecord
	contestRequest(t, service, manager, http.MethodPatch, "/1", `{"title":"Edited"}`, 200, &record)
	if !slices.Equal(record.CurrentUserPermissions, []authz.Permission{authz.PermissionContestManage}) {
		t.Fatalf("patch permissions: %v", record.CurrentUserPermissions)
	}
	contestExec(t, pool, `DELETE FROM role_permissions WHERE role_id=(SELECT id FROM roles WHERE code='local_editor')`)
	contestRequest(t, service, manager, http.MethodGet, "/1", "", 200, &record)
	if !slices.Equal(record.CurrentUserRoles, []auth.Role{"local_editor"}) || record.CurrentUserPermissions == nil || len(record.CurrentUserPermissions) != 0 {
		t.Fatalf("changed roles/permissions: %v %v", record.CurrentUserRoles, record.CurrentUserPermissions)
	}
	contestRequest(t, service, manager, http.MethodGet, "/1/roles", "", 403, nil)
}

func TestPostgresPrivateSubmissionHistoryHTTP(t *testing.T) {
	pool := contestTestPool(t)
	seedRunningContest(t, pool)
	// User 5 was a judge, never a participant. Only the first verdict predates freeze.
	contestExec(t, pool, `
		UPDATE contests SET visibility=0,invite_code_hash=repeat('b',64),freeze_at=now()-interval '1 hour' WHERE id=1;
		INSERT INTO role_assignments(user_id,contest_id,role_id) SELECT 5,1,id FROM roles WHERE code='contest_judge';
		INSERT INTO submissions(user_id,problem_id,contest_id,language_id,source_code,submitted_at)
			VALUES (5,1,1,1,'fixture',now()-interval '90 minutes');
		INSERT INTO judge_attempts(submission_id,problem_id,test_case_set_id,time_limit_ms,memory_limit_kb,status,verdict,finished_at)
			VALUES (1,1,1,1000,1024,3,1,now()-interval '89 minutes');
		INSERT INTO test_case_results(judge_attempt_id,case_index,verdict,time_ms) VALUES (1,1,1,1);`)
	solveRunningProblem(t, pool, 5)
	solveRunningProblem(t, pool, 3)
	service := postgresContestService(pool, nil)
	repo := submission.NewSQLRepositoryWithTxRunner(db.New(pool), pool)
	reader := submission.NewSubmissionReader(repo, service)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("actor", auth.Actor{UserID: 5}) })
	submission.NewModule(submission.NewHandler(submission.NewService(nil, reader, nil, nil))).RegisterRoutes(router.Group("/api/v1"))
	get := func(path string, status int, data any) {
		t.Helper()
		requestJSON(t, router, http.MethodGet, "/api/v1/submissions"+path, "", status, data)
	}
	owner := auth.Actor{UserID: 1}
	get("/3/source", 200, nil)
	if err := service.RevokeContestRole(t.Context(), owner, 1, 5, "contest_judge", ContestRoleRevokeInput{Reason: "duty ended"}); err != nil {
		t.Fatal(err)
	}
	get("/3", 403, nil)
	get("/3/source", 403, nil)
	get("/2/source", 200, nil)
	type item map[string]any
	checkFrozen := func(row item) {
		t.Helper()
		if row["id"] != float64(2) || row["status"] != "frozen" || row["visibility"] != "frozen" {
			t.Fatal("own late verdict was not frozen")
		}
		for _, key := range []string{"result", "cases", "judged_at", "time_ms", "memory_kb", "admin_diagnostics", "source_code"} {
			if _, found := row[key]; found {
				t.Fatalf("frozen history includes %s", key)
			}
		}
	}
	var visible, hidden item
	get("/1", 200, &visible)
	if visible["status"] != "accepted" || visible["result"] == nil || visible["cases"] == nil || visible["admin_diagnostics"] != nil {
		t.Fatal("unexpected personal pre-freeze detail")
	}
	get("/2", 200, &hidden)
	checkFrozen(hidden)
	list := func(path string) []item {
		t.Helper()
		var page struct{ Items []item }
		get(path, 200, &page)
		return page.Items
	}
	mine := list("/mine")
	if len(mine) != 2 || mine[1]["id"] != float64(1) || mine[1]["admin_diagnostics"] != nil {
		t.Fatal("personal history includes unauthorized records or diagnostics")
	}
	checkFrozen(mine[0])
	accepted := list("?status=accepted")
	if len(accepted) != 1 || accepted[0]["id"] != float64(1) {
		t.Fatal("status filter exposed frozen verdict")
	}
	frozen := list("/cursor?status=frozen")
	if len(frozen) != 1 {
		t.Fatal("frozen status filter missed personal submission")
	}
	checkFrozen(frozen[0])

	// The same submission becomes visible at end_at and survives soft deletion.
	end := time.Now().Add(-time.Minute)
	if _, err := service.UpdateContest(t.Context(), owner, 1, ContestUpdateInput{EndAt: &end}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.DeleteContest(t.Context(), owner, 1); err != nil {
		t.Fatal(err)
	}
	var historical item
	get("/2", 200, &historical)
	if historical["status"] != "accepted" || historical["cases"] == nil || historical["admin_diagnostics"] != nil {
		t.Fatal("unexpected personal result after contest end and deletion")
	}
	get("/3", 403, nil)
}
