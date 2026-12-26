package submission

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	judgeevents "SOJ/internal/judge/events"
	"SOJ/internal/postgres/db"

	"go.opentelemetry.io/otel/trace"
)

type dispatchStoreStub struct {
	attempts         []db.ClaimPendingJudgeAttemptsRow
	dispatched       []int64
	retried          []int64
	lastReason       string
	retryAt          time.Time
	retryCount       int16
	retryErr, ackErr error
}

func (s *dispatchStoreStub) ClaimPendingJudgeAttempts(_ context.Context, limit int32) ([]db.ClaimPendingJudgeAttemptsRow, error) {
	return s.attempts[:min(int(limit), len(s.attempts))], nil
}

func (s *dispatchStoreStub) MarkJudgeAttemptDispatched(_ context.Context, id int64, _ int16, _ string) error {
	s.dispatched = append(s.dispatched, id)
	return s.ackErr
}

func (s *dispatchStoreStub) RetryJudgeAttemptDispatch(_ context.Context, id int64, count int16, _ string, retryAt time.Time, failure dispatchFailure) error {
	s.retried = append(s.retried, id)
	s.retryAt, s.retryCount, s.lastReason = retryAt, count, failure.reason
	return s.retryErr
}

type dispatchQueue struct {
	failID int64
	events []judgeevents.RequestEvent
}

func (q *dispatchQueue) Publish(_ context.Context, id int64, payload []byte) (string, error) {
	var event judgeevents.RequestEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return "", err
	}
	if strconv.FormatInt(id, 10) != event.AttemptID {
		return "", errors.New("unexpected attempt ID")
	}
	q.events = append(q.events, event)
	if id == q.failID {
		return "", errors.New("transport echoed " + string(payload))
	}
	return "1-0", nil
}

type dispatchMetrics struct {
	sizes   []int
	results []string
}

func (m *dispatchMetrics) RecordJudgeTaskDispatch(result string) {
	m.results = append(m.results, result)
}
func (m *dispatchMetrics) RecordJudgeRequestPayloadSize(n int) { m.sizes = append(m.sizes, n) }

func dispatchAttempt(id int64) db.ClaimPendingJudgeAttemptsRow {
	return db.ClaimPendingJudgeAttemptsRow{
		ID: id, SubmissionID: 19, Slug: "cpp17", SourceCode: "private code", CreatedAt: timestamptz(time.Unix(100, 0)),
		LanguageTimeMs: 2000, LanguageMemoryKb: 524288, TimeLimitMs: 500, MemoryLimitKb: 65536,
		TestCaseSetID: 10, StorageKey: "cases/10.zip", CaseCount: 2, ChecksumSha256: strings.Repeat("a", 64),
	}
}

func TestDispatchFormalRequestCarriesSnapshotAndTrace(t *testing.T) {
	store := &dispatchStoreStub{attempts: []db.ClaimPendingJudgeAttemptsRow{dispatchAttempt(42)}}
	queue := &dispatchQueue{}
	metrics := &dispatchMetrics{}
	span := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(t.Context(), span)
	worker := NewTaskDispatcher(TaskDispatcherOptions{Store: store, Queue: queue, Metrics: metrics})
	count, err := worker.DispatchPending(ctx, 0)
	if err != nil || count != 1 || len(queue.events) != 1 || len(store.dispatched) != 1 || store.dispatched[0] != 42 {
		t.Fatalf("dispatch count=%d events=%d acknowledged=%v err=%v", count, len(queue.events), store.dispatched, err)
	}
	event := queue.events[0]
	if event.AttemptID != "42" || event.SubmissionID != 19 || event.LanguageSlug != "cpp17" || event.SourceCode != "private code" ||
		event.TestcaseSet.ID != 10 || event.TestcaseSet.CaseCount != 2 || event.TestcaseSet.TimeLimitMS != 500 || event.TestcaseSet.MemoryKB != 65536 ||
		event.TimeoutMS != 2000 || event.MemoryKB != 524288 || event.TraceID != span.TraceID().String() || event.TraceContext.Empty() {
		t.Fatal("formal event missing identity, immutable inputs, language fallback or trace")
	}
	if len(metrics.results) != 1 || metrics.results[0] != "success" || len(metrics.sizes) != 1 || metrics.sizes[0] <= 0 {
		t.Fatalf("dispatch metrics = %+v", metrics)
	}
}
