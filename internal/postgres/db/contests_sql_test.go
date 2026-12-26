package db

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestFrozenAndCurrentContestResults(t *testing.T) {
	tx, q, f := queryFixture(t)
	ctx := t.Context()
	if _, err := tx.Exec(ctx, `INSERT INTO contest_problems(contest_id,problem_id,label,display_order) VALUES($1,$2,'A',1)`, f.privateContestID, f.publicProblemID); err != nil {
		t.Fatal(err)
	}
	var start, freeze pgtype.Timestamptz
	if err := tx.QueryRow(ctx, "SELECT start_at,freeze_at FROM contests WHERE id=$1", f.privateContestID).Scan(&start, &freeze); err != nil {
		t.Fatal(err)
	}
	// The first verdict was wrong. A later rejudge changes it to accepted.
	id := insertID(t, tx, `INSERT INTO submissions(user_id,problem_id,language_id,contest_id,source_code,submitted_at)
        VALUES($1,$2,$3,$4,'sample',now())`, f.userOneID, f.publicProblemID, f.languageID, f.privateContestID)
	insertID(t, tx, `INSERT INTO judge_attempts(submission_id,problem_id,test_case_set_id,time_limit_ms,memory_limit_kb,status,verdict,finished_at)
        VALUES($1,$2,$3,1000,1024,3,2,now())`, id, f.publicProblemID, f.testcaseSetID)
	batch := insertID(t, tx, `INSERT INTO rejudge_batches(contest_id,requested_by_user_id,request_reason) VALUES ($1,$2,'test')`, f.privateContestID, f.userTwoID)
	insertID(t, tx, `INSERT INTO judge_attempts(submission_id,problem_id,test_case_set_id,time_limit_ms,memory_limit_kb,status,verdict,finished_at,rejudge_batch_id)
        VALUES($1,$2,$3,1000,1024,3,1,now()+interval '3 hours',$4)`, id, f.publicProblemID, f.testcaseSetID, batch)
	params := ListContestEffectiveSubmissionsParams{ContestID: f.privateContestID, UserIds: []int64{f.userOneID}, SubmittedBefore: freeze, AsOf: freeze}
	frozen, err := q.ListContestEffectiveSubmissions(ctx, params)
	if err != nil || len(frozen) != 1 || frozen[0].Verdict.Int16 != 2 {
		t.Fatalf("frozen outcomes=%v err=%v", frozen, err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO contest_frozen_standings(contest_id,user_id,rank,display_order,solved_count,penalty_minutes,problem_results)
        VALUES($1,$2,1,1,0,0,'[{"wrong_attempts":1}]')`, f.privateContestID, f.userOneID); err != nil {
		t.Fatal(err)
	}
	params.AsOf.Time = freeze.Time.Add(3 * time.Hour)
	current, err := q.ListContestEffectiveSubmissions(ctx, params)
	if err != nil || len(current) != 1 || current[0].Verdict.Int16 != 1 {
		t.Fatalf("live outcomes=%v err=%v", current, err)
	}
	if err := q.RecomputeSubmissionScore(ctx, RecomputeSubmissionScoreParams{ContestID: f.privateContestID, UserID: f.userOneID, StartAt: start}); err != nil {
		t.Fatal(err)
	}
	live, err := q.ListScoreboardParticipants(ctx, ListScoreboardParticipantsParams{ContestID: f.privateContestID, Limit: 1})
	if err != nil || len(live) != 1 || live[0].SolvedCount != 1 || live[0].PenaltyMinutes != 60 {
		t.Fatalf("live score=%v err=%v", live, err)
	}
	rows, err := q.ListFrozenStandings(ctx, ListFrozenStandingsParams{ContestID: f.privateContestID, Limit: 1})
	if err != nil || len(rows) != 1 || rows[0].SolvedCount != 0 || rows[0].DisplayName != f.token {
		t.Fatalf("frozen score=%v err=%v", rows, err)
	}
}
