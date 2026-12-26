package submission

import (
	"context"
	"testing"
	"time"

	"SOJ/internal/judge"
)

// Execute the interleaving synchronously inside Publish, after the SQL claim
// commits but before the dispatcher can persist the Redis outcome.
type timeoutAfterPublish struct {
	onPublish func()
	calls     int
}

func (p *timeoutAfterPublish) Publish(context.Context, int64, []byte) (string, error) {
	p.calls++
	if p.onPublish != nil {
		p.onPublish()
	}
	return "", context.DeadlineExceeded
}

func TestCanceledUnconfirmedDispatchDoesNotRepublishOrDropResult(t *testing.T) {
	for _, during := range []bool{true, false} {
		name := "after_timeout"
		if during {
			name = "during_publish"
		}
		t.Run(name, func(t *testing.T) {
			f := newOutcomeFixture(t)
			ctx := t.Context()
			s := f.submit(t, nil)
			f.finish(t, s.LatestAttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer}, true)
			batch, items := f.rejudge(t, nil, 1)
			id := items[0].AttemptID
			cancel := func() {
				t.Helper()
				b, err := f.repo.CancelRejudgeBatch(ctx, batch.ID, f.ownerID, "stop")
				if err != nil || b.CanceledCount != 0 || b.FinishedAt != nil {
					t.Fatalf("premature cancellation=%+v, err=%v", b, err)
				}
			}
			publisher := &timeoutAfterPublish{}
			if during {
				publisher.onPublish = cancel
			}
			d := NewTaskDispatcher(TaskDispatcherOptions{Store: f.repo, Queue: publisher, Backoff: func(int32) time.Duration { return -time.Minute }})
			if n, err := d.DispatchPending(ctx, 1); n != 0 || err != nil || publisher.calls != 1 {
				t.Fatalf("initial publish=%d,%v", n, err)
			}
			if !during {
				cancel()
			}
			if n, err := d.DispatchPending(ctx, 1); n != 0 || err != nil || publisher.calls != 1 {
				t.Fatalf("canceled publish=%d,%v, calls=%d", n, err, publisher.calls)
			}
			if f.id(t, `SELECT count(*) FROM judge_attempts WHERE id=$1 AND status=1 AND retry_at IS NULL AND dispatched_at IS NULL AND finished_at IS NULL`, id) != 1 {
				t.Fatal("ambiguous receipt was treated as success or dropped")
			}
			f.finish(t, id, acceptedFixtureResult(), true)
			b, err := f.repo.GetRejudgeBatch(ctx, batch.ID)
			if err != nil || b.CompletedCount != 1 || b.FinishedAt == nil || b.CanceledAt == nil {
				t.Fatalf("late result=%+v, %v", b, err)
			}
		})
	}
}

func TestCancellationAcrossDispatchFailureAndStaleRecovery(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	for range 4 {
		s := f.submit(t, nil)
		f.finish(t, s.LatestAttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer}, true)
	}
	b, items := f.rejudge(t, nil, 4)
	claims, err := f.repo.ClaimPendingJudgeAttempts(ctx, 4)
	if err != nil || len(claims) != 4 {
		t.Fatalf("claims=%d, %v", len(claims), err)
	}
	// A known failure before the cancellation is queued; one after the
	// cancellation must go directly to canceled. The other two are in flight.
	failed := dispatchFailure{reason: "invalid judge request"}
	if err = f.repo.RetryJudgeAttemptDispatch(ctx, claims[0].ID, 0, "trace", time.Now(), failed); err != nil {
		t.Fatal(err)
	}
	if err = f.repo.MarkJudgeAttemptDispatched(ctx, claims[3].ID, 0, "trace"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.repo.CancelRejudgeBatch(ctx, b.ID, f.ownerID, "cancel"); err != nil {
		t.Fatal(err)
	}
	if err = f.repo.RetryJudgeAttemptDispatch(ctx, claims[1].ID, 0, "trace", time.Now(), failed); err != nil {
		t.Fatal(err)
	}
	for _, item := range items[:2] {
		if f.id(t, `SELECT count(*) FROM judge_attempts WHERE id=$1 AND status=5 AND retry_at IS NULL AND finished_at IS NOT NULL`, item.AttemptID) != 1 {
			t.Fatal("definite failure escaped cancellation")
		}
	}
	f.exec(t, `UPDATE judge_attempts SET updated_at=now()-interval '3 hours' WHERE rejudge_batch_id=$1`, b.ID)
	if n, err := f.repo.ResetStaleJudgeAttempts(ctx, time.Now().Add(-time.Hour)); n != 2 || err != nil {
		t.Fatalf("stale=%d, %v", n, err)
	}
	if pending, err := f.repo.ClaimPendingJudgeAttempts(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("canceled batch scheduled %d attempts: %v", len(pending), err)
	}
	detail, err := f.repo.GetRejudgeBatchDetail(ctx, b.ID)
	if err != nil || detail.Batch.CanceledCount != 3 || detail.Batch.FailedCount != 1 || detail.Batch.FinishedAt == nil ||
		detail.Items[3].Status != RejudgeItemStatusFailed {
		t.Fatalf("batch after timeout=%+v, %v", detail, err)
	}
}

