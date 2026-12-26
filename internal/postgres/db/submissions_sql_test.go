package db

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestDispatchRetriesKeepIdentityAndRejectStaleWrites(t *testing.T) {
	tx, q, f := queryFixture(t)
	ctx := t.Context()
	// Place the fixture at the front without claiming work from other tests.
	if _, err := tx.Exec(ctx, `UPDATE judge_attempts SET retry_at='1970-01-01' WHERE submission_id=$1 AND status=0`, f.queuedSubmissionID); err != nil {
		t.Fatal(err)
	}
	claim := func() ClaimPendingJudgeAttemptsRow {
		t.Helper()
		attempts, err := q.ClaimPendingJudgeAttempts(ctx, 1)
		if err != nil || len(attempts) != 1 || attempts[0].SubmissionID != f.queuedSubmissionID || attempts[0].SourceCode != "private source" || attempts[0].TestCaseSetID != f.testcaseSetID {
			t.Fatalf("invalid claim: %d rows, err=%v", len(attempts), err)
		}
		return attempts[0]
	}
	first := claim()
	retry := RetryJudgeAttemptDispatchParams{MaxRetries: 3, RetryAt: pgtype.Timestamptz{Time: time.Unix(0, 0), Valid: true}, ID: first.ID, RetryCount: first.RetryCount}
	if n, err := q.RetryJudgeAttemptDispatch(ctx, retry); err != nil || n != 1 {
		t.Fatalf("retry count=%d err=%v", n, err)
	}
	again := claim()
	if again.ID != first.ID || again.RetryCount != first.RetryCount+1 {
		t.Fatal("retry changed logical attempt or did not advance counter")
	}
	ack := MarkJudgeAttemptDispatchedParams{ID: first.ID, RetryCount: first.RetryCount}
	if n, err := q.MarkJudgeAttemptDispatched(ctx, ack); err != nil || n != 0 {
		t.Fatalf("late ack count=%d err=%v", n, err)
	}
	ack.RetryCount = again.RetryCount
	if n, err := q.MarkJudgeAttemptDispatched(ctx, ack); err != nil || n != 1 {
		t.Fatalf("ack count=%d err=%v", n, err)
	}
	if err := q.InsertJudgeCaseResults(ctx, InsertJudgeCaseResultsParams{
		AttemptID: first.ID, Indices: []int32{1}, Verdicts: []int16{2}, TimesMs: []int32{0}, MemoriesKb: []int32{0},
	}); err != nil {
		t.Fatal(err)
	}
	if err := q.FinishJudgeAttempt(ctx, FinishJudgeAttemptParams{Status: 3, Verdict: pgtype.Int2{Int16: 2, Valid: true}, ID: first.ID}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.MarkJudgeAttemptDispatched(ctx, ack); err != nil || n != 0 {
		t.Fatalf("terminal ack count=%d err=%v", n, err)
	}
	rows, err := q.ListJudgeCaseResultsByAttemptID(ctx, first.ID)
	if err != nil || len(rows) != 1 || rows[0].TimeMs != 0 || rows[0].MemoryKb.Valid {
		t.Fatalf("case resources=%v err=%v", rows, err)
	}
	out, err := q.ListSubmissionOutcomesByAttemptIDs(ctx, []int64{first.ID})
	if err != nil || len(out) != 1 || out[0].FirstFailedCaseIndex != 1 || out[0].MaxTimeMs != 0 {
		t.Fatalf("outcome=%v err=%v", out, err)
	}
	item, err := q.GetSubmissionByID(ctx, f.queuedSubmissionID)
	if err != nil || item.EffectiveAttemptID.Int64 != first.ID || item.OutcomeStatus != "wrong_answer" {
		t.Fatalf("effective outcome=%v err=%v", item, err)
	}
}
