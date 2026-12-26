package submission

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/judge"
	"SOJ/internal/postgres/db"
)

func (f *outcomeFixture) contest(t *testing.T) int64 {
	t.Helper()
	id := f.id(t, `INSERT INTO contests(owner_user_id,title,visibility,status,start_at,freeze_at,end_at)
		VALUES($1,'Final',1,1,now()-interval '1 hour',now()+interval '30 min',now()+interval '1 hour')
		RETURNING id`, f.ownerID)
	f.exec(t, `INSERT INTO contest_problems(contest_id,problem_id,label,display_order) VALUES($1,$2,'A',1)`, id, f.problemID)
	f.exec(t, `INSERT INTO contest_participants(contest_id,user_id,display_name) VALUES($1,$2,'Player')`, id, f.userID)
	return id
}

func (f *outcomeFixture) score(t *testing.T, contestID, solved, penalty int64) {
	t.Helper()
	var actualSolved, actualPenalty int64
	if err := f.pool.QueryRow(t.Context(), `SELECT solved_count,penalty_minutes FROM contest_participants
		WHERE contest_id=$1 AND user_id=$2`, contestID, f.userID).Scan(&actualSolved, &actualPenalty); err != nil {
		t.Fatal(err)
	}
	if actualSolved != solved || actualPenalty != penalty {
		t.Fatalf("live score=(%d,%d), want (%d,%d)", actualSolved, actualPenalty, solved, penalty)
	}
}

func TestContestScoreUsesSubmissionOrderAndEffectiveVerdicts(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	contestID := f.contest(t)
	practice := f.submit(t, nil)
	f.finish(t, practice.LatestAttemptID, acceptedFixtureResult(), true)
	first, second, third := f.submit(t, &contestID), f.submit(t, &contestID), f.submit(t, &contestID)
	// The first two timestamps tie. Submission ID decides which one was first.
	f.exec(t, `UPDATE submissions s SET submitted_at=c.start_at+interval '10 min 59 sec'
		FROM contests c WHERE s.contest_id=c.id AND s.id IN ($1,$2)`, first.ID, second.ID)
	f.exec(t, `UPDATE submissions s SET submitted_at=c.start_at+interval '31 min'
		FROM contests c WHERE s.contest_id=c.id AND s.id=$1`, third.ID)
	f.finish(t, third.LatestAttemptID, acceptedFixtureResult(), true)
	f.score(t, contestID, 1, 31)
	firstResult := judge.Result{Verdict: judge.VerdictWrongAnswer}
	secondResult := acceptedFixtureResult()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for id, result := range map[int64]judge.Result{first.LatestAttemptID: firstResult, second.LatestAttemptID: secondResult} {
		wg.Go(func() {
			<-start
			ok, err := f.repo.CompleteJudgeAttemptResult(ctx, CompleteJudgeAttemptResultInput{AttemptKey: strconv.FormatInt(id, 10), Result: result})
			if err != nil || !ok {
				t.Errorf("complete %d = %v, %v", id, ok, err)
			}
		})
	}
	close(start)
	wg.Wait()
	f.score(t, contestID, 1, 30) // 10 minutes + one failure, despite reverse completion

	if _, err := f.repo.CreateRejudgeBatchWithItems(ctx, f.rejudgeInput(&contestID)); err == nil {
		t.Fatal("running contest accepted rejudge")
	}
	f.exec(t, `UPDATE contests SET end_at=now()-interval '1 sec',freeze_at=now()-interval '1 sec',
		standings_finalized_at=now(), frozen_standings_published_at=now() WHERE id=$1`, contestID)
	f.exec(t, `INSERT INTO contest_frozen_standings(contest_id,user_id,rank,display_order,solved_count,penalty_minutes,problem_results)
		VALUES($1,$2,1,1,1,30,'[]')`, contestID, f.userID)
	_, items := f.rejudge(t, &contestID, 3)
	if items[0].SubmissionID != first.ID || items[1].SubmissionID != second.ID || items[2].SubmissionID != third.ID {
		t.Fatal("wrong scope or order")
	}
	if f.id(t, `SELECT count(*) FROM contests WHERE id=$1 AND standings_finalized_at IS NULL AND frozen_standings_published_at IS NOT NULL`, contestID) != 1 {
		t.Fatal("contest rejudge did not invalidate final standings independently of frozen standings")
	}
	f.score(t, contestID, 1, 30)
	f.finish(t, items[1].AttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer}, true)
	f.score(t, contestID, 1, 71)
	f.finish(t, items[2].AttemptID, judge.Result{Verdict: judge.VerdictSystemError}, true)
	f.score(t, contestID, 1, 71)
	f.finish(t, items[0].AttemptID, acceptedFixtureResult(), true)
	f.score(t, contestID, 1, 10)
	if f.id(t, "SELECT penalty_minutes FROM contest_frozen_standings WHERE contest_id=$1", contestID) != 30 {
		t.Fatal("frozen standings changed")
	}
	_, items = f.rejudge(t, nil, 1)
	if items[0].SubmissionID != practice.ID {
		t.Fatal("practice rejudge included a contest submission")
	}
}