func TestReconcilerAppliesPerAttemptBudgetWithoutIntegerOverflow(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	f.exec(t, "UPDATE test_case_sets SET case_count=1000 WHERE id=$1", f.setID)
	f.exec(t, "UPDATE problems SET time_limit_ms=2000 WHERE id=$1", f.problemID)
	s := f.submit(t, nil)
	if rows, err := f.repo.ClaimPendingJudgeAttempts(ctx, 1); err != nil || len(rows) != 1 {
		t.Fatalf("claim=%d,%v", len(rows), err)
	}
	if err := f.repo.MarkJudgeAttemptDispatched(ctx, s.LatestAttemptID, 0, "long"); err != nil {
		t.Fatal(err)
	}
	r := NewReconciler(f.repo, nil)
	reset := func(age time.Duration, want int) {
		t.Helper()
		f.exec(t, "UPDATE judge_attempts SET updated_at=statement_timestamp()-$1::interval WHERE id=$2", age, s.LatestAttemptID)
		n, err := r.ResetStaleTasks(ctx, 30*time.Minute)
		if err != nil || n != want {
			t.Fatalf("at age %s reset=%d, %v, want %d", age, n, err, want)
		}
	}
	// 60s startup + 1000 * (2s execution + 1s overhead) = 51 minutes.
	reset(50*time.Minute, 0)
	f.exec(t, "UPDATE test_case_sets SET case_count=2147483647 WHERE id=$1", f.setID)
	f.exec(t, "UPDATE judge_attempts SET time_limit_ms=2147483647 WHERE id=$1", s.LatestAttemptID)
	reset(48*time.Hour, 0)
	f.exec(t, "UPDATE test_case_sets SET case_count=1000 WHERE id=$1", f.setID)
	f.exec(t, "UPDATE judge_attempts SET time_limit_ms=2000 WHERE id=$1", s.LatestAttemptID)
	reset(52*time.Minute, 1)
	if rows, err := f.repo.ClaimPendingJudgeAttempts(ctx, 1); err != nil || len(rows) != 1 || rows[0].ID != s.LatestAttemptID || rows[0].RetryCount != 1 {
		t.Fatalf("wrong retry after actual deadline: %d claims,%v", len(rows), err)
	}
}

func TestOverdueUnconfirmedPublishUsesOneRetrySlot(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	s := f.submit(t, nil)
	publisher := &timeoutAfterPublish{}
	d := NewTaskDispatcher(TaskDispatcherOptions{Store: f.repo, Queue: publisher, Backoff: func(int32) time.Duration { return -time.Hour }})
	if n, err := d.DispatchPending(ctx, 1); err != nil || n != 0 || publisher.calls != 1 {
		t.Fatalf("publish=%d, %v", n, err)
	}
	f.exec(t, `UPDATE judge_attempts SET updated_at=now()-interval '2 hours' WHERE id=$1`, s.LatestAttemptID)
	if n, err := f.repo.ResetStaleJudgeAttempts(ctx, time.Now().Add(-30*time.Minute)); err != nil || n != 0 {
		t.Fatalf("reconciled already scheduled retry=%d, %v", n, err)
	}
	attempts, err := f.repo.ClaimPendingJudgeAttempts(ctx, 1)
	if err != nil || len(attempts) != 1 || attempts[0].RetryCount != 1 || attempts[0].ID != s.LatestAttemptID {
		t.Fatalf("wrong retry generation after dispatcher outage: rows=%d, err=%v", len(attempts), err)
	}
}
