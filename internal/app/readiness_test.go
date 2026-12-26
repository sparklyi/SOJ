package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"SOJ/internal/contest"
	"SOJ/internal/queue"
	"SOJ/internal/storage"
)

func TestWorkerReadinessChecksRuntimeDependencies(t *testing.T) {
	requestQueue := &readyQueue{}
	resultQueue := &readyQueue{}
	readiness := newWorkerReadiness(
		func(context.Context) error { return nil },
		requestQueue,
		resultQueue,
		nil,
	)

	if err := readiness.Check(context.Background()); err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if !requestQueue.called || !resultQueue.called {
		t.Fatalf("readiness dependencies: request=%v result=%v", requestQueue.called, resultQueue.called)
	}
}

func TestJudgeAgentReadinessReportsSandboxProbeFailure(t *testing.T) {
	wantErr := errors.New("runsc unavailable")
	readiness := newJudgeAgentReadiness(
		[]judgeRequestStream{{Name: "submissions", Queue: &readyQueue{}}},
		&readyQueue{},
		&readyObjectStore{},
		func(context.Context) error { return wantErr },
		nil,
	)

	err := readiness.Check(context.Background())
	if !errors.Is(err, wantErr) {
		t.Fatalf("Check() error = %v, want %v", err, wantErr)
	}
}

func TestWorkerRejectsUnsupportedSubcommand(t *testing.T) {
	err := RunWorker(t.Context(), []string{"recover-dead-task"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "unsupported worker command") {
		t.Fatalf("RunWorker error = %v, want an unsupported command", err)
	}
}

func TestRunReconcilerLoopGeneratesDueScoreSnapshots(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reconciler := &recordingWorkerReconciler{}
	snapshots := &recordingScoreSnapshotGenerator{afterCall: cancel}

	err := runReconcilerLoop(ctx, reconciler, snapshots, time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("runReconcilerLoop error = %v, want context canceled", err)
	}
	if !reconciler.reset {
		t.Fatalf("reconciler calls = %+v, want all reconciliation actions", reconciler)
	}
	if snapshots.calls != 1 || snapshots.limit != 16 {
		t.Fatalf("snapshot generator calls=%d limit=%d, want one call with limit 16", snapshots.calls, snapshots.limit)
	}
}

type recordingWorkerReconciler struct{ reset bool }

func (r *recordingWorkerReconciler) ResetStaleTasks(context.Context, time.Duration) (int, error) {
	r.reset = true
	return 0, nil
}

type recordingScoreSnapshotGenerator struct {
	calls     int
	limit     int32
	afterCall func()
}

func (g *recordingScoreSnapshotGenerator) GenerateDueScoreSnapshots(ctx context.Context, limit int32) (contest.ScoreSnapshotGenerationResult, error) {
	g.calls++
	g.limit = limit
	if g.afterCall != nil {
		g.afterCall()
	}
	return contest.ScoreSnapshotGenerationResult{}, nil
}

type readyQueue struct {
	called bool
	err    error
}

func (q *readyQueue) Ensure(context.Context) error { return nil }

func (q *readyQueue) Publish(context.Context, int64, []byte) (string, error) {
	return "", nil
}

func (q *readyQueue) Consume(context.Context, int, time.Duration) ([]queue.Message, error) {
	return nil, nil
}

func (q *readyQueue) ClaimStale(context.Context, time.Duration, int) ([]queue.Message, error) {
	return nil, nil
}

func (q *readyQueue) Ack(context.Context, string) error { return nil }

func (q *readyQueue) DeadLetter(context.Context, queue.Message, string) error {
	return nil
}

func (q *readyQueue) Close() error { return nil }

func (q *readyQueue) Ready(context.Context) error {
	q.called = true
	return q.err
}

type readyObjectStore struct {
	called bool
	err    error
}

func (s *readyObjectStore) Put(context.Context, storage.Object) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, nil
}

func (s *readyObjectStore) Get(context.Context, string) (io.ReadCloser, storage.ObjectInfo, error) {
	return io.NopCloser(strings.NewReader("")), storage.ObjectInfo{}, nil
}

func (s *readyObjectStore) Delete(context.Context, string) error { return nil }

func (s *readyObjectStore) Stat(context.Context, string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, nil
}

func (s *readyObjectStore) Ready(context.Context) error {
	s.called = true
	return s.err
}

func TestRunOnlyAgentDoesNotRequireFormalStorageOrResults(t *testing.T) {
	runs := &readyQueue{}
	readiness := newJudgeAgentReadiness([]judgeRequestStream{{Name: "runs", Queue: runs}}, nil, nil, nil, nil)
	if err := readiness.Check(t.Context()); err != nil || !runs.called {
		t.Fatalf("runs readiness=%v called=%v", err, runs.called)
	}
}
