package submission

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"SOJ/internal/postgres/db"
)

func TestDispatcherRetriesEachFailureWithoutStrandingClaimedRows(t *testing.T) {
	now := time.Unix(500, 0)
	store := &dispatchStoreStub{attempts: []db.ClaimPendingJudgeAttemptsRow{dispatchAttempt(4), dispatchAttempt(5), dispatchAttempt(6)}}
	store.attempts[0].RetryCount = 1
	queue := &dispatchQueue{failID: 4}
	metrics := &dispatchMetrics{}
	d := NewTaskDispatcher(TaskDispatcherOptions{Store: store, Queue: queue, Metrics: metrics, Now: func() time.Time { return now }})
	n, err := d.DispatchPending(t.Context(), 3)
	if n != 2 || err != nil || !slices.Equal(store.dispatched, []int64{5, 6}) || !slices.Equal(store.retried, []int64{4}) ||
		store.retryCount != 1 || !store.retryAt.Equal(now.Add(30*time.Second)) || !slices.Equal(metrics.results, []string{"error", "success", "success"}) {
		t.Fatalf("n=%d, err=%v, dispatched=%v, retried=%v, at=%v, metrics=%v", n, err, store.dispatched, store.retried, store.retryAt, metrics.results)
	}
	if strings.Contains(store.lastReason, "private") || store.lastReason == "" {
		t.Fatal("retry reason unsafe or missing")
	}
	first := queue.events[0]
	store.attempts = store.attempts[:1]
	store.attempts[0].RetryCount++
	queue.failID = 0
	n, err = d.DispatchPending(t.Context(), 1)
	if n != 1 || err != nil || queue.events[3].AttemptID != first.AttemptID || queue.events[3].EventID != first.EventID {
		t.Fatal("retry did not preserve request and attempt IDs")
	}
}

func TestDispatcherReportsRetryAndAcknowledgementPersistenceFailures(t *testing.T) {
	retryErr, ackErr := errors.New("retry failed"), errors.New("ack failed")
	store := &dispatchStoreStub{attempts: []db.ClaimPendingJudgeAttemptsRow{dispatchAttempt(1), dispatchAttempt(2)}, retryErr: retryErr, ackErr: ackErr}
	store.attempts[0].CaseCount = 0
	queue := &dispatchQueue{}
	n, err := NewTaskDispatcher(TaskDispatcherOptions{Store: store, Queue: queue}).DispatchPending(t.Context(), 2)
	if n != 0 || !errors.Is(err, retryErr) || !errors.Is(err, ackErr) || len(queue.events) != 1 || !slices.Equal(store.retried, []int64{1}) {
		t.Fatalf("n=%d, err=%v, published=%d, retried=%v", n, err, len(queue.events), store.retried)
	}
}

func TestDispatcherDefaultRetrySchedule(t *testing.T) {
	for i, want := range []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		if got := defaultJudgeTaskBackoff(int32(i)); got != want {
			t.Errorf("backoff %d = %v, want %v", i, got, want)
		}
	}
}
