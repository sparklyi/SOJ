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
