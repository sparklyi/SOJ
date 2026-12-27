package contest

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/judge"
	"SOJ/internal/postgres/db"
	"SOJ/internal/submission"

	"github.com/jackc/pgx/v5/pgxpool"
)

func singleCaseResult(verdict judge.Verdict) judge.Result {
	result := judge.Result{Verdict: verdict}
	if verdict == judge.VerdictAccepted || verdict == judge.VerdictWrongAnswer {
		result.Cases = []judge.CaseResult{{Index: 1, Verdict: verdict}}
	}
	return result
}

// Start from real judgment history. Rejudging the first wrong submission changes
// the live winner but must never change the tied score that was public at freeze.
func seedStandings(t *testing.T, pool *pgxpool.Pool, start time.Time) {
	t.Helper()
	contestExec(t, pool, `INSERT INTO contests(owner_user_id,title,visibility,status,start_at,freeze_at,end_at)
		VALUES (1,'Ranked',1,1,$1,$2,$3)`, start, start.Add(time.Hour), start.Add(2*time.Hour))
	contestExec(t, pool, `
		INSERT INTO problems(owner_user_id,title,status,visibility,content) VALUES (1,'First',3,2,'statement'),(1,'Second',3,2,'statement');
		INSERT INTO contest_problems(contest_id,problem_id,label,display_order) VALUES (1,1,'P2',1),(1,2,'P10',2);
		INSERT INTO languages(slug,name,time_limit_ms,memory_limit_kb) VALUES ('go','Go',1000,1024);
		INSERT INTO test_case_sets(problem_id,storage_key,checksum_sha256,size_bytes,case_count,is_current,uploaded_by_user_id)
			SELECT id,'fixture-' || id,repeat('a',64),1,1,true,1 FROM problems ORDER BY id;
		INSERT INTO contest_participants(contest_id,user_id,display_name) VALUES (1,3,'same'),(1,2,'same'),(1,4,'other');
		INSERT INTO submissions(user_id,problem_id,contest_id,language_id,source_code,submitted_at)
			SELECT user_id,problem_id,1,1,'fixture',start_at+mins*interval '1 min'
			FROM contests CROSS JOIN (VALUES (1,2,1,10),(2,2,1,10),(3,3,1,30),(4,4,1,15),(5,4,2,60),(6,1,1,1),(7,2,2,75))
				AS s(seq,user_id,problem_id,mins) ORDER BY seq;
		INSERT INTO judge_attempts(submission_id,problem_id,test_case_set_id,time_limit_ms,memory_limit_kb,status,verdict,finished_at)
			SELECT s.id,s.problem_id,s.problem_id,1000,1024,CASE WHEN v IS NULL THEN 0 ELSE 3 END,v,c.start_at+mins*interval '1 min'
			FROM submissions s JOIN contests c ON c.id=s.contest_id
			JOIN (VALUES (1,7,55),(2,1,20),(3,1,60),(4,2,61),(5,1,61),(6,1,2),(7,NULL,NULL))
				AS a(sub_id,v,mins) ON a.sub_id=s.id ORDER BY s.id;
		INSERT INTO rejudge_batches(contest_id,requested_by_user_id,request_reason) VALUES (1,1,'prior rejudge');
		INSERT INTO judge_attempts(submission_id,problem_id,test_case_set_id,rejudge_batch_id,time_limit_ms,memory_limit_kb,status,verdict,finished_at)
			SELECT 1,1,1,1,1000,1024,3,1,end_at+interval '1 min' FROM contests;
		INSERT INTO test_case_results(judge_attempt_id,case_index,verdict,time_ms)
			SELECT id,1,verdict,1 FROM judge_attempts WHERE status=3;`)
	q := db.New(pool)
	for _, id := range []int64{2, 3, 4} {
		if err := q.RecomputeSubmissionScore(t.Context(), db.RecomputeSubmissionScoreParams{ContestID: 1, UserID: id, StartAt: timestamptz(start)}); err != nil {
			t.Fatalf("seed participant projection: %v", err)
		}
	}
}

