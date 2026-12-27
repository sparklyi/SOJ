package app

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"SOJ/internal/observability"
	"SOJ/internal/queue"
	"SOJ/internal/submission"
)

// errDispatchSentinel stops runDispatchLoop on its first dispatch so the test
// needs no timer, Redis, or database.
var errDispatchSentinel = errors.New("dispatch sentinel")

// statsQueue is a queue whose only behaviour is reporting fixed stats. Calling
// any other TaskQueue method panics through the nil embedded interface.
type statsQueue struct {
	queue.TaskQueue
	stats queue.QueueStats
}

func (q *statsQueue) Stats(context.Context) (queue.QueueStats, error) {
	return q.stats, nil
}

type failingDispatcher struct{}

func (failingDispatcher) DispatchPending(context.Context, int32) (int, error) {
	return 0, errDispatchSentinel
}

func TestDispatchLoopSamplesRequestAndRunQueuesSeparately(t *testing.T) {
	requestQueue := &statsQueue{stats: queue.QueueStats{Depth: 7, Pending: 3, OldestPendingAge: 45 * time.Second}}
	runQueue := &statsQueue{stats: queue.QueueStats{Depth: 11, Pending: 5, OldestPendingAge: 90 * time.Second}}
	metrics := observability.NewMetrics("test")

	err := runDispatchLoop(t.Context(), failingDispatcher{}, requestQueue, runQueue, 16, time.Hour, metrics)
	if !errors.Is(err, errDispatchSentinel) {
		t.Fatalf("runDispatchLoop() error = %v, want %v", err, errDispatchSentinel)
	}

	rec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()

	for _, want := range []string{
		`soj_queue_depth{queue="request",service="test"} 7`,
		`soj_queue_pending_messages{queue="request",service="test"} 3`,
		`soj_queue_oldest_pending_age_seconds{queue="request",service="test"} 45`,
		`soj_queue_depth{queue="run_request",service="test"} 11`,
		`soj_queue_pending_messages{queue="run_request",service="test"} 5`,
		`soj_queue_oldest_pending_age_seconds{queue="run_request",service="test"} 90`,
	} {
		if !hasMetricLine(body, want) {
			t.Fatalf("metrics body missing %s:\n%s", want, body)
		}
	}
}

// hasMetricLine reports whether body contains want as a complete line, so a
// sample value of 7 does not also match 70.
func hasMetricLine(body, want string) bool {
	for _, line := range strings.Split(body, "\n") {
		if line == want {
			return true
		}
	}
	return false
}

// heldWorkerLoops returns a loops function for superviseWorker. Its dispatch
// loop fails with errDispatchSentinel at once, and its reconciler loop is held
// by reconciler until that is released.
func heldWorkerLoops(reconciler workerReconciler) func(context.Context, func(error)) error {
	return func(ctx context.Context, onFirstExit func(error)) error {
		return runWorkerLoops(ctx, failingDispatcher{}, nil, blockingQueue{}, blockingQueue{}, blockingQueue{}, reconciler, nil, nil, 16, time.Hour, time.Hour, onFirstExit)
	}
}

