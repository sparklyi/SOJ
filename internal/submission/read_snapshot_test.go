package submission

import (
	"context"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/judge"
	"SOJ/internal/postgres"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
)

// Commit a change on a second connection after the first statement has
// acquired its snapshot and before the next query starts.
type afterFirstRead struct {
	postgres.TxRunner
	commit func()
}

type snapshotReadTx struct {
	pgx.Tx
	owner *afterFirstRead
}

func (r *afterFirstRead) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := r.TxRunner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return snapshotReadTx{Tx: tx, owner: r}, nil
}

func (tx snapshotReadTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := tx.Tx.Query(ctx, sql, args...)
	if err == nil && tx.owner.commit != nil {
		tx.owner.commit()
		tx.owner.commit = nil
	}
	return rows, err
}

func TestRejudgeDetailReadsOneSnapshot(t *testing.T) {
	f := newOutcomeFixture(t)
	s := f.submit(t, nil)
	f.finish(t, s.LatestAttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer}, true)
	batch, items := f.rejudge(t, nil, 1)
	runner := &afterFirstRead{TxRunner: f.pool, commit: func() { f.finish(t, items[0].AttemptID, acceptedFixtureResult(), true) }}
	repo := NewSQLRepositoryWithTxRunner(db.New(f.pool), runner)
	service := NewRejudgeService(repo, &fakeRejudgePolicy{}, nil)
	actor := auth.Actor{UserID: f.ownerID, Permissions: []auth.Permission{authz.PermissionSubmissionRejudge}}
	before, err := service.GetBatch(t.Context(), actor, batch.ID)
	if err != nil || runner.commit != nil || before.Batch.CompletedCount != 0 || before.Batch.FinishedAt != nil ||
		len(before.Items) != 1 || before.Items[0].Status != RejudgeItemStatusQueued {
		t.Fatalf("mixed pre-commit progress and post-commit members: %+v, %v", before, err)
	}
	after, err := service.GetBatch(t.Context(), actor, batch.ID)
	if err != nil || after.Batch.CompletedCount != 1 || after.Batch.FinishedAt == nil || after.Items[0].Status != RejudgeItemStatusCompleted {
		t.Fatalf("next snapshot failed to observe commit: %+v, %v", after, err)
	}
}

func TestEmptyBatchPageCountsBeforeConcurrentCompletion(t *testing.T) {
	f := newOutcomeFixture(t)
	s := f.submit(t, nil)
	f.finish(t, s.LatestAttemptID, acceptedFixtureResult(), true)
	_, items := f.rejudge(t, nil, 1)
	runner := &afterFirstRead{TxRunner: f.pool, commit: func() { f.finish(t, items[0].AttemptID, acceptedFixtureResult(), true) }}
	repo := NewSQLRepositoryWithTxRunner(db.New(f.pool), runner)
	in := ListRejudgeBatchesInput{viewerID: f.ownerID, Status: new(RejudgeBatchStatusQueued), Limit: 1, Offset: 1}
	for _, want := range []int64{1, 0} {
		rows, total, err := repo.ListRejudgeBatches(t.Context(), in)
		if err != nil || runner.commit != nil || total != want || len(rows) != 0 {
			t.Fatalf("out-of-range batch page rows=%d total=%d want=%d err=%v", len(rows), total, want, err)
		}
	}
}

func TestLanguagePageCountsBeforeConcurrentDisable(t *testing.T) {
	f := newOutcomeFixture(t)
	runner := &afterFirstRead{TxRunner: f.pool, commit: func() {
		f.exec(t, "UPDATE languages SET is_enabled=false WHERE id=$1", f.languageID)
	}}
	repo := NewSQLRepositoryWithTxRunner(db.New(f.pool), runner)
	in := ListLanguagesInput{Enabled: new(true), Limit: 1}
	for _, want := range []int64{1, 0} {
		rows, total, err := repo.ListLanguages(t.Context(), in)
		if err != nil || runner.commit != nil || total != want || int64(len(rows)) != want {
			t.Fatalf("language page rows=%d total=%d want=%d err=%v", len(rows), total, want, err)
		}
	}
}

// Commit a new submission immediately after the first page SQL starts,
// before the caller can ask for the other half of the response.
type afterPageStatement struct {
	db.DBTX
	commit  func()
	queries int
}

func (r *afterPageStatement) after() {
	r.queries++
	if r.commit != nil {
		r.commit()
		r.commit = nil
	}
}

