package submission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	judgeevents "SOJ/internal/judge/events"
	"SOJ/internal/postgres/db"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type taskDispatchStore interface {
	ClaimPendingJudgeAttempts(context.Context, int32) ([]db.ClaimPendingJudgeAttemptsRow, error)
	MarkJudgeAttemptDispatched(context.Context, int64, int16, string) error
	RetryJudgeAttemptDispatch(context.Context, int64, int16, string, time.Time, dispatchFailure) error
}

type taskDispatchMetrics interface {
	RecordJudgeTaskDispatch(result string)
	RecordJudgeRequestPayloadSize(bytes int)
}

type TaskDispatcher struct {
	store   taskDispatchStore
	queue   taskPublisher
	metrics taskDispatchMetrics
	now     func() time.Time
	backoff func(int32) time.Duration
}

type TaskDispatcherOptions struct {
	Store   taskDispatchStore
	Queue   taskPublisher
	Metrics taskDispatchMetrics
	Now     func() time.Time
	Backoff func(int32) time.Duration
}

func NewTaskDispatcher(options TaskDispatcherOptions) *TaskDispatcher {
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Backoff == nil {
		options.Backoff = defaultJudgeTaskBackoff
	}
	return &TaskDispatcher{
		store: options.Store, queue: options.Queue, metrics: options.Metrics,
		now: options.Now, backoff: options.Backoff,
	}
}

// The claim is committed before publishing. Handle every claimed row even if
// one fails. A persisted retry is recoverable and must not stop the worker.
func (d *TaskDispatcher) DispatchPending(ctx context.Context, limit int32) (int, error) {
	if limit <= 0 {
		limit = 16
	}
	attempts, err := d.store.ClaimPendingJudgeAttempts(ctx, limit)
	if err != nil {
		return 0, err
	}
	dispatched := 0
	var failures []error
	for _, attempt := range attempts {
		event := submissionRequestEvent(ctx, attempt)
		if failure := d.publish(ctx, event, attempt.ID); failure != nil {
			d.record("error")
			retryAt := d.now().Add(d.backoff(int32(attempt.RetryCount)))
			if err := d.store.RetryJudgeAttemptDispatch(ctx, attempt.ID, attempt.RetryCount, event.TraceID, retryAt, *failure); err != nil {
				failures = append(failures, fmt.Errorf("schedule retry for attempt %d: %w", attempt.ID, err))
			}
			continue
		}
		if err := d.store.MarkJudgeAttemptDispatched(ctx, attempt.ID, attempt.RetryCount, event.TraceID); err != nil {
			d.record("error")
			failures = append(failures, fmt.Errorf("record dispatch for attempt %d: %w", attempt.ID, err))
			continue
		}
		d.record("success")
		dispatched++
	}
	return dispatched, errors.Join(failures...)
}

type dispatchFailure struct {
	reason    string
	uncertain bool
}

// Transport errors may quote the request, which includes private source. Use
// only fixed operational summaries for durable diagnostics and logs.
func (d *TaskDispatcher) publish(ctx context.Context, event judgeevents.RequestEvent, id int64) *dispatchFailure {
	if err := event.Validate(); err != nil {
		return &dispatchFailure{reason: "invalid judge request"}
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return &dispatchFailure{reason: "judge request encoding failed"}
	}
	if d.metrics != nil {
		d.metrics.RecordJudgeRequestPayloadSize(len(payload))
	}
	if _, err := d.queue.Publish(ctx, id, payload); err != nil {
		// An XADD timeout may be a lost reply after a successful write.
		return &dispatchFailure{reason: "judge request publish unconfirmed", uncertain: true}
	}
	return nil
}

func submissionRequestEvent(ctx context.Context, attempt db.ClaimPendingJudgeAttemptsRow) judgeevents.RequestEvent {
	id := strconv.FormatInt(attempt.ID, 10)
	traceID, traceContext := traceIdentityFromContext(ctx, "judge-attempt-"+id)
	return judgeevents.RequestEvent{
		ProtocolVersion: judgeevents.RequestEventType,
		EventID:         "judge-request-" + id, AttemptID: id, SubmissionID: attempt.SubmissionID,
		TraceID: traceID, TraceContext: traceContext, SourceCode: attempt.SourceCode,
		LanguageSlug: attempt.Slug, TimeoutMS: int64(attempt.LanguageTimeMs), MemoryKB: int64(attempt.LanguageMemoryKb),
		TestcaseSet: judgeevents.TestcaseSetRef{
			ID: attempt.TestCaseSetID, StorageKey: attempt.StorageKey, ChecksumSHA256: attempt.ChecksumSha256,
			CaseCount: attempt.CaseCount, TimeLimitMS: int64(attempt.TimeLimitMs), MemoryKB: int64(attempt.MemoryLimitKb),
		},
		CreatedAt: attempt.CreatedAt.Time,
	}
}

func (d *TaskDispatcher) record(result string) {
	if d.metrics != nil {
		d.metrics.RecordJudgeTaskDispatch(result)
	}
}

func traceIdentityFromContext(ctx context.Context, fallback string) (string, judgeevents.TraceContext) {
	spanContext := trace.SpanContextFromContext(ctx)
	if !spanContext.IsValid() {
		return fallback, judgeevents.TraceContext{}
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	return spanContext.TraceID().String(), judgeevents.TraceContext{
		Traceparent: carrier.Get("traceparent"), Tracestate: carrier.Get("tracestate"),
	}
}

func defaultJudgeTaskBackoff(retries int32) time.Duration {
	schedule := [...]time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute}
	return schedule[min(max(0, int(retries)), len(schedule)-1)]
}