func TestContestAdmissionAndScopedSourceAccess(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	id := f.contest(t)
	otherContest := f.contest(t)
	input := f.input(&id)
	create := func(userID int64) error {
		_, err := f.repo.CreateSubmissionWithAttempt(ctx, userID, input)
		return err
	}
	assertSubmissionError(t, create(f.otherID), "contest.registration_required")
	f.exec(t, `INSERT INTO role_assignments(user_id,role_id,contest_id)
		SELECT $1,id,$2 FROM roles WHERE code='contest_judge'`, f.otherID, id)
	staff, err := f.repo.CreateSubmissionWithAttempt(ctx, f.otherID, input)
	if err != nil {
		t.Fatal(err)
	}
	f.finish(t, staff.LatestAttemptID, acceptedFixtureResult(), true)
	if f.id(t, `SELECT count(*) FROM contest_participants WHERE contest_id=$1`, id) != 1 {
		t.Fatal("staff was added to rankings")
	}
	f.score(t, id, 0, 0)
	s := f.submit(t, &id)
	if _, err := f.repo.GetAuthorizedSubmissionSource(ctx, f.otherID, s.ID); err != nil {
		t.Fatal(err)
	}
	other := f.submit(t, &otherContest)
	_, err = f.repo.GetAuthorizedSubmissionSource(ctx, f.otherID, other.ID)
	assertSubmissionError(t, err, "submission.source_not_allowed")
	f.exec(t, "DELETE FROM role_assignments WHERE user_id=$1", f.otherID)
	_, err = f.repo.GetAuthorizedSubmissionSource(ctx, f.otherID, s.ID)
	assertSubmissionError(t, err, "submission.source_not_allowed")

	f.exec(t, `UPDATE contests SET freeze_at=now()-interval '1 min' WHERE id=$1`, id)
	f.finish(t, s.LatestAttemptID, acceptedFixtureResult(), true)
	reader := NewSubmissionReader(f.repo, submissionPolicyStub{visibility: SubmissionResultVisibility{Visibility: StatusFrozen}})
	for _, filter := range []string{StatusAccepted, StatusFrozen} {
		want := 0
		if filter == StatusFrozen {
			want = 1
		}
		in := ListSubmissionsInput{ContestID: &id, Status: &filter, Limit: 1}
		actor := auth.Actor{UserID: f.userID}
		views, total, err := reader.ListSubmissions(ctx, actor, in)
		if err != nil || total != int64(want) || len(views) != want {
			t.Fatalf("filter=%s total=%d err=%v", filter, total, err)
		}
		page, err := reader.ListSubmissionsByCursor(ctx, actor, in)
		if err != nil || len(page.Items) != want {
			t.Fatalf("cursor filter=%s len=%d err=%v", filter, len(page.Items), err)
		}
		if want != 0 && (views[0].Submission.Status != StatusFrozen || views[0].Result != nil || views[0].Submission.JudgedAt != nil) {
			t.Fatal("frozen verdict or result leaked")
		}
	}
	f.exec(t, `UPDATE contests SET end_at=now() WHERE id=$1`, id)
	assertSubmissionError(t, create(f.userID), "contest.ended")
	f.exec(t, `UPDATE contests SET deleted_at=now() WHERE id=$1`, id)
	assertSubmissionError(t, create(f.userID), "contest.not_found")
	_, err = f.repo.CreateRejudgeBatchWithItems(ctx, f.rejudgeInput(&id))
	assertSubmissionError(t, err, "contest.not_found")
}

func TestScoreUpdateFailureRollsBackResultAndCases(t *testing.T) {
	f := newOutcomeFixture(t)
	id := f.contest(t)
	s := f.submit(t, &id)
	f.exec(t, `CREATE FUNCTION reject_score() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'score write failed'; END $$;
		CREATE TRIGGER reject_score BEFORE UPDATE ON contest_participants FOR EACH ROW EXECUTE FUNCTION reject_score()`)
	result := acceptedFixtureResult()
	ok, err := f.repo.CompleteJudgeAttemptResult(t.Context(), CompleteJudgeAttemptResultInput{
		AttemptKey: strconv.FormatInt(s.LatestAttemptID, 10), Result: result,
	})
	if err == nil || ok || f.id(t, "SELECT count(*) FROM test_case_results") != 0 ||
		f.id(t, "SELECT status FROM judge_attempts WHERE id=$1", s.LatestAttemptID) != 0 {
		t.Fatal("score failure did not roll back the result")
	}
	f.exec(t, `DROP TRIGGER reject_score ON contest_participants`)
	f.finish(t, s.LatestAttemptID, result, true)
	f.score(t, id, 1, 60)
}

func TestSubmissionWindowBoundaries(t *testing.T) {
	start := time.Unix(100, 0)
	end := start.Add(time.Minute)
	contest := db.LockSubmissionContestRow{Status: publishedContest, StartAt: timestamptz(start), EndAt: timestamptz(end)}
	for _, when := range []time.Time{start, start.Add(time.Nanosecond), end.Add(-time.Nanosecond)} {
		if err := validateSubmissionWindow(contest, when); err != nil {
			t.Error(err)
		}
	}
	assertSubmissionError(t, validateSubmissionWindow(contest, start.Add(-time.Nanosecond)), "contest.not_started")
	assertSubmissionError(t, validateSubmissionWindow(contest, end), "contest.ended")
}
