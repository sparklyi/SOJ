package app

import (
	"context"
	"errors"
	"net/http/httptest"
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

// failingDispatchStore fails the first claim of submission tasks, which makes
// DispatchPending return errDispatchSentinel before any publish happens.
type failingDispatchStore struct{}

func (failingDispatchStore) ClaimPendingJudgeTasks(context.Context, int32) ([]submission.JudgeTaskRecord, error) {
	return nil, errDispatchSentinel
}
func (failingDispatchStore) ClaimPendingRunTasks(context.Context, int32) ([]submission.JudgeTaskRecord, error) {
	return nil, errDispatchSentinel
}
func (failingDispatchStore) RetryJudgeTask(context.Context, int64, time.Time, string) (submission.JudgeTaskRecord, error) {
	return submission.JudgeTaskRecord{}, errDispatchSentinel
}
func (failingDispatchStore) MarkJudgeTaskDispatched(context.Context, int64, string) (submission.JudgeTaskRecord, error) {
	return submission.JudgeTaskRecord{}, errDispatchSentinel
}
func (failingDispatchStore) GetSubmission(context.Context, int64) (submission.SubmissionRecord, error) {
	return submission.SubmissionRecord{}, errDispatchSentinel
}
func (failingDispatchStore) GetRun(context.Context, int64) (submission.RunRecord, error) {
	return submission.RunRecord{}, errDispatchSentinel
}
func (failingDispatchStore) GetArtifact(context.Context, int64) (submission.ArtifactRecord, error) {
	return submission.ArtifactRecord{}, errDispatchSentinel
}
func (failingDispatchStore) GetLanguage(context.Context, int64) (submission.LanguageRecord, error) {
	return submission.LanguageRecord{}, errDispatchSentinel
}
func (failingDispatchStore) MarkSubmissionRunning(context.Context, int64) (submission.SubmissionRecord, error) {
	return submission.SubmissionRecord{}, errDispatchSentinel
}
func (failingDispatchStore) MarkRunRunning(context.Context, int64) (submission.RunRecord, error) {
	return submission.RunRecord{}, errDispatchSentinel
}
func (failingDispatchStore) EnsureJudgeAttempt(context.Context, submission.EnsureJudgeAttemptInput) (submission.JudgeAttemptRecord, error) {
	return submission.JudgeAttemptRecord{}, errDispatchSentinel
}

func TestDispatchLoopSamplesRequestAndRunQueuesSeparately(t *testing.T) {
	requestQueue := &statsQueue{stats: queue.QueueStats{Depth: 7, Pending: 3, OldestPendingAge: 45 * time.Second}}
	runQueue := &statsQueue{stats: queue.QueueStats{Depth: 11, Pending: 5, OldestPendingAge: 90 * time.Second}}
	worker := submission.NewWorker(
		submission.NewTaskDispatcher(submission.TaskDispatcherOptions{Store: failingDispatchStore{}}),
		nil,
		nil,
	)
	metrics := observability.NewMetrics("test")

	err := runDispatchLoop(context.Background(), worker, requestQueue, runQueue, 16, time.Hour, metrics)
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
		worker := submission.NewWorker(submission.NewTaskDispatcher(submission.TaskDispatcherOptions{Store: failingDispatchStore{}}), nil, nil)
		return runWorkerLoops(ctx, worker, nil, blockingQueue{}, blockingQueue{}, blockingQueue{}, reconciler, nil, nil, nil, 16, time.Hour, time.Hour, onFirstExit)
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

func (r *blockingReconciler) ClaimStaleTasks(ctx context.Context, _ time.Duration, _ int) (int, error) {
	<-ctx.Done()
	close(r.acked)
	<-r.release
	return 0, ctx.Err()
}
func (*blockingReconciler) ResetStaleTasks(context.Context, time.Duration) (int, error) {
	return 0, nil
}
func (*blockingReconciler) MarkStaleRuns(context.Context, time.Duration) (int, error) {
	return 0, nil
}

// emptyDispatchStore has no pending work, so the dispatch loop just waits.
type emptyDispatchStore struct {
	failingDispatchStore
}

func (emptyDispatchStore) ClaimPendingJudgeTasks(context.Context, int32) ([]submission.JudgeTaskRecord, error) {
	return nil, nil
}
func (emptyDispatchStore) ClaimPendingRunTasks(context.Context, int32) ([]submission.JudgeTaskRecord, error) {
	return nil, nil
}

func TestWorkerLoopShutdown(t *testing.T) {
	run := func(ctx context.Context, dispatcher *submission.TaskDispatcher, reconciler workerReconciler) <-chan error {
		done := make(chan error, 1)
		worker := submission.NewWorker(dispatcher, nil, nil)
		go func() {
			done <- runWorkerLoops(ctx, worker, nil, blockingQueue{}, blockingQueue{}, blockingQueue{}, reconciler, nil, nil, nil, 16, time.Hour, time.Hour, nil)
		}()
		return done
	}

	t.Run("sentinel error waits for siblings", func(t *testing.T) {
		reconciler := &blockingReconciler{acked: make(chan struct{}), release: make(chan struct{})}
		done := run(context.Background(), submission.NewTaskDispatcher(submission.TaskDispatcherOptions{Store: failingDispatchStore{}}), reconciler)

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

	t.Run("omitted optional loop", func(t *testing.T) {
		// A nil retention sweeper must not start a retention loop, so the
		// dispatch sentinel is the only exit and it is returned unchanged.
		reconciler := &blockingReconciler{acked: make(chan struct{}), release: make(chan struct{})}
		close(reconciler.release)
		done := run(context.Background(), submission.NewTaskDispatcher(submission.TaskDispatcherOptions{Store: failingDispatchStore{}}), reconciler)

		select {
		case err := <-done:
			if !errors.Is(err, errDispatchSentinel) {
				t.Fatalf("runWorkerLoops() error = %v, want %v", err, errDispatchSentinel)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("runWorkerLoops() did not return with nil retention")
		}
	})

	t.Run("parent cancellation waits for siblings", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		reconciler := &blockingReconciler{acked: make(chan struct{}), release: make(chan struct{})}
		done := run(ctx, submission.NewTaskDispatcher(submission.TaskDispatcherOptions{Store: emptyDispatchStore{}}), reconciler)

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
