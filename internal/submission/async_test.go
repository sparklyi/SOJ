package submission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"SOJ/internal/judge"
	judgeevents "SOJ/internal/judge/events"
	"SOJ/internal/judgecore"
	"SOJ/internal/problem"
	"SOJ/internal/queue"

	"go.opentelemetry.io/otel/trace"
)

func TestFakeAsyncAgentPublishesResultBeforeRequestAck(t *testing.T) {
	ctx := context.Background()
	request := judgeevents.RequestEvent{
		EventID:      "evt-request-1",
		AttemptID:    "attempt-1",
		TraceID:      "trace-1",
		SubmissionID: 9,
		LanguageSlug: "go",
		SourceCode:   "package main",
		TestcaseSet:  testRequestTestcaseSet(),
		TimeoutMS:    1000,
		CreatedAt:    time.Unix(100, 0).UTC(),
	}
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	resultQueue := &recordingResultPublisher{}
	agent := NewFakeAsyncAgent(FakeAsyncAgentOptions{
		Judge:           judge.NewFakeEngine(judge.Result{Verdict: judge.VerdictMemoryLimitExceeded, JudgedAt: time.Unix(101, 0).UTC()}),
		ResultPublisher: resultQueue,
	})
	requestQueue := &asyncAcker{}
	events := []string{}
	requestQueue.events = &events
	resultQueue.events = &events

	if err := agent.ProcessRequestMessage(ctx, queue.Message{ID: "1-0", TaskID: 7, Payload: payload}, requestQueue); err != nil {
		t.Fatalf("ProcessRequestMessage returned error: %v", err)
	}
	if len(events) != 2 || events[0] != "publish_result" || events[1] != "ack" {
		t.Fatalf("events = %v", events)
	}
	if len(resultQueue.eventsPayloads) != 1 {
		t.Fatalf("result payload count = %d", len(resultQueue.eventsPayloads))
	}
	var result judgeevents.ResultEvent
	if err := json.Unmarshal(resultQueue.eventsPayloads[0], &result); err != nil {
		t.Fatalf("decode result event: %v", err)
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("result validation failed: %v", err)
	}
	if len(result.Result.Cases) != int(request.TestcaseSet.CaseCount) || result.Result.Cases[0].Verdict != result.Status {
		t.Fatal("simulated verdict lacks matching case evidence")
	}
	if result.RequestEventID != request.EventID || result.AttemptID != request.AttemptID || result.Status != judge.VerdictMemoryLimit {
		t.Fatalf("result = %+v", result)
	}
}

