package submission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"SOJ/internal/judge"
	judgeevents "SOJ/internal/judge/events"
	"SOJ/internal/judgecore"
	"SOJ/internal/language"
	"SOJ/internal/problem"
	"SOJ/internal/queue"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type ResultPublisher interface {
	PublishResult(ctx context.Context, event judgeevents.ResultEvent) (string, error)
}

type FakeAsyncAgentOptions struct {
	Judge           judgeRunner
	ResultPublisher ResultPublisher
	Now             func() time.Time
}

type FakeAsyncAgent struct {
	judge           judgeRunner
	resultPublisher ResultPublisher
	now             func() time.Time
}

// CoreJudge judges one submission against its pinned test cases.
type CoreJudge interface {
	Judge(ctx context.Context, request judgecore.Request) (judge.Result, error)
}

type CoreAsyncAgentOptions struct {
	Core CoreJudge
	// Languages resolves the event's slug to the profile the core executes. It is
	// required: an agent that cannot name a language cannot run it.
	Languages       *language.Catalog
	TestcaseLoader  testcaseLoader
	ResultPublisher ResultPublisher
	Now             func() time.Time
}

type CoreAsyncAgent struct {
	core            CoreJudge
	languages       *language.Catalog
	testcaseLoader  testcaseLoader
	resultPublisher ResultPublisher
	now             func() time.Time
}

func NewFakeAsyncAgent(options FakeAsyncAgentOptions) *FakeAsyncAgent {
	now := options.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &FakeAsyncAgent{judge: options.Judge, resultPublisher: options.ResultPublisher, now: now}
}

func NewCoreAsyncAgent(options CoreAsyncAgentOptions) *CoreAsyncAgent {
	now := options.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &CoreAsyncAgent{core: options.Core, languages: options.Languages, testcaseLoader: options.TestcaseLoader, resultPublisher: options.ResultPublisher, now: now}
}

// ErrInvalidJudgeRequest indicates a permanent protocol failure. A transport
// error after execution must leave the request pending for redelivery.
var ErrInvalidJudgeRequest = errors.New("invalid judge request")

func decodeJudgeRequest(payload []byte) (judgeevents.RequestEvent, error) {
	var request judgeevents.RequestEvent
	if err := json.Unmarshal(payload, &request); err != nil {
		return request, fmt.Errorf("%w: malformed JSON", ErrInvalidJudgeRequest)
	}
	if err := request.Validate(); err != nil {
		return request, fmt.Errorf("%w: %w", ErrInvalidJudgeRequest, err)
	}
	if request.TestcaseSet.CaseCount > problem.MaxTestcaseCount {
		return request, fmt.Errorf("%w: too many test cases", ErrInvalidJudgeRequest)
	}
	return request, nil
}

