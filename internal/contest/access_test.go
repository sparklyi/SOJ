package contest

import (
	"slices"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/postgres/db"
	"SOJ/internal/problem"
	"SOJ/internal/submission"
)

func TestPostgresContestSourceAccessIsScopedToOneContest(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	contestExec(t, pool, `
		INSERT INTO contests(owner_user_id,title,visibility,status,start_at,freeze_at,end_at)
		SELECT 1,'Contest '||n,1,1,now()-interval '1 hour',now()-interval '10 minutes',now()+interval '1 hour'
		FROM generate_series(1,2) n;
		INSERT INTO roles(code,display_name,scope) VALUES ('local_jury','Local jury',2);
		INSERT INTO role_permissions(role_id,permission_code)
		SELECT id,permission FROM roles CROSS JOIN (VALUES ('contest.read'),('contest.judge')) p(permission)
		WHERE code='local_jury';`)
	service := postgresContestService(pool, nil)
	owner := auth.Actor{UserID: 1}
	viewer := auth.Actor{UserID: 2, Permissions: make([]auth.Permission, 1, 4)}
	viewer.Permissions[0] = authz.PermissionProblemCreate
	contestRequest(t, service, owner, "POST", "/1/roles", `{"user_id":2,"role":"local_jury","reason":"test jury"}`, 200, nil)
	now := time.Now()
	subs := []submission.ContestSubmissionVisibility{
		{ID: 1, ContestID: 1, UserID: 3, SubmittedAt: now, JudgedAt: &now},
		{ID: 2, ContestID: 2, UserID: 3, SubmittedAt: now, JudgedAt: &now},
	}
	for _, sub := range subs {
		allowed, err := service.CanReadSubmissionSource(ctx, viewer, sub)
		if err != nil || allowed != (sub.ContestID == 1) {
			t.Fatalf("contest %d source: allowed=%v err=%v", sub.ContestID, allowed, err)
		}
	}
	visibility, err := service.SubmissionResultVisibilities(ctx, viewer, subs)
	if err != nil || !visibility[1].ShowAdminDiagnostics || !visibility[1].ShowResult || visibility[2].ShowAdminDiagnostics || visibility[2].ShowResult {
		t.Fatalf("scoped visibility: %+v err=%v", visibility, err)
	}
	want := []auth.Permission{authz.PermissionProblemCreate, "", "", ""}
	if !slices.Equal(viewer.Permissions[:cap(viewer.Permissions)], want) {
		t.Fatal("modified request actor's permission slice")
	}
	contestRequest(t, service, owner, "DELETE", "/1/roles/local_jury/users/2", `{"reason":"jury finished"}`, 204, nil)
	if ok, err := service.CanReadSubmissionSource(ctx, viewer, subs[0]); err != nil || ok {
		t.Fatalf("source after revoke: allowed=%v err=%v", ok, err)
	}
	contestRequest(t, service, owner, "DELETE", "/1", "", 204, nil)
	if _, err := service.CanReadSubmissionSource(ctx, viewer, subs[0]); codeOf(err) != "contest.not_found" {
		t.Fatalf("source after deletion: %v", err)
	}
}