func (r *afterPageStatement) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := r.DBTX.QueryRow(ctx, sql, args...)
	r.after()
	return row
}

func (r *afterPageStatement) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := r.DBTX.Query(ctx, sql, args...)
	r.after()
	return rows, err
}

func TestSubmissionPageReadsOneSnapshotEvenBeyondLastPage(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	s := f.submit(t, nil)
	wrapped := &afterPageStatement{DBTX: f.pool, commit: func() { f.submit(t, nil) }}
	q := db.New(wrapped)
	params := db.ListSubmissionsByCursorParams{Limit: 10, UserID: int8Ptr(&f.userID), ViewerID: f.userID, Status: text(StatusQueued)}
	rows, total, err := q.ListSubmissionsPage(ctx, params, 0)
	if err != nil || total != 1 || len(rows) != 1 || rows[0].Submission.ID != s.ID || wrapped.queries != 1 {
		t.Fatalf("page reads=%d,total=%d,rows=%d,err=%v", wrapped.queries, total, len(rows), err)
	}
	rows, total, err = q.ListSubmissionsPage(ctx, params, 10)
	if err != nil || total != 2 || len(rows) != 0 || wrapped.queries != 2 {
		t.Fatalf("empty page reads=%d,total=%d,rows=%d,err=%v", wrapped.queries, total, len(rows), err)
	}
}

func TestGlobalManagerCanReadAndCancelExistingDeletedContestBatch(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	id := f.contest(t)
	s := f.submit(t, &id)
	f.finish(t, s.LatestAttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer}, true)
	f.exec(t, "UPDATE contests SET freeze_at=now(),end_at=now() WHERE id=$1", id)
	batch, _ := f.rejudge(t, &id, 1)
	f.exec(t, `INSERT INTO role_assignments(user_id,role_id) SELECT $1,id FROM roles WHERE code='admin'`, f.otherID)
	f.exec(t, `INSERT INTO role_assignments(user_id,role_id,contest_id) SELECT $1,id,$2 FROM roles WHERE code='contest_judge'`, f.userID, id)
	f.exec(t, "UPDATE contests SET deleted_at=now() WHERE id=$1", id)
	if _, err := f.repo.CreateRejudgeBatchWithItems(ctx, f.rejudgeInput(&id)); err == nil {
		t.Fatal("created a new rejudge after deletion")
	}
	_, err := f.repo.CancelRejudgeBatch(ctx, batch.ID, f.userID, "old scoped role")
	assertSubmissionError(t, err, "contest.not_allowed")
	manager := auth.Actor{UserID: f.otherID, Permissions: []auth.Permission{authz.PermissionContestManageAll}}
	service := NewRejudgeService(f.repo, &fakeRejudgePolicy{}, time.Now)
	view, err := service.GetBatch(ctx, manager, batch.ID)
	if err != nil || view.Batch.Status != RejudgeBatchStatusQueued || len(view.Items) != 1 {
		t.Fatalf("read existing batch: %+v, %v", view, err)
	}
	canceled, err := service.CancelBatch(ctx, manager, batch.ID, "deleted contest")
	if err != nil || canceled.CanceledCount != 1 || canceled.CanceledByUserID == nil || *canceled.CanceledByUserID != manager.UserID {
		t.Fatalf("cancel existing batch: %+v, %v", canceled, err)
	}
}