func TestPostgresFreezeFinalAndRejudge(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	start := contestTime(time.Now().Add(-3 * time.Hour))
	seedStandings(t, pool, start)
	service := postgresContestService(pool, time.Now)
	contestID := int64(1)
	viewer := auth.Actor{UserID: 2}
	load := func(actor auth.Actor, view ScoreboardView, cursor string, size int32) ScoreboardResponse {
		t.Helper()
		board, err := service.Scoreboard(ctx, actor, contestID, ScoreboardQuery{View: view, PageSize: size, Cursor: cursor})
		if err != nil {
			t.Fatalf("load %s standings: %v", view, err)
		}
		return board
	}
	for _, view := range []ScoreboardView{ScoreboardViewFinal, ScoreboardViewFrozen} {
		if _, err := service.Scoreboard(ctx, viewer, 1, ScoreboardQuery{View: view, PageSize: 1}); codeOf(err) != "contest.scoreboard_not_ready" {
			t.Fatalf("unpublished %s board: %v", view, err)
		}
	}
	if _, err := service.Scoreboard(ctx, viewer, 1, ScoreboardQuery{View: ScoreboardViewLive, PageSize: 1}); codeOf(err) != "contest.scoreboard_hidden" {
		t.Fatalf("post-freeze live board: %v", err)
	}
	generate := func(frozen, final int) {
		t.Helper()
		result, err := service.GenerateDueScoreSnapshots(ctx, 1)
		if err != nil || result.Frozen != frozen || result.Final != final {
			t.Fatalf("generation = %+v, %v, want %d/%d", result, err, frozen, final)
		}
	}
	generate(1, 0)
	generate(0, 0)
	live := load(contestAdmin(), ScoreboardViewLive, "", 10)
	if len(live.Rows) != 3 || live.Rows[0].UserID != 2 || live.Rows[0].PenaltyMinutes != 10 || live.Rows[0].Cells[0].Attempts != 0 {
		t.Fatalf("live standings = %+v", live.Rows)
	}
	frozen := load(viewer, ScoreboardViewFrozen, "", 10)
	if len(frozen.Rows) != 3 || frozen.Rows[0].PenaltyMinutes != 30 || frozen.Rows[0].Cells[0].Attempts != 1 ||
		frozen.Rows[0].Cells[0].Alias != "P2" || frozen.Rows[1].Cells[0].Status != CellAccepted {
		t.Fatalf("cutoff standings = %+v", frozen.Rows)
	}
	if cell := frozen.Rows[2].Cells[1]; cell.Status != CellFrozen || cell.FrozenAttempts != 1 || cell.AcceptedAt != nil || cell.LastSubmissionID != nil {
		t.Fatalf("leaked freeze-boundary verdict = %+v", cell)
	}
	if cell := frozen.Rows[2].Cells[0]; cell.Status != CellFrozen || cell.FrozenAttempts != 1 || cell.Attempts != 0 {
		t.Fatalf("late judgment = %+v", cell)
	}
	cursor := ""
	for i, rank := range []int32{1, 1, 3} {
		page := load(viewer, ScoreboardViewFrozen, cursor, 1)
		if len(page.Rows) != 1 || page.Rows[0].Rank != rank || page.Rows[0].UserID != int64(i+2) || (page.NextCursor == nil) != (i == 2) {
			t.Fatalf("frozen page %d = %+v", i+1, page)
		}
		if page.NextCursor != nil {
			cursor = *page.NextCursor
		}
	}
	// A submission with a pending attempt blocks final publication, even if
	// the freeze was published in an earlier worker run.
	repo := submission.NewSQLRepositoryWithTxRunner(db.New(pool), pool)
	finish := func(id int64, verdict judge.Verdict) {
		t.Helper()
		ok, err := repo.CompleteJudgeAttemptResult(ctx, submission.CompleteJudgeAttemptResultInput{
			AttemptKey: strconv.FormatInt(id, 10), Result: singleCaseResult(verdict),
		})
		if err != nil || !ok {
			t.Fatalf("finish attempt %d: persisted=%v err=%v", id, ok, err)
		}
	}
	finish(7, judge.VerdictSystemError)
	generate(0, 1)
	first := load(viewer, ScoreboardViewFinal, "", 1)
	if first.NextCursor == nil || first.Rows[0].PenaltyMinutes != 10 {
		t.Fatalf("initial final = %+v", first)
	}
	batch, err := repo.CreateRejudgeBatchWithItems(ctx, submission.CreateRejudgeBatchRecordInput{
		ContestID: &contestID, RequestedByUserID: 1, Reason: "contest projection", RequestedAt: time.Now(),
	})
	if err != nil || batch.TotalCount != 7 {
		t.Fatalf("batch=%+v err=%v", batch, err)
	}
	generate(0, 0)
	if _, err := service.Scoreboard(ctx, viewer, 1, ScoreboardQuery{PageSize: 1}); codeOf(err) != "contest.scoreboard_not_ready" {
		t.Fatalf("final remained visible during rejudge: %v", err)
	}
	items, err := repo.ListRejudgeBatchItems(ctx, batch.ID)
	if err != nil || len(items) != 7 {
		t.Fatalf("rejudge members=%d err=%v", len(items), err)
	}
	for _, item := range items {
		switch item.SubmissionID {
		case 1:
			finish(item.AttemptID, judge.VerdictWrongAnswer)
		case 2:
			finish(item.AttemptID, judge.VerdictCanceled)
		case 3, 7:
			finish(item.AttemptID, judge.VerdictSystemError)
		default:
			finish(item.AttemptID, judge.VerdictAccepted)
		}
	}
	generate(0, 1)
	generate(0, 0)
	if _, err := service.Scoreboard(ctx, viewer, 1, ScoreboardQuery{PageSize: 1, Cursor: *first.NextCursor}); codeOf(err) != "invalid_cursor" {
		t.Fatalf("stale cursor: %v", err)
	}
	final := load(viewer, ScoreboardViewFinal, "", 10)
	if len(final.Rows) != 3 || final.Rows[0].UserID != 4 || final.Rows[0].SolvedCount != 2 || final.Rows[0].PenaltyMinutes != 75 ||
		final.Rows[1].Rank != 2 || final.Rows[2].Rank != 2 || final.Rows[1].Cells[0].Attempts != 1 ||
		final.Rows[1].PenaltyMinutes != 30 || final.Rows[2].PenaltyMinutes != 30 {
		t.Fatalf("rejudged final = %+v", final.Rows)
	}
	contestExec(t, pool, `UPDATE problems SET title='Current' WHERE id=1`)
	again := load(viewer, ScoreboardViewFrozen, "", 10)
	if !again.GeneratedAt.Equal(frozen.GeneratedAt) || !reflect.DeepEqual(again.Rows, frozen.Rows) || again.Problems[0].Title != "Current" {
		t.Fatalf("frozen standings changed after rejudge = %+v", again)
	}
	if _, err := service.DeleteContest(ctx, contestAdmin(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Scoreboard(ctx, viewer, 1, ScoreboardQuery{PageSize: 1}); codeOf(err) != "contest.not_found" {
		t.Fatalf("deleted scoreboard: %v", err)
	}
	reader := submission.NewSubmissionReader(repo, service)
	history, total, err := reader.ListSubmissions(ctx, viewer, submission.ListSubmissionsInput{Limit: 10})
	if err != nil || total != 3 || len(history) != 3 {
		t.Fatalf("submission history after deletion: got %d/%d, err=%v", len(history), total, err)
	}
}

func TestPostgresStandingsPublicationAtomicAndConcurrent(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	contestExec(t, pool, `
		INSERT INTO contests(owner_user_id,title,visibility,status,start_at,freeze_at,end_at)
		VALUES (1,'Race',1,1,now()-interval '2 hours',now()-interval '1 hour',now()-interval '1 minute');
		INSERT INTO contest_participants(contest_id,user_id,display_name) VALUES(1,2,'alice'),(1,3,'bob')`)
	repo := NewPostgresRepository(pool)
	err := repo.WriteStandings(ctx, func(tx standingsWriter) error {
		if _, err := tx.LockContest(ctx, 1); err != nil {
			return err
		}
		// The invalid participant must roll back both rows and the publication marker.
		return tx.PublishFrozenStandings(ctx, 1, []ScoreboardRow{
			{UserID: 2, Rank: 1, displayOrder: 1, Cells: []ScoreboardCell{}},
			{UserID: 4, Rank: 1, displayOrder: 2, Cells: []ScoreboardCell{}},
		})
	})
	if err == nil {
		t.Fatal("accepted a nonparticipant frozen row")
	}
	var count int
	var unpublished bool
	err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM contest_frozen_standings),frozen_standings_published_at IS NULL FROM contests WHERE id=1`).Scan(&count, &unpublished)
	if err != nil || count != 0 || !unpublished {
		t.Fatalf("failed publication: count=%d unpublished=%t err=%v", count, unpublished, err)
	}
	service := postgresContestService(pool, time.Now)
	type outcome struct {
		created ScoreSnapshotGenerationResult
		err     error
	}
	const workers = 4
	results := make(chan outcome, workers)
	start := make(chan struct{})
	for range workers {
		go func() {
			<-start
			created, err := service.GenerateDueScoreSnapshots(ctx, 10)
			results <- outcome{created, err}
		}()
	}
	close(start)
	var total ScoreSnapshotGenerationResult
	for range workers {
		res := <-results
		if res.err != nil {
			t.Errorf("concurrent worker: %v", res.err)
		}
		total.Frozen += res.created.Frozen
		total.Final += res.created.Final
	}
	if total.Frozen != 1 || total.Final != 1 {
		t.Fatalf("publication totals=%+v", total)
	}
	board, err := service.Scoreboard(ctx, auth.Actor{UserID: 2}, 1, ScoreboardQuery{View: ScoreboardViewFrozen, PageSize: 10})
	if err != nil || len(board.Rows) != 2 || board.Rows[0].Cells == nil || board.Rows[1].Rank != 1 {
		t.Fatalf("empty problem list: board=%+v err=%v", board, err)
	}
}

func TestPostgresRankingAndCellsShareReadSnapshot(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	start := contestTime(time.Now().Add(-3 * time.Hour))
	seedStandings(t, pool, start)
	repo := NewPostgresRepository(pool)
	submissions := submission.NewSQLRepositoryWithTxRunner(db.New(pool), pool)
	err := repo.ReadScoreboard(ctx, func(tx scoreboardReader) error {
		contest, err := tx.GetContest(ctx, 1)
		if err != nil {
			return err
		}
		participants, err := tx.ListScoreboardParticipants(ctx, 1, scoreboardCursor{}, 1)
		if err != nil {
			return err
		}
		if len(participants) != 1 || participants[0].UserID != 2 || participants[0].SolvedCount != 1 {
			t.Fatalf("initial rank: %+v", participants)
		}
		ok, err := submissions.CompleteJudgeAttemptResult(ctx, submission.CompleteJudgeAttemptResultInput{AttemptKey: "7", Result: singleCaseResult(judge.VerdictAccepted)})
		if err != nil || !ok {
			t.Fatalf("concurrent verdict: %v %v", ok, err)
		}
		problems, err := tx.ListContestProblems(ctx, 1)
		if err != nil {
			return err
		}
		rows, err := scoreRows(ctx, tx, contest, problems, participants, false)
		if err != nil {
			return err
		}
		if rows[0].Cells[1].Status != CellNone {
			t.Fatalf("old rank mixed with new verdict: %+v", rows[0])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Even if the API host's clock trails PostgreSQL, the next page must see
	// the just-committed verdict together with the new participant total.
	service := postgresContestService(pool, func() time.Time { return time.Now().Add(-time.Minute) })
	updated, err := service.Scoreboard(ctx, contestAdmin(), 1, ScoreboardQuery{PageSize: 1, View: ScoreboardViewLive})
	if err != nil || len(updated.Rows) != 1 || updated.Rows[0].SolvedCount != 2 || updated.Rows[0].Cells[1].Status != CellAccepted {
		t.Fatalf("next request missed verdict: %+v err=%v", updated, err)
	}
}

func seedRunningContest(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	contestExec(t, pool, `
		INSERT INTO contests(owner_user_id,title,visibility,status,start_at,freeze_at,end_at)
		VALUES (1,'Live',1,1,now()-interval '2 hours',now()+interval '1 hour',now()+interval '2 hours');
		INSERT INTO problems(owner_user_id,title,status,visibility,content) VALUES (1,'First',3,2,'statement');
		INSERT INTO contest_problems(contest_id,problem_id,label,display_order) VALUES (1,1,'P2',1);
		INSERT INTO languages(slug,name,time_limit_ms,memory_limit_kb) VALUES ('go','Go',1000,1024);
		INSERT INTO test_case_sets(problem_id,storage_key,checksum_sha256,size_bytes,case_count,is_current,uploaded_by_user_id)
		VALUES (1,'fixture',repeat('a',64),1,1,true,1);
		INSERT INTO contest_participants(contest_id,user_id,display_name,registered_at)
		VALUES (1,2,'A',now()-interval '3 hours'),(1,3,'B',now()-interval '3 hours'),(1,4,'C',now()-interval '3 hours');`)
}

func solveRunningProblem(t *testing.T, pool *pgxpool.Pool, userID int64) {
	t.Helper()
	var id int64
	err := pool.QueryRow(t.Context(), `WITH s AS (
		INSERT INTO submissions(user_id,problem_id,contest_id,language_id,source_code,submitted_at)
		VALUES ($1,1,1,1,'fixture',now()-interval '2 minutes') RETURNING id
	)
	INSERT INTO judge_attempts(submission_id,problem_id,test_case_set_id,time_limit_ms,memory_limit_kb)
	SELECT id,1,1,1000,1024 FROM s RETURNING id`, userID).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	repo := submission.NewSQLRepositoryWithTxRunner(db.New(pool), pool)
	ok, err := repo.CompleteJudgeAttemptResult(t.Context(), submission.CompleteJudgeAttemptResultInput{AttemptKey: strconv.FormatInt(id, 10), Result: singleCaseResult(judge.VerdictAccepted)})
	if err != nil || !ok {
		t.Fatalf("solve user %d: persisted=%v err=%v", userID, ok, err)
	}
}

func TestPostgresEarlyEndUsesLockedDatabaseTime(t *testing.T) {
	ctx := t.Context()
	pool := contestTestPool(t)
	seedRunningContest(t, pool)
	solveRunningProblem(t, pool, 2)
	apiNow := time.Now().Add(-30 * time.Minute)
	service := postgresContestService(pool, func() time.Time { return apiNow })
	var lastVerdict time.Time
	if err := pool.QueryRow(ctx, `SELECT finished_at FROM judge_attempts WHERE id=1`).Scan(&lastVerdict); err != nil {
		t.Fatal(err)
	}
	requestedEnd := apiNow.Add(-time.Second)
	ended, err := service.UpdateContest(ctx, contestAdmin(), 1, ContestUpdateInput{EndAt: &requestedEnd})
	if err != nil || ended.Status != StatusEnded || !ended.FreezeAt.Equal(ended.EndAt) || ended.EndAt.Before(lastVerdict) {
		t.Fatalf("early end=%v freeze=%v last verdict=%v err=%v", ended.EndAt, ended.FreezeAt, lastVerdict, err)
	}
	if result, err := service.GenerateDueScoreSnapshots(ctx, 10); err != nil || result.Frozen != 1 || result.Final != 1 {
		t.Fatalf("publication after early end = %+v err=%v", result, err)
	}
	for _, view := range []ScoreboardView{ScoreboardViewLive, ScoreboardViewFinal, ScoreboardViewFrozen} {
		board, err := service.Scoreboard(ctx, contestAdmin(), 1, ScoreboardQuery{PageSize: 1, View: view})
		if err != nil || len(board.Rows) != 1 || board.Rows[0].SolvedCount != 1 || board.Rows[0].Cells[0].Status != CellAccepted || board.Rows[0].PenaltyMinutes != board.Rows[0].Cells[0].PenaltyMinutes {
			t.Fatalf("%s excluded the last valid solve: %+v err=%v", view, board, err)
		}
	}
}

func TestPostgresLiveCursorRevalidatesPositionAndTie(t *testing.T) {
	for _, tt := range []struct {
		name     string
		pageSize int32
		solver   int64
	}{
		{"B overtakes anchor A", 1, 3},
		{"A leaves B's tie without moving anchor B", 2, 2},
		{"anchor A changes score", 1, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			pool := contestTestPool(t)
			seedRunningContest(t, pool)
			service := postgresContestService(pool, nil)
			viewer := auth.Actor{UserID: 4}
			first, err := service.Scoreboard(ctx, viewer, 1, ScoreboardQuery{PageSize: tt.pageSize})
			if err != nil || first.NextCursor == nil || first.Rows[tt.pageSize-1].Rank != 1 {
				t.Fatalf("first live page=%+v err=%v", first, err)
			}
			resume := ScoreboardQuery{PageSize: 1, Cursor: *first.NextCursor}
			before, err := service.Scoreboard(ctx, viewer, 1, resume)
			if err != nil || len(before.Rows) != 1 || before.Rows[0].Rank != 1 {
				t.Fatalf("unchanged continuation=%+v err=%v", before, err)
			}
			solveRunningProblem(t, pool, tt.solver)
			if _, err := service.Scoreboard(ctx, viewer, 1, resume); codeOf(err) != "invalid_cursor" {
				t.Fatalf("stale cursor accepted: %v", err)
			}
			fresh, err := service.Scoreboard(ctx, viewer, 1, ScoreboardQuery{PageSize: 1})
			if err != nil || fresh.NextCursor == nil || fresh.Rows[0].UserID != tt.solver || fresh.Rows[0].Rank != 1 {
				t.Fatalf("fresh page=%+v err=%v", fresh, err)
			}
			second, err := service.Scoreboard(ctx, viewer, 1, ScoreboardQuery{PageSize: 2, Cursor: *fresh.NextCursor})
			if err != nil || len(second.Rows) != 2 || second.Rows[0].Rank != 2 || second.Rows[1].Rank != 2 {
				t.Fatalf("restarted ranks=%+v err=%v", second, err)
			}
		})
	}
}