func TestPrivateSubmissionHistoryAfterStaffRevoke(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	contestExec(t, pool, `
		INSERT INTO contests(owner_user_id,title,visibility,invite_code_hash,status,start_at,freeze_at,end_at)
		VALUES (1,'Private',0,repeat('b',64),1,now()-interval '2 hours',now()-interval '1 hour',now()+interval '1 hour');
		INSERT INTO role_assignments(user_id,contest_id,role_id)
		SELECT 2,1,id FROM roles WHERE code='contest_judge'`)
	service := postgresContestService(pool, func() time.Time { return time.Now().Add(-3 * time.Hour) })
	owner, viewer := auth.Actor{UserID: 1}, auth.Actor{UserID: 2}
	now := time.Now()
	before := now.Add(-90 * time.Minute)
	early := submission.ContestSubmissionVisibility{ID: 1, ContestID: 1, UserID: 2, SubmittedAt: before, JudgedAt: &before}
	late := submission.ContestSubmissionVisibility{ID: 2, ContestID: 1, UserID: 2, SubmittedAt: now, JudgedAt: &now}
	if v, err := service.SubmissionResultVisibility(ctx, viewer, late); err != nil || !v.ShowAdminDiagnostics {
		t.Fatalf("staff view: %+v err=%v", v, err)
	}
	if err := service.RevokeContestRole(ctx, owner, 1, 2, "contest_judge", ContestRoleRevokeInput{Reason: "duty ended"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetContest(ctx, viewer, 1); codeOf(err) != "contest.not_allowed" {
		t.Fatalf("restored contest access: %v", err)
	}
	history, err := service.SubmissionResultVisibilities(ctx, viewer, []submission.ContestSubmissionVisibility{early, late})
	if err != nil || !history[1].ShowResult || history[1].ShowAdminDiagnostics || history[2].ShowResult || history[2].ShowAdminDiagnostics || history[2].Visibility != "frozen" {
		t.Fatalf("revoked user's results: %+v err=%v", history, err)
	}
	if v, err := service.SubmissionResultVisibility(ctx, viewer, late); err != nil || v != history[2] {
		t.Fatalf("detail differs from list: %+v err=%v", v, err)
	}
	other := late
	other.UserID = 3
	if _, err := service.SubmissionResultVisibilities(ctx, viewer, []submission.ContestSubmissionVisibility{early, other}); codeOf(err) != "contest.not_allowed" {
		t.Fatalf("leaked another participant's submission: %v", err)
	}
	if _, err := service.Scoreboard(ctx, viewer, 1, ScoreboardQuery{PageSize: 10, View: ScoreboardViewLive}); codeOf(err) != "contest.not_allowed" {
		t.Fatalf("restored scoreboard access: %v", err)
	}
}

func TestPostgresDeletedContestRejudgeHistoryAuthorization(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	seedRunningContest(t, pool)
	solveRunningProblem(t, pool, 2)
	contestExec(t, pool, `
		UPDATE contests SET freeze_at=statement_timestamp(),end_at=statement_timestamp() WHERE id=1;
		INSERT INTO role_assignments(user_id,contest_id,role_id)
		SELECT 2,1,id FROM roles WHERE code='contest_manager' UNION ALL SELECT 3,1,id FROM roles WHERE code='contest_judge';
		INSERT INTO role_assignments(user_id,role_id) SELECT 4,id FROM roles WHERE code='admin'`)
	service := postgresContestService(pool, nil)
	policy := struct {
		*Service
		*problem.ProblemReader
	}{service, problem.NewProblemReader(problem.NewPostgresRepository(pool), nil, service)}
	repo := submission.NewSQLRepositoryWithTxRunner(db.New(pool), pool)
	batches := submission.NewRejudgeService(repo, policy, nil)
	owner := auth.Actor{UserID: 1}
	global := auth.Actor{UserID: 4, Permissions: []auth.Permission{authz.PermissionContestManageAll}}
	contestID := int64(1)
	input := submission.CreateRejudgeBatchInput{ContestID: &contestID, Reason: "recheck"}
	batch, err := batches.CreateBatch(ctx, auth.Actor{UserID: 3}, input)
	if err != nil || batch.TotalCount != 1 {
		t.Fatalf("create before deletion: %+v err=%v", batch, err)
	}
	if _, err := service.DeleteContest(ctx, owner, 1); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []auth.Actor{owner, global} {
		if detail, err := batches.GetBatch(ctx, actor, batch.ID); err != nil || len(detail.Items) != 1 {
			t.Fatalf("historical batch for %d: %+v err=%v", actor.UserID, detail, err)
		}
		if _, err := batches.CreateBatch(ctx, actor, input); codeOf(err) != "contest.not_found" {
			t.Fatalf("created batch on deleted contest: %v", err)
		}
	}
	for _, id := range []int64{2, 3, 5} {
		actor := auth.Actor{UserID: id}
		if _, err := batches.GetBatch(ctx, actor, batch.ID); codeOf(err) != "contest.not_allowed" {
			t.Fatalf("historical read for %d: %v", id, err)
		}
		if _, err := batches.CancelBatch(ctx, actor, batch.ID, "stopped"); codeOf(err) != "contest.not_allowed" {
			t.Fatalf("historical cancel for %d: %v", id, err)
		}
	}
	canceled, err := batches.CancelBatch(ctx, global, batch.ID, "stopped")
	if err != nil || canceled.CanceledCount != 1 {
		t.Fatalf("cancel deleted contest batch: %+v err=%v", canceled, err)
	}
}

func TestPostgresContestProblemAssociation(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	contestExec(t, pool, `
		INSERT INTO problems(owner_user_id,title,status,visibility) VALUES
			(2,'Public',3,1),(1,'Owned contest',3,2),(2,'Other contest',3,2),
			(1,'Private',3,0),(1,'Draft',0,2),(2,'Pending',1,1),(1,'Rejected',2,1),
			(2,'Deleted',3,1),(3,'Editor owned',3,2);
		UPDATE problems SET deleted_at=now() WHERE id=8`)
	service := postgresContestService(pool, nil)
	creator := auth.Actor{UserID: 1, Permissions: []auth.Permission{authz.PermissionContestCreate}}
	contestManager := auth.Actor{UserID: 4, Permissions: []auth.Permission{authz.PermissionContestManageAll}}
	start := time.Now().Add(time.Hour)
	input := ContestInput{
		Title: "Round", Visibility: VisibilityPublic, Status: StatusPublished,
		StartAt: start, FreezeAt: start.Add(time.Hour), EndAt: start.Add(2 * time.Hour),
		Problems: []ContestProblemInput{{ProblemID: 1, Label: "A"}, {ProblemID: 2, Label: "B"}},
	}
	contest, err := service.CreateContest(ctx, creator, input)
	if err != nil {
		t.Fatal(err)
	}
	// Even broad contest management must not confer access to someone else's problems.
	for _, actor := range []auth.Actor{creator, contestManager} {
		attempt := input
		attempt.Problems = []ContestProblemInput{{ProblemID: 1, Label: "A"}, {ProblemID: 3, Label: "B"}}
		if _, err := service.CreateContest(ctx, actor, attempt); codeOf(err) != "contest.problem_not_found" {
			t.Fatalf("attached a guessed contest-only problem as %d: %v", actor.UserID, err)
		}
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM contests").Scan(&count); err != nil || count != 1 {
		t.Fatalf("unauthorized creation was not rolled back: count=%d err=%v", count, err)
	}
	if _, err := service.GrantContestRole(ctx, creator, contest.ID, ContestRoleGrantInput{
		UserID: 3, Role: "contest_manager", Reason: "edit tasks",
	}); err != nil {
		t.Fatal(err)
	}
	editor := auth.Actor{UserID: 3, Permissions: []auth.Permission{authz.PermissionContestCreate}}
	if _, err := service.CreateContest(ctx, editor, input); codeOf(err) != "contest.problem_not_found" {
		t.Fatalf("scoped role allowed copying contest-only tasks to a new contest: %v", err)
	}
	replace := func(actor auth.Actor, problems ...ContestProblemInput) (ContestRecord, error) {
		return service.UpdateContest(ctx, actor, contest.ID, ContestUpdateInput{Problems: &problems})
	}
	kept := ContestProblemInput{ProblemID: 2, Label: "A"}
	added := ContestProblemInput{ProblemID: 9, Label: "B"}
	updated, err := replace(editor, kept, added)
	if err != nil || len(updated.Problems) != 2 || updated.Problems[0].Title != "Owned contest" ||
		updated.Problems[0].Label != "A" || updated.Problems[1].Title != "Editor owned" {
		t.Fatalf("editor failed to reorder, relabel and add own problem: %+v err=%v", updated.Problems, err)
	}
	other := ContestProblemInput{ProblemID: 3, Label: "C"}
	if _, err := replace(editor, kept, other); codeOf(err) != "contest.problem_not_found" {
		t.Fatalf("scoped role allowed adding another author's contest-only task: %v", err)
	}
	for _, actor := range []auth.Actor{creator, editor, contestManager, contestAdmin()} {
		for _, id := range []int64{4, 5, 6, 7, 8, 99} {
			if _, err := replace(actor, kept, ContestProblemInput{ProblemID: id, Label: "X"}); codeOf(err) != "contest.problem_not_found" {
				t.Fatalf("user=%d attached ineligible problem=%d: %v", actor.UserID, id, err)
			}
		}
	}
	unchanged, err := service.GetContest(ctx, creator, contest.ID)
	if err != nil || !slices.Equal(unchanged.Problems, updated.Problems) {
		t.Fatalf("denied replacement corrupted existing problems: %+v err=%v", unchanged.Problems, err)
	}
	if _, err := replace(contestAdmin(), other); err != nil {
		t.Fatalf("problem.manage_all cannot attach another owner's contest problem: %v", err)
	}
	if _, err := replace(editor, other, kept); codeOf(err) != "contest.problem_not_found" {
		t.Fatalf("former association survived removal: %v", err)
	}
	contestExec(t, pool, "UPDATE problems SET visibility=0 WHERE id=3")
	if _, err := replace(editor, other); codeOf(err) != "contest.problem_not_found" {
		t.Fatalf("existing membership bypassed private visibility: %v", err)
	}
}

func TestPostgresContestProblemExposure(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	contestExec(t, pool, `
		INSERT INTO contests(owner_user_id,title,status,visibility,start_at,freeze_at,end_at)
		VALUES (1,'Upcoming',1,1,now()+interval '1 hour',now()+interval '2 hours',now()+interval '3 hours');
		INSERT INTO problems(owner_user_id,title,status,visibility) VALUES (1,'Secret',3,2),(1,'Public',3,1);
		INSERT INTO contest_problems(contest_id,problem_id,label,display_order) VALUES (1,1,'A',1),(1,2,'B',2);
		INSERT INTO role_assignments(user_id,contest_id,role_id) SELECT 3,1,id FROM roles WHERE code='contest_staff'`)
	service := postgresContestService(pool, nil)
	participant := auth.Actor{UserID: 2}
	staff := auth.Actor{UserID: 3}
	spectator := auth.Actor{UserID: 4}
	if _, err := service.Register(ctx, participant, 1, RegistrationInput{DisplayName: "Alice"}); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []auth.Actor{participant, spectator} {
		var detail ContestRecord
		contestRequest(t, service, actor, "GET", "/1", "", 200, &detail)
		if len(detail.Problems) != 0 {
			t.Fatal("contest detail revealed tasks before the start")
		}
		var board ScoreboardResponse
		contestRequest(t, service, actor, "GET", "/1/scoreboard", "", 200, &board)
		if board.Problems == nil || len(board.Problems) != 0 || len(board.Rows) != 1 || len(board.Rows[0].Cells) != 0 {
			t.Fatal("scoreboard revealed tasks before the start or hid the participant list")
		}
	}
	for _, actor := range []auth.Actor{{UserID: 1}, staff, {UserID: 5, Permissions: []auth.Permission{authz.PermissionContestManageAll}}} {
		detail, err := service.GetContest(ctx, actor, 1)
		if err != nil || len(detail.Problems) != 2 || detail.Problems[0].Title != "Secret" {
			t.Fatalf("missing staff preview for user %d: %v", actor.UserID, err)
		}
		if err := service.ValidateSubmission(ctx, actor, 1, 1); codeOf(err) != "contest.not_started" {
			t.Fatalf("preview authorized early problem access: %v", err)
		}
	}
	contestExec(t, pool, `UPDATE contests SET start_at=now()-interval '1 minute' WHERE id=1;
		UPDATE contest_participants SET registered_at=now()-interval '2 minutes' WHERE contest_id=1`)
	for _, actor := range []auth.Actor{participant, staff} {
		for _, id := range []int64{1, 2} {
			if err := service.ValidateSubmission(ctx, actor, id, 1); err != nil {
				t.Fatalf("running access for user=%d problem=%d: %v", actor.UserID, id, err)
			}
		}
	}
	for _, id := range []int64{1, 99} {
		if err := service.ValidateSubmission(ctx, spectator, id, 1); codeOf(err) != "contest.registration_required" {
			t.Fatalf("spectator could probe membership for problem=%d: %v", id, err)
		}
	}
	for _, update := range []string{"visibility=0", "visibility=2,status=0", "status=3,deleted_at=now()"} {
		contestExec(t, pool, "UPDATE problems SET "+update+" WHERE id=1")
		if err := service.ValidateSubmission(ctx, participant, 1, 1); codeOf(err) != "contest.problem_not_found" {
			t.Fatalf("withdrawn task still available after %s: %v", update, err)
		}
		detail, err := service.GetContest(ctx, participant, 1)
		if err != nil || len(detail.Problems) != 2 || detail.Problems[0].Title != "" || detail.Problems[1].Title != "Public" {
			t.Fatalf("withdrawn problem title or wrong columns after %s: %v", update, err)
		}
		board, err := service.Scoreboard(ctx, participant, 1, ScoreboardQuery{PageSize: 10})
		if err != nil || len(board.Problems) != 2 || board.Problems[0].Title != "" ||
			len(board.Rows) != 1 || len(board.Rows[0].Cells) != 2 {
			t.Fatalf("withdrawal leaked a title or changed scoreboard cells after %s: %v", update, err)
		}
	}
}
