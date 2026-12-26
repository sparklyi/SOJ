package submission

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/judge"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Dispatch, stale recovery and catalog sync scan whole tables. Each test owns
// an isolated schema (including the sequences) and real independent sessions.
type outcomeFixture struct {
	pool                                                   *pgxpool.Pool
	repo                                                   *SQLRepository
	userID, ownerID, otherID, problemID, languageID, setID int64
}

// Each original fixture package contains three cases.
func acceptedFixtureResult() judge.Result {
	return judge.Result{Verdict: judge.VerdictAccepted, Cases: []judge.CaseResult{
		{Index: 1, Verdict: judge.VerdictAccepted},
		{Index: 2, Verdict: judge.VerdictAccepted},
		{Index: 3, Verdict: judge.VerdictAccepted},
	}}
}

func newOutcomeFixture(t *testing.T) *outcomeFixture {
	t.Helper()
	dsn := os.Getenv("SOJ_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("SOJ_TEST_DATABASE_DSN is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid integration database configuration")
	}
	schema := pgx.Identifier{"submission_" + strings.ToLower(rand.Text())}.Sanitize()
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal("cannot open integration database pool")
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal("cannot create isolated integration schema")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	initial, err := os.ReadFile("../migrations/000001_initial.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	f := &outcomeFixture{pool: pool, repo: NewSQLRepositoryWithTxRunner(db.New(pool), pool)}
	f.exec(t, string(initial))
	user := func(name string) int64 {
		return f.id(t, `INSERT INTO users(email, password_hash, username) VALUES($1,'unused',$2) RETURNING id`, name+"@example.test", name)
	}
	f.userID, f.ownerID, f.otherID = user("participant"), user("organizer"), user("other")
	f.exec(t, `INSERT INTO role_assignments(user_id,role_id) SELECT $1,id FROM roles WHERE code='operator'`, f.ownerID)
	f.problemID = f.id(t, `INSERT INTO problems(owner_user_id,title,content,status,visibility,time_limit_ms,memory_limit_kb)
		VALUES ($1,'Sum','Add two integers',3,1,750,32768) RETURNING id`, f.ownerID)
	f.setID = f.id(t, `INSERT INTO test_case_sets(problem_id,storage_key,checksum_sha256,size_bytes,case_count,is_current,uploaded_by_user_id)
		VALUES($1,'first.zip',repeat('a',64),1,3,true,$2) RETURNING id`, f.problemID, f.ownerID)
	f.languageID = f.id(t, `INSERT INTO languages(slug,name,time_limit_ms,memory_limit_kb) VALUES('go','Go',1500,65536) RETURNING id`)
	return f
}

func (f *outcomeFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *outcomeFixture) id(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := f.pool.QueryRow(t.Context(), query, args...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *outcomeFixture) input(contestID *int64) CreateSubmissionInput {
	return CreateSubmissionInput{ProblemID: f.problemID, ContestID: contestID, LanguageID: f.languageID, Source: []byte("package main // private source")}
}

func (f *outcomeFixture) submit(t *testing.T, contestID *int64) SubmissionRecord {
	t.Helper()
	creator := NewSubmissionCreator(SubmissionCreatorOptions{Store: f.repo})
	out, err := creator.CreateSubmission(t.Context(), auth.Actor{UserID: f.userID}, f.input(contestID))
	if err != nil {
		t.Fatal(err)
	}
	if out.Submission.ID <= 0 || out.Submission.LatestAttemptID <= 0 || out.Submission.Status != StatusQueued {
		t.Fatal("missing submission or first attempt")
	}
	return out.Submission
}

func (f *outcomeFixture) finish(t *testing.T, id int64, result judge.Result, want bool) {
	t.Helper()
	ok, err := f.repo.CompleteJudgeAttemptResult(t.Context(), CompleteJudgeAttemptResultInput{
		AttemptKey: strconv.FormatInt(id, 10), TraceID: "trace-42", Result: result,
	})
	if err != nil || ok != want {
		t.Fatalf("complete attempt %d = %v,%v; want persisted=%v", id, ok, err, want)
	}
}

func (f *outcomeFixture) rejudgeInput(contestID *int64) CreateRejudgeBatchRecordInput {
	input := CreateRejudgeBatchRecordInput{ContestID: contestID, RequestedByUserID: f.ownerID, Reason: "修正数据", RequestedAt: time.Now().UTC()}
	if contestID == nil {
		input.ProblemID = &f.problemID
	}
	return input
}

func (f *outcomeFixture) rejudge(t *testing.T, contestID *int64, want int) (RejudgeBatchRecord, []RejudgeBatchItemRecord) {
	t.Helper()
	b, err := f.repo.CreateRejudgeBatchWithItems(t.Context(), f.rejudgeInput(contestID))
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != RejudgeBatchStatusQueued || b.FinishedAt != nil || b.TotalCount != int32(want) {
		t.Fatalf("created batch=%+v", b)
	}
	items, err := f.repo.ListRejudgeBatchItems(t.Context(), b.ID)
	if err != nil || len(items) != want {
		t.Fatalf("items=%v, err=%v", items, err)
	}
	return b, items
}

func TestEffectiveSubmissionOutcomeAcrossRejudge(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	s := f.submit(t, nil)
	reader := NewSubmissionReader(f.repo, nil)
	read := func(actor auth.Actor) SubmissionView {
		t.Helper()
		v, err := reader.GetSubmission(ctx, actor, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	owner := auth.Actor{UserID: f.userID}
	inspector := auth.Actor{UserID: f.ownerID, Permissions: []auth.Permission{authz.PermissionJudgeInspect}}
	f.finish(t, s.LatestAttemptID, judge.Result{
		Verdict: judge.VerdictWrongAnswer, JudgedAt: time.Unix(1, 0), TimeMS: 999, MemoryKB: 999, Stderr: "private stderr",
		Manifest: judge.Manifest{LanguageRuntime: "go@1.26"},
		Cases: []judge.CaseResult{
			{Index: 3, Verdict: judge.VerdictWrongAnswer, TimeMS: 5, MemoryKB: 100, CheckerMessage: "private input", OutputDiffSummary: "private output"},
			{Index: 1, Verdict: judge.VerdictAccepted, TimeMS: 0},
			{Index: 2, Verdict: judge.VerdictWrongAnswer, TimeMS: 12, MemoryKB: 20},
		},
	}, true)
	f.finish(t, s.LatestAttemptID, acceptedFixtureResult(), false)
	v := read(owner)
	if v.Submission.Status != StatusWrongAnswer || v.Submission.JudgedAt == nil || v.Submission.JudgedAt.Before(s.SubmittedAt) ||
		v.Result == nil || *v.Result.TimeMS != 12 || *v.Result.MemoryKB != 100 || *v.Result.FirstFailedCaseIndex != 2 || len(v.Cases) != 3 ||
		v.Cases[0].CaseIndex != 1 || v.Cases[0].TimeMS != 0 || v.Cases[0].MemoryKB != nil || v.AdminDiagnostics != nil {
		t.Fatalf("wrong effective result=%+v cases=%+v", v.Result, v.Cases)
	}
	raw, err := json.Marshal(submissionResponse(v))
	if err != nil || strings.Contains(string(raw), "private") || !strings.Contains(string(raw), `"time_ms":0`) {
		t.Fatal("unsafe or incomplete public result")
	}
	admin := read(inspector).AdminDiagnostics
	if admin == nil || *admin.TraceID != "trace-42" || *admin.LanguageRuntime != "go@1.26" {
		t.Fatal("missing admin diagnostics")
	}

	// Replacing the package affects only fresh attempts.
	f.exec(t, `UPDATE test_case_sets SET is_current=false WHERE id=$1`, f.setID)
	newSet := f.id(t, `INSERT INTO test_case_sets(problem_id,storage_key,checksum_sha256,size_bytes,case_count,is_current,uploaded_by_user_id)
		VALUES($1,'second.zip',repeat('b',64),1,2,true,$2) RETURNING id`, f.problemID, f.ownerID)
	f.exec(t, `UPDATE problems SET time_limit_ms=900 WHERE id=$1`, f.problemID)
	batch, items := f.rejudge(t, nil, 1)
	newID := items[0].AttemptID
	if newID == s.LatestAttemptID || items[0].SubmissionID != s.ID ||
		f.id(t, `SELECT test_case_set_id FROM judge_attempts WHERE id=$1 AND time_limit_ms=900`, newID) != newSet ||
		f.id(t, `SELECT test_case_set_id FROM judge_attempts WHERE id=$1 AND time_limit_ms=750`, s.LatestAttemptID) != f.setID {
		t.Fatal("incorrect rejudge snapshot")
	}
	if _, err := f.repo.CreateRejudgeBatchWithItems(ctx, f.rejudgeInput(nil)); !errors.Is(err, ErrNoRejudgeSubmissions) ||
		f.id(t, "SELECT count(*) FROM rejudge_batches") != 1 {
		t.Fatalf("overlapping or empty batch: %v", err)
	}
	v = read(inspector)
	if v.Submission.Status != StatusQueued || v.Result == nil || v.Result.AttemptID != s.LatestAttemptID || v.AdminDiagnostics.ID != newID || !v.Submission.SubmittedAt.Equal(s.SubmittedAt) {
		t.Fatal("queued rejudge lost previous outcome or changed original submission")
	}
	f.finish(t, newID, judge.Result{Verdict: judge.VerdictSystemError, ErrorMessage: "internal failure"}, true)
	v = read(owner)
	if v.Submission.Status != StatusSystemErr || v.Result.Status != StatusWrongAnswer || *submissionResponse(v).ErrorMessage != "judging failed" {
		t.Fatal("system failure exposed diagnostics or replaced effective result")
	}
	if b, err := f.repo.GetRejudgeBatch(ctx, batch.ID); err != nil || b.Status != "failed" || b.FailedCount != 1 || b.FinishedAt == nil {
		t.Fatalf("failed batch=%v, %v", b, err)
	}
	batch, items = f.rejudge(t, nil, 1)
	f.finish(t, items[0].AttemptID, judge.Result{Verdict: judge.VerdictCompileError, CompileOutput: "syntax error"}, true)
	v = read(owner)
	if v.Submission.Status != StatusCompileErr || v.Result.AttemptID != items[0].AttemptID || v.Result.TimeMS != nil ||
		v.Result.MemoryKB != nil || len(v.Cases) != 0 || *v.Result.CompileOutput != "syntax error" {
		t.Fatal("compile failure did not become effective with null resources")
	}
	if b, err := f.repo.GetRejudgeBatch(ctx, batch.ID); err != nil || b.Status != "completed" || b.CompletedCount != 1 || b.FinishedAt == nil {
		t.Fatalf("completed batch=%v, %v", b, err)
	}
}

func TestConcurrentDuplicateJudgeResultsCommitExactlyOnce(t *testing.T) {
	f := newOutcomeFixture(t)
	s := f.submit(t, nil)
	ctx := t.Context()
	key := strconv.FormatInt(s.LatestAttemptID, 10)
	start := make(chan struct{})
	var results [2]bool
	var errs [2]error
	var wg sync.WaitGroup
	wrong := judge.Result{Verdict: judge.VerdictWrongAnswer, Cases: []judge.CaseResult{{Index: 1, Verdict: judge.VerdictWrongAnswer}}}
	for i, result := range []judge.Result{acceptedFixtureResult(), wrong} {
		wg.Go(func() {
			<-start
			results[i], errs[i] = f.repo.CompleteJudgeAttemptResult(ctx, CompleteJudgeAttemptResultInput{
				AttemptKey: key, Result: result,
			})
		})
	}
	close(start)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || results[0] == results[1] {
		t.Fatalf("results=%v, errors=%v", results, errs)
	}
	want := int64(1)
	if results[0] {
		want = 3
	}
	if f.id(t, `SELECT count(*) FROM judge_attempts a JOIN test_case_results t ON t.judge_attempt_id=a.id
		WHERE a.id=$1 AND a.status=3 AND a.verdict=t.verdict`, s.LatestAttemptID) != want {
		t.Fatal("inconsistent case evidence")
	}
}

func TestPostgresDispatchClaimRetriesAndLateAcknowledgements(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	first, second, third := f.submit(t, nil), f.submit(t, nil), f.submit(t, nil)
	f.exec(t, `UPDATE judge_attempts SET retry_at=now()+interval '1 hour' WHERE id=$1`, third.LatestAttemptID)
	// A different worker holds the oldest record. Selection must skip it and
	// stop before the future retry, without holding any locks during publish.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err = tx.Exec(ctx, "SELECT id FROM judge_attempts WHERE id=$1 FOR UPDATE", first.LatestAttemptID); err != nil {
		t.Fatal(err)
	}
	claimCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	claimed, err := f.repo.ClaimPendingJudgeAttempts(claimCtx, 10)
	if err != nil || len(claimed) != 1 || claimed[0].ID != second.LatestAttemptID || claimed[0].RetryCount != 0 {
		t.Fatalf("claimed=%d err=%v", len(claimed), err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	secondID := second.LatestAttemptID
	if err := f.repo.MarkJudgeAttemptDispatched(ctx, secondID, 0, "initial"); err != nil {
		t.Fatal(err)
	}
	var firstDispatch time.Time
	if err = f.pool.QueryRow(ctx, "SELECT dispatched_at FROM judge_attempts WHERE id=$1 AND status=2", secondID).Scan(&firstDispatch); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "UPDATE judge_attempts SET updated_at=now()-interval '2 hours' WHERE id=$1", secondID)
	if n, err := NewReconciler(f.repo, nil).ResetStaleTasks(ctx, time.Hour); err != nil || n != 1 {
		t.Fatalf("reset=%d,%v", n, err)
	}
	claimed, err = f.repo.ClaimPendingJudgeAttempts(ctx, 10)
	if err != nil || len(claimed) != 2 || claimed[0].ID != first.LatestAttemptID || claimed[1].ID != secondID ||
		claimed[1].RetryCount != 1 || claimed[0].SourceCode != string(f.input(nil).Source) {
		t.Fatalf("reclaimed=%d,err=%v", len(claimed), err)
	}
	if err := f.repo.MarkJudgeAttemptDispatched(ctx, secondID, 0, "late"); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.RetryJudgeAttemptDispatch(ctx, secondID, 0, "late", time.Now(), dispatchFailure{reason: "late"}); err != nil {
		t.Fatal(err)
	}
	if f.id(t, "SELECT count(*) FROM judge_attempts WHERE id=$1 AND status=1 AND retry_count=1 AND retry_at IS NULL", secondID) != 1 {
		t.Fatal("late acknowledgement overwrote a newer lease")
	}
	if err := f.repo.MarkJudgeAttemptDispatched(ctx, secondID, 1, "retry"); err != nil {
		t.Fatal(err)
	}
	if f.id(t, "SELECT count(*) FROM judge_attempts WHERE id=$1 AND status=2 AND dispatched_at=$2", secondID, firstDispatch) != 1 {
		t.Fatal("first dispatch timestamp changed")
	}
	f.finish(t, first.LatestAttemptID, acceptedFixtureResult(), true)
	if err := f.repo.MarkJudgeAttemptDispatched(ctx, first.LatestAttemptID, 0, "late"); err != nil {
		t.Fatal(err)
	}
	if f.id(t, "SELECT count(*) FROM judge_attempts WHERE id=$1 AND status=3 AND verdict=1 AND trace_id='trace-42'", first.LatestAttemptID) != 1 {
		t.Fatal("late publish modified a terminal attempt")
	}
}

func TestPostgresRetryExhaustionCanBeRecoveredByRejudge(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	s := f.submit(t, nil)
	q := &dispatchQueue{failID: s.LatestAttemptID}
	d := NewTaskDispatcher(TaskDispatcherOptions{Store: f.repo, Queue: q, Backoff: func(int32) time.Duration { return -time.Second }})
	for i := 0; i <= maxDispatchRetries; i++ {
		if n, err := d.DispatchPending(ctx, 10); err != nil || n != 0 || len(q.events) != i+1 {
			t.Fatalf("retry %d: n=%d, err=%v", i, n, err)
		}
		if q.events[i].AttemptID != q.events[0].AttemptID || q.events[i].TestcaseSet != q.events[0].TestcaseSet {
			t.Fatal("retry identity or snapshot changed")
		}
	}
	// A timeout on the final XADD still needs a full result window.
	if f.id(t, `SELECT count(*) FROM judge_attempts WHERE id=$1 AND status=1 AND finished_at IS NULL
		AND retry_count=$2 AND retry_at IS NULL AND dispatched_at IS NULL AND error_message='judge request publish unconfirmed'`, s.LatestAttemptID, maxDispatchRetries) != 1 {
		t.Fatal("retry budget was not enforced or diagnostics include publisher payload")
	}
	f.exec(t, "UPDATE judge_attempts SET updated_at=now()-interval '2 hours' WHERE id=$1", s.LatestAttemptID)
	if n, err := f.repo.ResetStaleJudgeAttempts(ctx, time.Now().Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("reset=%d, %v", n, err)
	}
	if f.id(t, "SELECT count(*) FROM judge_attempts WHERE id=$1 AND status=4 AND finished_at IS NOT NULL AND verdict IS NULL", s.LatestAttemptID) != 1 {
		t.Fatal("exhausted retries not finalized after timeout")
	}
	f.finish(t, s.LatestAttemptID, acceptedFixtureResult(), false)
	b, items := f.rejudge(t, nil, 1)
	if n, err := d.DispatchPending(ctx, 1); err != nil || n != 1 {
		t.Fatalf("rejudge dispatch=%d, %v", n, err)
	}
	if q.events[len(q.events)-1].SubmissionID != s.ID || items[0].AttemptID == s.LatestAttemptID {
		t.Fatal("rejudge did not create a fresh attempt")
	}
	f.finish(t, items[0].AttemptID, acceptedFixtureResult(), true)
	if b, err := f.repo.GetRejudgeBatch(ctx, b.ID); err != nil || b.CompletedCount != 1 || b.Status != "completed" {
		t.Fatalf("recovery batch=%+v, %v", b, err)
	}
	got, err := f.repo.GetSubmission(ctx, s.ID)
	if err != nil || got.Status != StatusAccepted || *got.EffectiveAttemptID != items[0].AttemptID || !got.SubmittedAt.Equal(s.SubmittedAt) {
		t.Fatal("failed submission did not recover")
	}
}

func TestCancelRejudgePreservesDispatchedMembersAndFirstCancellation(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	for range 3 {
		s := f.submit(t, nil)
		f.finish(t, s.LatestAttemptID, acceptedFixtureResult(), true)
	}
	b, items := f.rejudge(t, nil, 3)
	claimed, err := f.repo.ClaimPendingJudgeAttempts(ctx, 2)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim for cancellation=%d,%v", len(claimed), err)
	}
	// One member is queued after a successful (now timed out) publish, the
	// second is still publishing. Only the untouched third can be canceled.
	if err := f.repo.MarkJudgeAttemptDispatched(ctx, claimed[0].ID, 0, "first"); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "UPDATE judge_attempts SET updated_at=now()-interval '1 hour' WHERE id=$1", claimed[0].ID)
	if n, err := f.repo.ResetStaleJudgeAttempts(ctx, time.Now().Add(-time.Minute)); err != nil || n != 1 {
		t.Fatalf("reset=%d,%v", n, err)
	}
	canceled, err := f.repo.CancelRejudgeBatch(ctx, b.ID, f.ownerID, "  首次取消  ")
	if err != nil || canceled.CanceledCount != 1 || canceled.FinishedAt != nil || canceled.CanceledAt == nil || *canceled.CancelReason != "首次取消" ||
		*canceled.CanceledByUserID != f.ownerID || canceled.Status != "canceled" {
		t.Fatalf("canceled batch=%+v, err=%v", canceled, err)
	}
	again, err := f.repo.CancelRejudgeBatch(ctx, b.ID, f.ownerID, "second")
	if err != nil || *again.CancelReason != "首次取消" || !again.CanceledAt.Equal(*canceled.CanceledAt) {
		t.Fatal("second cancellation changed first action")
	}
	f.finish(t, items[2].AttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer}, false)
	s, err := f.repo.GetSubmission(ctx, items[2].SubmissionID)
	if err != nil || s.Status != StatusCanceled || s.EffectiveAttemptID == nil || *s.EffectiveAttemptID == items[2].AttemptID {
		t.Fatal("cancellation discarded previous result")
	}
	f.finish(t, items[0].AttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer}, true)
	f.finish(t, items[1].AttemptID, judge.Result{Verdict: judge.VerdictSystemError}, true)
	done, err := f.repo.GetRejudgeBatch(ctx, b.ID)
	if err != nil || done.CompletedCount != 1 || done.FailedCount != 1 || done.CanceledCount != 1 || done.FinishedAt == nil || done.FinishedAt.Before(*done.CanceledAt) {
		t.Fatalf("final batch=%+v,err=%v", done, err)
	}
	_, _ = f.rejudge(t, nil, 3)
	for _, offset := range []int32{0, 1} {
		rows, count, err := f.repo.ListRejudgeBatches(ctx, ListRejudgeBatchesInput{
			ProblemID: &f.problemID, RequestedByUserID: &f.ownerID, viewerID: f.ownerID, Status: new("canceled"), Limit: 1, Offset: offset,
		})
		if err != nil || count != 1 || len(rows) != 1-int(offset) || (offset == 0 && rows[0].ID != b.ID) {
			t.Fatalf("filtered batches at offset %d: %v, total=%d err=%v", offset, rows, count, err)
		}
	}
}