func TestFakeAsyncAgentResultClockAndPublishFailure(t *testing.T) {
	ctx := context.Background()
	request := judgeevents.RequestEvent{
		EventID:      "evt-request-clock",
		AttemptID:    "attempt-clock",
		TraceID:      "trace-clock",
		SubmissionID: 9,
		LanguageSlug: "go",
		SourceCode:   "package main",
		TestcaseSet:  testRequestTestcaseSet(),
		TimeoutMS:    1000,
		CreatedAt:    time.Unix(100, 0).UTC(),
	}
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	clockNow := time.Unix(200, 0).UTC()
	explicitJudgedAt := time.Unix(150, 0).UTC()

	t.Run("missing judgment time uses injected clock", func(t *testing.T) {
		resultQueue := &recordingResultPublisher{}
		events := []string{}
		requestQueue := &asyncAcker{events: &events}
		resultQueue.events = &events

		agent := NewFakeAsyncAgent(FakeAsyncAgentOptions{
			Judge: &contextCapturingEngine{result: judge.Result{Verdict: judge.VerdictMemoryLimitExceeded}},

			ResultPublisher: resultQueue,
			Now:             func() time.Time { return clockNow },
		})

		if err := agent.ProcessRequestMessage(ctx, queue.Message{ID: "1-0", TaskID: 7, Payload: payload}, requestQueue); err != nil {
			t.Fatalf("ProcessRequestMessage returned error: %v", err)
		}
		if len(events) != 2 || events[0] != "publish_result" || events[1] != "ack" {
			t.Fatalf("events = %v, want [publish_result ack]", events)
		}
		var result judgeevents.ResultEvent
		if err := json.Unmarshal(resultQueue.eventsPayloads[0], &result); err != nil {
			t.Fatalf("decode result event: %v", err)
		}
		if !result.JudgedAt.Equal(clockNow) || !result.Result.JudgedAt.Equal(clockNow) {
			t.Fatalf("judged_at = %v / %v, want injected clock %v", result.JudgedAt, result.Result.JudgedAt, clockNow)
		}
		if result.Status != judge.VerdictMemoryLimit || result.Result.Verdict != judge.VerdictMemoryLimit {
			t.Fatalf("result verdict = %q / %q, want normalized %q", result.Status, result.Result.Verdict, judge.VerdictMemoryLimit)
		}
	})

	t.Run("existing judgment time is preserved", func(t *testing.T) {
		resultQueue := &recordingResultPublisher{}
		events := []string{}
		requestQueue := &asyncAcker{events: &events}
		resultQueue.events = &events

		agent := NewFakeAsyncAgent(FakeAsyncAgentOptions{
			Judge: &contextCapturingEngine{result: judge.Result{Verdict: judge.VerdictAccepted, JudgedAt: explicitJudgedAt}},

			ResultPublisher: resultQueue,
			Now:             func() time.Time { return clockNow },
		})

		if err := agent.ProcessRequestMessage(ctx, queue.Message{ID: "1-0", TaskID: 7, Payload: payload}, requestQueue); err != nil {
			t.Fatalf("ProcessRequestMessage returned error: %v", err)
		}
		if len(events) != 2 || events[0] != "publish_result" || events[1] != "ack" {
			t.Fatalf("events = %v, want [publish_result ack]", events)
		}
		var result judgeevents.ResultEvent
		if err := json.Unmarshal(resultQueue.eventsPayloads[0], &result); err != nil {
			t.Fatalf("decode result event: %v", err)
		}
		if !result.JudgedAt.Equal(explicitJudgedAt) || !result.Result.JudgedAt.Equal(explicitJudgedAt) {
			t.Fatalf("judged_at = %v / %v, want preserved %v", result.JudgedAt, result.Result.JudgedAt, explicitJudgedAt)
		}
	})

	t.Run("publisher error is returned without acknowledging request", func(t *testing.T) {
		publishErr := errors.New("result stream unavailable")
		resultQueue := &recordingResultPublisher{err: publishErr}
		events := []string{}
		requestQueue := &asyncAcker{events: &events}
		resultQueue.events = &events

		agent := NewFakeAsyncAgent(FakeAsyncAgentOptions{
			Judge: &contextCapturingEngine{result: judge.Result{Verdict: judge.VerdictAccepted}},

			ResultPublisher: resultQueue,
			Now:             func() time.Time { return clockNow },
		})

		err := agent.ProcessRequestMessage(ctx, queue.Message{ID: "1-0", TaskID: 7, Payload: payload}, requestQueue)
		if !errors.Is(err, publishErr) {
			t.Fatalf("ProcessRequestMessage error = %v, want %v", err, publishErr)
		}
		if len(requestQueue.acked) != 0 {
			t.Fatalf("acked = %v, want no acknowledgment on publish error", requestQueue.acked)
		}
		if len(events) != 0 {
			t.Fatalf("events = %v, want empty on publish error", events)
		}
	})
}