func TestBatchListScopesAuthorizationBeforeCountAndOffset(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	// Same judge requests one batch per contest. Access to one is revoked
	// through deletion; the other continues to be independently authorized.
	var contests, batches [2]int64
	for i := range contests {
		id := f.contest(t)
		contests[i] = id
		s := f.submit(t, &id)
		f.finish(t, s.LatestAttemptID, acceptedFixtureResult(), true)
		f.exec(t, `INSERT INTO role_assignments(user_id,role_id,contest_id)
			SELECT $1,id,$2 FROM roles WHERE code='contest_judge'`, f.userID, id)
		f.exec(t, "UPDATE contests SET end_at=now(),freeze_at=now() WHERE id=$1", id)
		in := f.rejudgeInput(&id)
		in.RequestedByUserID = f.userID
		in.RequestedAt = time.Unix(int64(i+1), 0)
		batch, err := f.repo.CreateRejudgeBatchWithItems(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		batches[i] = batch.ID
	}
	f.exec(t, "UPDATE contests SET deleted_at=now() WHERE id=$1", contests[1])
	f.exec(t, `INSERT INTO role_assignments(user_id,role_id) SELECT $1,id FROM roles WHERE code='admin'`, f.otherID)
	service := NewRejudgeService(f.repo, &fakeRejudgePolicy{}, nil)
	list := func(actorID int64, contestID *int64, offset int32, wantTotal, wantID int64) {
		t.Helper()
		rows, total, err := service.ListBatches(ctx, auth.Actor{UserID: actorID}, ListRejudgeBatchesInput{ContestID: contestID, Limit: 1, Offset: offset})
		if err != nil || total != wantTotal || (wantID == 0 && len(rows) != 0) || (wantID != 0 && (len(rows) != 1 || rows[0].ID != wantID)) {
			t.Fatalf("viewer=%d offset=%d rows=%v total=%d err=%v", actorID, offset, rows, total, err)
		}
	}
	list(f.userID, nil, 0, 1, batches[0])
	list(f.userID, nil, 1, 1, 0)
	list(f.userID, &contests[1], 0, 0, 0)
	list(f.ownerID, &contests[1], 0, 1, batches[1])
	list(f.otherID, nil, 0, 2, batches[1])
	list(f.otherID, nil, 1, 2, batches[0])
	f.exec(t, "DELETE FROM role_assignments WHERE user_id=$1", f.userID)
	list(f.userID, nil, 0, 0, 0)
	// A global rejudge grant applies to practice submissions only.
	f.exec(t, `INSERT INTO role_assignments(user_id,role_id) SELECT $1,id FROM roles WHERE code='operator'`, f.userID)
	list(f.userID, nil, 0, 0, 0)
}

func TestPrivateHistoryMasksVerdictsAfterLosingReadPermission(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	id := f.contest(t)
	f.exec(t, `UPDATE contests SET visibility=0,invite_code_hash=repeat('a',64),freeze_at=now()-interval '10 min' WHERE id=$1`, id)
	f.exec(t, `INSERT INTO role_assignments(user_id,role_id,contest_id)
		SELECT $1,id,$2 FROM roles WHERE code='contest_judge'`, f.otherID, id)
	private, err := f.repo.CreateSubmissionWithAttempt(ctx, f.otherID, f.input(&id))
	if err != nil {
		t.Fatal(err)
	}
	practice, err := f.repo.CreateSubmissionWithAttempt(ctx, f.otherID, f.input(nil))
	if err != nil {
		t.Fatal(err)
	}
	participant := f.submit(t, &id)
	f.finish(t, private.LatestAttemptID, acceptedFixtureResult(), true)
	f.finish(t, practice.LatestAttemptID, acceptedFixtureResult(), true)
	f.exec(t, `DELETE FROM role_permissions WHERE role_id=(SELECT id FROM roles WHERE code='contest_judge') AND permission_code='contest.read'`)
	_, err = f.repo.GetAuthorizedSubmissionSource(ctx, f.otherID, participant.ID)
	assertSubmissionError(t, err, "submission.source_not_allowed")
	reader := NewSubmissionReader(f.repo, submissionPolicyStub{visibility: SubmissionResultVisibility{Visibility: StatusFrozen}})
	viewer := auth.Actor{UserID: f.otherID}
	views, total, err := reader.ListSubmissions(ctx, viewer, ListSubmissionsInput{Limit: 10})
	if err != nil || total != 2 || len(views) != 2 || views[0].Submission.ID != practice.ID || views[0].Result == nil ||
		views[1].Submission.ID != private.ID || views[1].Result != nil || views[1].Submission.Status != StatusFrozen {
		t.Fatalf("mixed history rows=%d total=%d err=%v", len(views), total, err)
	}
	for _, status := range []string{StatusAccepted, StatusFrozen} {
		in := ListSubmissionsInput{Status: &status, Limit: 10}
		views, total, err = reader.ListSubmissions(ctx, viewer, in)
		if err != nil || total != 1 || len(views) != 1 || views[0].Submission.Status != status {
			t.Fatalf("status=%s count=%d err=%v", status, total, err)
		}
		page, err := reader.ListSubmissionsByCursor(ctx, viewer, in)
		if err != nil || len(page.Items) != 1 || page.Items[0].Submission.Status != status {
			t.Fatalf("cursor status=%s count=%d err=%v", status, len(page.Items), err)
		}
	}
}
