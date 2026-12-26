package submission

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/judge"
	"SOJ/internal/postgres/db"
)

func TestInitialAttemptFailureRollsBackSourceAndSubmission(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	in := f.input(nil)
	f.exec(t, "UPDATE test_case_sets SET is_current=false WHERE id=$1", f.setID)
	_, err := f.repo.CreateSubmissionWithAttempt(ctx, f.userID, in)
	assertSubmissionError(t, err, "problem.not_ready")
	if f.id(t, "SELECT count(*) FROM submissions") != 0 || f.id(t, "SELECT count(*) FROM judge_attempts") != 0 {
		t.Fatal("orphaned source or judge attempt")
	}
	f.exec(t, "UPDATE test_case_sets SET is_current=true WHERE id=$1", f.setID)
	for _, visibility := range []int{0, 2} {
		f.exec(t, "UPDATE problems SET visibility=$1 WHERE id=$2", visibility, f.problemID)
		_, err = f.repo.CreateSubmissionWithAttempt(ctx, f.userID, in)
		assertSubmissionError(t, err, "problem.not_found")
	}
	contestID := f.contest(t)
	f.submit(t, &contestID)
	f.exec(t, "UPDATE problems SET deleted_at=now() WHERE id=$1", f.problemID)
	_, err = f.repo.CreateSubmissionWithAttempt(ctx, f.userID, f.input(&contestID))
	assertSubmissionError(t, err, "problem.not_ready")
	if f.id(t, "SELECT count(*) FROM submissions") != 1 || f.id(t, "SELECT count(*) FROM judge_attempts") != 1 {
		t.Fatal("invalid admissions changed submission count")
	}
}

func TestContestAdmissionRechecksVisibilityAfterLinking(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	id := f.contest(t)
	in := f.input(&id)
	f.submit(t, &id) // public when linked
	f.exec(t, "UPDATE problems SET visibility=0 WHERE id=$1", f.problemID)
	for _, userID := range []int64{f.userID, f.ownerID} {
		_, err := f.repo.CreateSubmissionWithAttempt(ctx, userID, in)
		assertSubmissionError(t, err, "contest.problem_not_found")
	}
	if f.id(t, "SELECT count(*) FROM submissions") != 1 || f.id(t, "SELECT count(*) FROM judge_attempts") != 1 {
		t.Fatal("private contest problem admitted a submission or attempt")
	}
	// The same association is usable when restored to contest-only visibility.
	f.exec(t, "UPDATE problems SET visibility=2 WHERE id=$1", f.problemID)
	f.submit(t, &id)
	f.exec(t, "UPDATE problems SET status=0 WHERE id=$1", f.problemID)
	_, err := f.repo.CreateSubmissionWithAttempt(ctx, f.userID, in)
	assertSubmissionError(t, err, "problem.not_ready")
}

func TestSourceReadRechecksActiveAccountAndExactGrant(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	s := f.submit(t, nil)
	reader := NewSubmissionReader(f.repo, nil)
	operator := auth.Actor{UserID: f.ownerID, Permissions: []auth.Permission{authz.PermissionJudgeInspect}}
	if _, err := reader.GetSubmissionSource(ctx, operator, s.ID); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "DELETE FROM role_assignments WHERE user_id=$1", f.ownerID)
	// The in-memory actor still carries its old permission.
	_, err := reader.GetSubmissionSource(ctx, operator, s.ID)
	assertSubmissionError(t, err, "submission.source_not_allowed")
	_, err = f.repo.CreateRejudgeBatchWithItems(ctx, f.rejudgeInput(nil))
	assertSubmissionError(t, err, "rejudge.not_allowed")
	for _, change := range []string{"status=0", "status=1,deleted_at=now()"} {
		f.exec(t, "UPDATE users SET "+change+" WHERE id=$1", f.userID)
		_, err = f.repo.GetAuthorizedSubmissionSource(ctx, f.userID, s.ID)
		assertSubmissionError(t, err, "submission.source_not_allowed")
		_, err = f.repo.CreateSubmissionWithAttempt(ctx, f.userID, f.input(nil))
		assertSubmissionError(t, err, "submission.account_inactive")
	}
}