func TestFakeAsyncAgentPropagatesRequestTraceContextToJudgeAndResult(t *testing.T) {
	ctx := context.Background()
	request := judgeevents.RequestEvent{
		EventID:      "evt-request-1",
		AttemptID:    "attempt-1",
		TraceID:      "4bf92f3577b34da6a3ce929d0e0e4736",
		TraceContext: judgeevents.TraceContext{Traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
		SubmissionID: 9,
		LanguageSlug: "go",
		SourceCode:   "package main",
		TestcaseSet:  testRequestTestcaseSet(),
		TimeoutMS:    1000,
		CreatedAt:    time.Unix(100, 0).UTC(),
	}
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	engine := &contextCapturingEngine{result: judge.Result{Verdict: judge.VerdictAccepted, JudgedAt: time.Unix(101, 0).UTC()}}
	resultQueue := &recordingResultPublisher{}
	agent := NewFakeAsyncAgent(FakeAsyncAgentOptions{
		Judge:           engine,
		ResultPublisher: resultQueue,
	})

	if err := agent.ProcessRequestMessage(ctx, queue.Message{ID: "1-0", TaskID: 7, Payload: payload}, &asyncAcker{}); err != nil {
		t.Fatalf("ProcessRequestMessage returned error: %v", err)
	}
	if !engine.spanContext.IsValid() || engine.spanContext.TraceID().String() != request.TraceID {
		t.Fatalf("judge span context = %s, want request trace", engine.spanContext.TraceID().String())
	}
	var result judgeevents.ResultEvent
	if err := json.Unmarshal(resultQueue.eventsPayloads[0], &result); err != nil {
		t.Fatalf("decode result event: %v", err)
	}
	if result.TraceID != request.TraceID || result.TraceContext != request.TraceContext {
		t.Fatalf("result trace fields = trace_id %q context %+v", result.TraceID, result.TraceContext)
	}
}

func TestCoreAsyncAgentRunsJudgeCoreCasesAndPublishesResult(t *testing.T) {
	ctx := context.Background()
	source := `package main
import "fmt"
func main() { var a, b int; fmt.Scan(&a, &b); fmt.Println(a + b) }
`
	request := judgeevents.RequestEvent{
		EventID:      "evt-request-core",
		AttemptID:    "attempt-core",
		TraceID:      "trace-core",
		SubmissionID: 9,
		LanguageSlug: "go",
		SourceCode:   source,
		TestcaseSet:  testRequestTestcaseSet(),
		TimeoutMS:    5000,
		MemoryKB:     262144,
		CreatedAt:    time.Unix(100, 0).UTC(),
	}
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	resultQueue := &recordingResultPublisher{}
	agent := NewCoreAsyncAgent(CoreAsyncAgentOptions{
		Core:            judgecore.New(judgecore.Options{}),
		Languages:       testCatalog(t),
		TestcaseLoader:  asyncTestcaseLoader{cases: []problem.Testcase{{InputKey: "1 2\n", OutputKey: "3\n", TimeLimit: 5 * time.Second, MemoryKB: 262144}}},
		ResultPublisher: resultQueue,
		Now:             func() time.Time { return time.Unix(101, 0).UTC() },
	})
	requestQueue := &asyncAcker{}
	events := []string{}
	requestQueue.events = &events
	resultQueue.events = &events

	if err := agent.ProcessRequestMessage(ctx, queue.Message{ID: "1-0", TaskID: 7, Payload: payload}, requestQueue); err != nil {
		t.Fatalf("ProcessRequestMessage returned error: %v", err)
	}
	if len(events) != 2 || events[0] != "publish_result" || events[1] != "ack" {
		t.Fatalf("events = %v", events)
	}
	if len(resultQueue.eventsPayloads) != 1 {
		t.Fatalf("result payload count = %d", len(resultQueue.eventsPayloads))
	}
	var result judgeevents.ResultEvent
	if err := json.Unmarshal(resultQueue.eventsPayloads[0], &result); err != nil {
		t.Fatalf("decode result event: %v", err)
	}
	if result.Status != judge.VerdictAccepted || result.Result.Verdict != judge.VerdictAccepted {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Result.Cases) != 1 || result.Result.Cases[0].Verdict != judge.VerdictAccepted {
		t.Fatalf("cases = %+v", result.Result.Cases)
	}
	if result.TraceID != "trace-core" || result.Result.Manifest.LanguageRuntime == "" {
		t.Fatalf("missing trace or language runtime: %s / %s", result.TraceID, result.Result.Manifest.LanguageRuntime)
	}
}

func testRequestTestcaseSet() judgeevents.TestcaseSetRef {
	return judgeevents.TestcaseSetRef{
		ID:             3,
		ChecksumSHA256: "cases-hash",
		StorageKey:     "cases.zip",
		CaseCount:      1,
		TimeLimitMS:    5000,
		MemoryKB:       262144,
	}
}

type asyncTestcaseLoader struct {
	cases []problem.Testcase
}

func (l asyncTestcaseLoader) Load(context.Context, judgeevents.TestcaseSetRef) ([]problem.Testcase, error) {
	return append([]problem.Testcase(nil), l.cases...), nil
}

type recordingResultPublisher struct {
	eventsPayloads [][]byte
	events         *[]string
	err            error
}

type contextCapturingEngine struct {
	result      judge.Result
	spanContext trace.SpanContext
}

func (e *contextCapturingEngine) Judge(ctx context.Context, request judge.Request) (judge.Result, error) {
	e.spanContext = trace.SpanFromContext(ctx).SpanContext()
	return e.result, nil
}

func (p *recordingResultPublisher) PublishResult(ctx context.Context, event judgeevents.ResultEvent) (string, error) {
	if p.err != nil {
		return "", p.err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return "", err
	}
	p.eventsPayloads = append(p.eventsPayloads, payload)
	if p.events != nil {
		*p.events = append(*p.events, "publish_result")
	}
	return "result-1-0", nil
}

type asyncAcker struct {
	events *[]string
	acked  []string
}

func (a *asyncAcker) Ack(_ context.Context, id string) error {
	a.acked = append(a.acked, id)
	if a.events != nil {
		*a.events = append(*a.events, "ack")
	}
	return nil
}

func TestFormalResultExcludesPrivateDiagnostics(t *testing.T) {
	const marker = "private test data"
	original := judge.Result{
		Verdict: judge.VerdictWrongAnswer, Stdout: marker, Stderr: marker, ErrorMessage: marker,
		Cases:    []judge.CaseResult{{Index: 1, Verdict: judge.VerdictWrongAnswer, TimeMS: 5, MemoryKB: 9, OutputDiffSummary: marker, CheckerMessage: marker}},
		Manifest: judge.Manifest{LanguageRuntime: "go", Raw: map[string]any{"detail": marker}},
	}
	publisher := &recordingResultPublisher{}
	req := judgeevents.RequestEvent{EventID: "request", AttemptID: "1", TraceID: "trace", SourceCode: marker}
	if err := publishAsyncResult(t.Context(), publisher, req, original, time.Now); err != nil {
		t.Fatal(err)
	}
	if len(publisher.eventsPayloads) != 1 || bytes.Contains(publisher.eventsPayloads[0], []byte(marker)) {
		t.Fatal("private diagnostics reached the results stream")
	}
	if original.Cases[0].CheckerMessage != marker {
		t.Fatal("sanitizing mutated the judge's copy")
	}
	var event judgeevents.ResultEvent
	if err := json.Unmarshal(publisher.eventsPayloads[0], &event); err != nil {
		t.Fatal(err)
	}
	if len(event.Result.Cases) != 1 || event.Result.Cases[0].TimeMS != 5 || event.Result.Cases[0].MemoryKB != 9 || event.Result.Manifest.LanguageRuntime != "go" {
		t.Fatal("missing measurements")
	}
}

func TestResultConsumerRejectsConflictingVerdictsBeforePersistence(t *testing.T) {
	store := &resultConsumerStoreStub{}
	acker := &asyncAcker{}
	payload, err := json.Marshal(judgeevents.ResultEvent{EventID: "result", RequestEventID: "r", AttemptID: "1", TraceID: "trace", Status: judge.VerdictAccepted, Result: judge.Result{Verdict: judge.VerdictWrongAnswer}})
	if err != nil {
		t.Fatal(err)
	}
	err = NewResultConsumer(store).ProcessResultMessage(t.Context(), queue.Message{ID: "1-0", Payload: payload}, acker)
	if !errors.Is(err, ErrInvalidJudgeResult) || store.input.AttemptKey != "" || len(acker.acked) > 0 {
		t.Fatal("conflicting results must not be accepted")
	}
}