func (a *FakeAsyncAgent) ProcessRequestMessage(ctx context.Context, message queue.Message, requestQueue MessageAcker) error {
	request, err := decodeJudgeRequest(message.Payload)
	if err != nil {
		return err
	}
	ctx = contextWithTraceContext(ctx, request.TraceContext)
	result, err := a.judge.Judge(ctx, judge.Request{
		LanguageSlug: request.LanguageSlug,
		Source:       []byte(request.SourceCode),
		Timeout:      time.Duration(request.TimeoutMS) * time.Millisecond,
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		result = judge.Result{Verdict: judge.VerdictSystemError}
	}
	// The development engine only simulates a verdict. Give it the same
	// evidence shape as the real core so the worker always checks coverage.
	if len(result.Cases) == 0 {
		switch result.Verdict {
		case judge.VerdictCompileError, judge.VerdictCanceled, judge.VerdictSystemError:
		default:
			result.Cases = make([]judge.CaseResult, request.TestcaseSet.CaseCount)
			for i := range result.Cases {
				result.Cases[i] = judge.CaseResult{Index: i + 1, Verdict: result.Verdict}
			}
		}
	}
	if err := publishAsyncResult(ctx, a.resultPublisher, request, result, a.now); err != nil {
		return err
	}
	return requestQueue.Ack(ctx, message.ID)
}

func (a *CoreAsyncAgent) ProcessRequestMessage(ctx context.Context, message queue.Message, requestQueue MessageAcker) error {
	request, err := decodeJudgeRequest(message.Payload)
	if err != nil {
		return err
	}
	ctx = contextWithTraceContext(ctx, request.TraceContext)
	result, err := a.judgeSubmission(ctx, request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A broken archive or sandbox failure must finish this logical attempt.
		// Internal errors may contain private inputs or storage details.
		result = judge.Result{Verdict: judge.VerdictSystemError}
	}
	if err := publishAsyncResult(ctx, a.resultPublisher, request, result, a.now); err != nil {
		return err
	}
	return requestQueue.Ack(ctx, message.ID)
}

func (a *CoreAsyncAgent) judgeSubmission(ctx context.Context, request judgeevents.RequestEvent) (judge.Result, error) {
	if a.testcaseLoader == nil {
		return judge.Result{}, fmt.Errorf("testcase loader is required")
	}
	testcaseSet, err := a.testcaseLoader.Load(ctx, request.TestcaseSet)
	if err != nil {
		return judge.Result{}, err
	}
	cases := make([]judgecore.Case, 0, len(testcaseSet))
	for i, item := range testcaseSet {
		cases = append(cases, judgecore.Case{
			Index:          i + 1,
			Input:          item.InputKey,
			ExpectedOutput: item.OutputKey,
			TimeLimit:      item.TimeLimit,
			MemoryKB:       item.MemoryKB,
		})
	}
	profile, ok := a.languages.Lookup(request.LanguageSlug)
	if !ok {
		return judge.Result{}, fmt.Errorf("language %q is not configured", request.LanguageSlug)
	}
	return a.core.Judge(ctx, judgecore.Request{
		Language: profile,
		Source:   []byte(request.SourceCode),
		Cases:    cases,
		Timeout:  time.Duration(request.TimeoutMS) * time.Millisecond,
		MemoryKB: request.MemoryKB,
	})
}

func publishAsyncResult(ctx context.Context, publisher ResultPublisher, request judgeevents.RequestEvent, result judge.Result, now func() time.Time) error {
	result, err := judgeevents.NormalizeResult(result)
	if err != nil {
		result = judge.Result{Verdict: judge.VerdictSystemError}
	}
	// Formal judging can include hidden inputs, reference answers or runner
	// paths in checker diagnostics. Only publish data the consumer needs.
	result.Stdout, result.Stderr = "", ""
	result.Manifest = judge.Manifest{LanguageRuntime: result.Manifest.LanguageRuntime}
	if result.Verdict == judge.VerdictSystemError {
		result.ErrorMessage = "judge execution failed"
	} else {
		result.ErrorMessage = ""
	}
	for i, c := range result.Cases {
		result.Cases[i] = judge.CaseResult{Index: c.Index, Verdict: c.Verdict, TimeMS: c.TimeMS, MemoryKB: c.MemoryKB}
	}
	judgedAt := result.JudgedAt
	if judgedAt.IsZero() {
		judgedAt = now()
		result.JudgedAt = judgedAt
	}
	_, err = publisher.PublishResult(ctx, judgeevents.ResultEvent{
		ProtocolVersion: judgeevents.ResultEventType,
		EventID:         fmt.Sprintf("%s:result", request.EventID),
		RequestEventID:  request.EventID,
		AttemptID:       request.AttemptID,
		TraceID:         request.TraceID,
		TraceContext:    request.TraceContext,
		Status:          result.Verdict,
		Result:          result,
		JudgedAt:        judgedAt,
	})
	return err
}

type ResultConsumer struct {
	store resultConsumerStore
}

type resultConsumerStore interface {
	CompleteJudgeAttemptResult(ctx context.Context, input CompleteJudgeAttemptResultInput) (bool, error)
}

type CompleteJudgeAttemptResultInput struct {
	AttemptKey string
	TraceID    string
	Result     judge.Result
}

func NewResultConsumer(store resultConsumerStore) *ResultConsumer {
	return &ResultConsumer{store: store}
}

func (c *ResultConsumer) ProcessResultMessage(ctx context.Context, message queue.Message, resultQueue MessageAcker) error {
	var event judgeevents.ResultEvent
	if err := json.Unmarshal(message.Payload, &event); err != nil {
		return fmt.Errorf("%w: malformed JSON", ErrInvalidJudgeResult)
	}
	if err := event.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidJudgeResult, err)
	}
	ctx = contextWithTraceContext(ctx, event.TraceContext)
	result, err := judgeevents.NormalizeResult(event.Result)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidJudgeResult, err)
	}
	status, err := judgeevents.NormalizeVerdict(event.Status)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidJudgeResult, err)
	}
	if result.Verdict != status {
		return fmt.Errorf("%w: verdict does not match status", ErrInvalidJudgeResult)
	}
	if result.JudgedAt.IsZero() {
		result.JudgedAt = event.JudgedAt
	}
	if _, err := c.store.CompleteJudgeAttemptResult(ctx, CompleteJudgeAttemptResultInput{
		AttemptKey: event.AttemptID,
		TraceID:    event.TraceID,
		Result:     result,
	}); err != nil {
		return err
	}
	return resultQueue.Ack(ctx, message.ID)
}

func contextWithTraceContext(ctx context.Context, traceContext judgeevents.TraceContext) context.Context {
	if traceContext.Empty() {
		return ctx
	}
	carrier := propagation.MapCarrier{}
	if traceContext.Traceparent != "" {
		carrier.Set("traceparent", traceContext.Traceparent)
	}
	if traceContext.Tracestate != "" {
		carrier.Set("tracestate", traceContext.Tracestate)
	}
	extracted := propagation.TraceContext{}.Extract(ctx, carrier)
	if !trace.SpanFromContext(extracted).SpanContext().IsValid() {
		return ctx
	}
	return extracted
}