func TestSuperviseWorkerShutdown(t *testing.T) {
	t.Run("loop error starts shutdown before held sibling is released", func(t *testing.T) {
		parent, cancelParent := context.WithCancel(context.Background())
		defer cancelParent()
		reconciler := &blockingReconciler{acked: make(chan struct{}), release: make(chan struct{})}
		serverStopping := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- superviseWorker(parent, 5*time.Second,
				func(ctx context.Context) error {
					<-ctx.Done()
					close(serverStopping)
					return nil
				},
				heldWorkerLoops(reconciler),
			)
		}()

		select {
		case <-serverStopping:
		case err := <-done:
			t.Fatalf("superviseWorker() returned before HTTP shutdown started: err = %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("HTTP shutdown did not start after loop error")
		}
		// The reconciler is still held, so the loop join must still be pending.
		select {
		case err := <-done:
			t.Fatalf("superviseWorker() returned before sibling was released: err = %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		close(reconciler.release)
		select {
		case err := <-done:
			if !errors.Is(err, errDispatchSentinel) {
				t.Fatalf("superviseWorker() error = %v, want %v", err, errDispatchSentinel)
			}
			if errors.Is(err, errWorkerShutdownForced) {
				t.Fatalf("superviseWorker() reported forced shutdown after graceful drain: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("superviseWorker() did not return after sibling was released")
		}
	})

	t.Run("held sibling past the bound is a forced shutdown that keeps the loop error", func(t *testing.T) {
		reconciler := &blockingReconciler{acked: make(chan struct{}), release: make(chan struct{})}
		defer close(reconciler.release)
		err := superviseWorker(context.Background(), 50*time.Millisecond,
			func(ctx context.Context) error {
				<-ctx.Done()
				return nil
			},
			heldWorkerLoops(reconciler),
		)
		if !errors.Is(err, errWorkerShutdownForced) {
			t.Fatalf("superviseWorker() error = %v, want forced shutdown", err)
		}
		if !errors.Is(err, errDispatchSentinel) {
			t.Fatalf("superviseWorker() error = %v, want initiating error %v preserved", err, errDispatchSentinel)
		}
	})

	t.Run("HTTP drain timeout is reported when loops finish normally", func(t *testing.T) {
		// The loops exit first with no error. The server then fails to drain
		// and returns context.DeadlineExceeded, the error runHTTPServer
		// returns when Shutdown hits its deadline. That failure must not be
		// dropped as ordinary cancellation.
		done := make(chan error, 1)
		go func() {
			done <- superviseWorker(context.Background(), 5*time.Second,
				func(ctx context.Context) error {
					<-ctx.Done()
					return context.DeadlineExceeded
				},
				func(_ context.Context, onFirstExit func(error)) error {
					onFirstExit(nil)
					return nil
				},
			)
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("superviseWorker() returned nil after HTTP drain timeout")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("superviseWorker() error = %v, want HTTP drain timeout", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("superviseWorker() did not return")
		}
	})
}

// blockingQueue reports nothing and returns only when its context is done.
type blockingQueue struct {
	queue.TaskQueue
}

// ClaimStale reports no stale entries, because the result loop's reader claims
// them before it consumes new messages.
func (blockingQueue) ClaimStale(context.Context, time.Duration, int) ([]queue.Message, error) {
	return nil, nil
}

func (blockingQueue) Consume(ctx context.Context, _ int, _ time.Duration) ([]queue.Message, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// blockingReconciler acknowledges cancellation, then holds its loop open until
// release is closed, so a supervisor that returns early is visible.
type blockingReconciler struct {
	acked   chan struct{}
	release chan struct{}
}

func (r *blockingReconciler) ResetStaleTasks(ctx context.Context, _ time.Duration) (int, error) {
	<-ctx.Done()
	close(r.acked)
	<-r.release
	return 0, ctx.Err()
}

// idleDispatcher has no pending work, so the dispatch loop just waits.
type idleDispatcher struct{}

func (idleDispatcher) DispatchPending(context.Context, int32) (int, error) {
	return 0, nil
}

func TestWorkerLoopShutdown(t *testing.T) {
	run := func(ctx context.Context, worker dispatchWorker, reconciler workerReconciler) <-chan error {
		done := make(chan error, 1)
		go func() {
			done <- runWorkerLoops(ctx, worker, nil, blockingQueue{}, blockingQueue{}, blockingQueue{}, reconciler, nil, nil, 16, time.Hour, time.Hour, nil)
		}()
		return done
	}

	t.Run("sentinel error waits for siblings", func(t *testing.T) {
		reconciler := &blockingReconciler{acked: make(chan struct{}), release: make(chan struct{})}
		done := run(context.Background(), failingDispatcher{}, reconciler)

		select {
		case err := <-done:
			t.Fatalf("runWorkerLoops() returned before sibling was released: err = %v", err)
		case <-reconciler.acked:
		case <-time.After(5 * time.Second):
			t.Fatal("sibling never observed cancellation")
		}
		select {
		case err := <-done:
			t.Fatalf("runWorkerLoops() returned before sibling was released: err = %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		close(reconciler.release)
		select {
		case err := <-done:
			if !errors.Is(err, errDispatchSentinel) {
				t.Fatalf("runWorkerLoops() error = %v, want %v", err, errDispatchSentinel)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("runWorkerLoops() did not return after sibling was released")
		}
	})

	t.Run("parent cancellation waits for siblings", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		reconciler := &blockingReconciler{acked: make(chan struct{}), release: make(chan struct{})}
		done := run(ctx, idleDispatcher{}, reconciler)

		cancel()
		select {
		case err := <-done:
			t.Fatalf("runWorkerLoops() returned before sibling was released after parent cancellation: err = %v", err)
		case <-reconciler.acked:
		case <-time.After(5 * time.Second):
			t.Fatal("sibling never observed parent cancellation")
		}
		close(reconciler.release)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("runWorkerLoops() error = %v, want nil after parent cancellation", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("runWorkerLoops() did not return after sibling was released")
		}
	})
}

type resultBatchQueue struct {
	scriptedJudgeQueue
	rejected []string
}

func (q *resultBatchQueue) Consume(context.Context, int, time.Duration) ([]queue.Message, error) {
	if len(q.batches) == 0 {
		return nil, context.Canceled
	}
	messages := q.batches[0]
	q.batches = q.batches[1:]
	return messages, nil
}

func (q *resultBatchQueue) DeadLetter(_ context.Context, msg queue.Message, reason string) error {
	q.rejected = append(q.rejected, msg.ID)
	return q.deadLetterErr
}

type resultBatchStore struct{ calls []string }

func (s *resultBatchStore) CompleteJudgeAttemptResult(_ context.Context, in submission.CompleteJudgeAttemptResultInput) (bool, error) {
	s.calls = append(s.calls, in.AttemptKey)
	if in.AttemptKey == "3" {
		return false, submission.ErrInvalidJudgeResult
	}
	return true, nil
}

func TestResultLoopIsolatesBrokenMessages(t *testing.T) {
	valid := `{"event_id":"e","request_event_id":"r","attempt_id":"4","trace_id":"t","status":"accepted","result":{"verdict":"accepted"}}`
	q := &resultBatchQueue{}
	q.batches = [][]queue.Message{{
		{ID: "1-0", Payload: []byte("{")},
		{ID: "2-0", Payload: []byte(`{"status":"bogus"}`)},
		{ID: "3-0", Payload: []byte(strings.Replace(valid, `"4"`, `"3"`, 1))},
		{ID: "4-0", Payload: []byte(valid)},
	}}
	store := &resultBatchStore{}
	err := runResultConsumerLoop(t.Context(), submission.NewResultConsumer(store), q, 4, time.Second, nil)
	if !errors.Is(err, context.Canceled) || !slices.Equal(store.calls, []string{"3", "4"}) ||
		!slices.Equal(q.rejected, []string{"1-0", "2-0", "3-0"}) ||
		!slices.Equal(q.acked, []string{"1-0", "2-0", "3-0", "4-0"}) {
		t.Fatalf("calls=%v rejected=%v acked=%v err=%v", store.calls, q.rejected, q.acked, err)
	}
}

func TestResultLoopDoesNotAckIfDeadLetterFails(t *testing.T) {
	q := &resultBatchQueue{}
	q.batches = [][]queue.Message{{{ID: "1-0", Payload: []byte("{")}}}
	q.deadLetterErr = errors.New("unavailable")
	err := runResultConsumerLoop(t.Context(), submission.NewResultConsumer(&resultBatchStore{}), q, 1, time.Second, nil)
	if !errors.Is(err, q.deadLetterErr) || len(q.acked) != 0 {
		t.Fatalf("acked=%v err=%v", q.acked, err)
	}
}