func TestSubmissionSeekUsesTimestampThenIDAndFiltersLatestState(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	actor := auth.Actor{UserID: f.userID}
	first, second, third := f.submit(t, nil), f.submit(t, nil), f.submit(t, nil)
	if _, err := f.repo.CreateSubmissionWithAttempt(ctx, f.otherID, f.input(nil)); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "UPDATE submissions SET submitted_at=$1", first.SubmittedAt)
	f.finish(t, first.LatestAttemptID, acceptedFixtureResult(), true)
	f.finish(t, second.LatestAttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer}, true)
	reader := NewSubmissionReader(f.repo, nil)
	page, err := reader.ListOwnSubmissionsByCursor(ctx, actor, ListOwnSubmissionsCursorInput{Limit: 2})
	if err != nil || len(page.Items) != 2 || page.Items[0].Submission.ID != third.ID || page.Items[1].Submission.ID != second.ID || page.NextCursor == nil {
		t.Fatalf("first seek page=%+v, %v", page, err)
	}
	token, err := encodeSubmissionCursor(*page.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := decodeSubmissionCursor(token)
	if err != nil {
		t.Fatal(err)
	}
	next, err := reader.ListSubmissionsByCursor(ctx, actor, ListSubmissionsInput{Cursor: &cursor, Limit: 2, ProblemID: &f.problemID})
	if err != nil || len(next.Items) != 1 || next.Items[0].Submission.ID != first.ID || next.NextCursor != nil {
		t.Fatalf("second seek page=%+v, %v", next, err)
	}
	f.rejudge(t, nil, 2)
	input := ListSubmissionsInput{UserID: &f.otherID, Status: new(StatusQueued), Limit: 10}
	queued, total, err := reader.ListSubmissions(ctx, actor, input)
	if err != nil || total != 3 || len(queued) != 3 || queued[0].Result != nil || queued[1].Result.Status != StatusWrongAnswer || queued[2].Result.Status != StatusAccepted {
		t.Fatalf("queued submission page=%v total=%d, err=%v", queued, total, err)
	}
	input.Status = new(StatusAccepted)
	filtered, err := reader.ListSubmissionsByCursor(ctx, actor, input)
	if err != nil || len(filtered.Items) != 0 {
		t.Fatal("status filter matched stale effective verdict")
	}
}

func TestCancelContestRejudgeDoesNotBlockResultScoreLock(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	contestID := f.contest(t)
	s := f.submit(t, &contestID)
	f.finish(t, s.LatestAttemptID, acceptedFixtureResult(), true)
	f.exec(t, "UPDATE contests SET freeze_at=now(),end_at=now() WHERE id=$1", contestID)
	batch, items := f.rejudge(t, &contestID, 1)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// A separate result transaction shares the contest lock. Canceling only
	// needs the batch and the still-queued attempt, not an exclusive contest lock.
	if _, err = db.New(tx).LockSubmissionParticipant(ctx, db.LockSubmissionParticipantParams{ContestID: contestID, UserID: f.userID}); err != nil {
		t.Fatal(err)
	}
	canceled, err := f.repo.CancelRejudgeBatch(ctx, batch.ID, f.ownerID, "stop")
	if err != nil || canceled.CanceledCount != 1 {
		t.Fatalf("cancel=%+v, err=%v", canceled, err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	f.finish(t, items[0].AttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer}, false)
	f.score(t, contestID, 1, 60)
}

func TestInvalidCasesDoNotConsumeAttempt(t *testing.T) {
	f := newOutcomeFixture(t)
	s := f.submit(t, nil)
	bad := judge.Result{Verdict: judge.VerdictAccepted, Cases: []judge.CaseResult{{Index: 4, Verdict: judge.VerdictAccepted}}}
	ok, err := f.repo.CompleteJudgeAttemptResult(t.Context(), CompleteJudgeAttemptResultInput{
		AttemptKey: strconv.FormatInt(s.LatestAttemptID, 10), Result: bad,
	})
	if ok || err == nil {
		t.Fatal("out-of-range case accepted")
	}
	if _, err = f.repo.CreateRejudgeBatchWithItems(t.Context(), f.rejudgeInput(nil)); !errors.Is(err, ErrNoRejudgeSubmissions) {
		t.Fatalf("invalid result terminated the attempt: %v", err)
	}
	f.finish(t, s.LatestAttemptID, acceptedFixtureResult(), true)
}
