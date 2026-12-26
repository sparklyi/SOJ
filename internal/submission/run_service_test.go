package submission

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/judge"
)

type runTestLanguages struct {
	language LanguageRecord
}

func (s runTestLanguages) GetLanguage(_ context.Context, id int64) (LanguageRecord, error) {
	if id != s.language.ID {
		return LanguageRecord{}, apperror.NotFound("language.not_found", "language not found")
	}
	return s.language, nil
}

type runTestProblems struct {
	seen []int64
}

func (p *runTestProblems) ValidateRunProblem(_ context.Context, actor auth.Actor, id int64) error {
	p.seen = append(p.seen, id)
	if !actor.Authenticated() || id != 42 {
		return apperror.NotFound("problem.not_ready", "problem is not ready")
	}
	return nil
}

type runTestExecutor func(context.Context, judge.RunRequest) (judge.Result, error)

func (f runTestExecutor) Run(ctx context.Context, request judge.RunRequest) (judge.Result, error) {
	return f(ctx, request)
}

func runTestLanguage() LanguageRecord {
	return LanguageRecord{ID: 71, Slug: "cpp17", Enabled: true, TimeLimit: 1300 * time.Millisecond, MemoryKB: 262144}
}

func runTestInput() CreateRunInput {
	return CreateRunInput{LanguageID: 71, Source: []byte("int main() {}"), Stdin: "21 21\n"}
}

func newTestRunService(t *testing.T, options RunServiceOptions) *RunService {
	t.Helper()
	service := NewRunService(options)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := service.Close(ctx); err != nil {
			t.Errorf("close run service: %v", err)
		}
	})
	return service
}

func requireRunError(t *testing.T, err error, status int, code string) {
	t.Helper()
	appErr, ok := apperror.From(err)
	if !ok || appErr.HTTPStatus != status || appErr.Code != code {
		t.Fatalf("error = %v, want %d %s", err, status, code)
	}
}

func TestRunValidatesAdmissionBeforeWriting(t *testing.T) {
	actor := auth.Actor{UserID: 5}
	for _, tc := range []struct {
		name   string
		edit   func(*CreateRunInput)
		status int
		code   string
	}{
		{"empty source", func(i *CreateRunInput) { i.Source = nil }, 400, "source_required"},
		{"large source", func(i *CreateRunInput) { i.Source = make([]byte, maxSubmissionSourceBytes+1) }, 422, "run.source_too_large"},
		{"invalid UTF-8", func(i *CreateRunInput) { i.Source = []byte{0xff} }, 400, "invalid_source"},
		{"NUL", func(i *CreateRunInput) { i.Source = []byte{'a', 0} }, 400, "invalid_source"},
		{"large stdin", func(i *CreateRunInput) { i.Stdin = strings.Repeat("字", defaultRunStdinMaxBytes/3+1) }, 422, "run.stdin_too_large"},
		{"invalid language ID", func(i *CreateRunInput) { i.LanguageID = 0 }, 400, "invalid_request"},
		{"missing language", func(i *CreateRunInput) { i.LanguageID = 80 }, 404, "language.not_found"},
		{"invalid problem ID", func(i *CreateRunInput) { i.ProblemID = new(int64(-1)) }, 400, "invalid_request"},
		{"unready problem", func(i *CreateRunInput) { i.ProblemID = new(int64(3)) }, 404, "problem.not_ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := runTestInput()
			tc.edit(&input)
			s := newTestRunService(t, RunServiceOptions{Store: runTestLanguages{runTestLanguage()}, ProblemReader: &runTestProblems{}})
			_, err := s.CreateRun(t.Context(), actor, input)
			requireRunError(t, err, tc.status, tc.code)
		})
	}

	language := runTestLanguage()
	language.Enabled = false
	s := newTestRunService(t, RunServiceOptions{Store: runTestLanguages{language}})
	_, err := s.CreateRun(t.Context(), actor, runTestInput())
	requireRunError(t, err, http.StatusConflict, "submission.language_disabled")
	_, err = s.CreateRun(t.Context(), auth.Actor{}, runTestInput())
	requireRunError(t, err, http.StatusUnauthorized, "auth_required")
	_, err = s.GetRun(t.Context(), auth.Actor{}, 1)
	requireRunError(t, err, http.StatusUnauthorized, "auth_required")

	language.Enabled = true
	language.TimeLimit = 0
	s = newTestRunService(t, RunServiceOptions{Store: runTestLanguages{language}})
	_, err = s.CreateRun(t.Context(), actor, runTestInput())
	requireRunError(t, err, http.StatusServiceUnavailable, "service_unavailable")
}

func TestRunAwaitShortBudgetAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := runAwaitPollInterval / 2
		s := newTestRunService(t, RunServiceOptions{Wait: budget})
		started := time.Now()
		pending := RunRecord{ID: 7, Status: StatusQueued}
		out, err := s.awaitRun(t.Context(), pending)
		if err != nil || out.Run != pending || time.Since(started) != budget {
			t.Fatalf("short wait = %+v, %v after %s", out, err, time.Since(started))
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := s.awaitRun(ctx, pending); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled wait = %v", err)
		}
	})
}

func TestRunResultBoundsAndVerdicts(t *testing.T) {
	output := strings.Repeat("x", runOutputMaxBytes-2)
	got := runWithResult(RunRecord{}, judge.Result{
		Verdict: judge.VerdictAccepted, Stdout: output, Stderr: "汉字",
		CompileOutput: strings.Repeat("汉", 2000), ErrorMessage: strings.Repeat("文", 500),
		TimeMS: -1, MemoryKB: 1 << 32,
	})
	if got.Status != StatusOutputLimit || got.Stdout != output || got.Stderr != "" || got.TimeMS != nil || got.MemoryKB != nil {
		t.Fatalf("bounded result = %s, stdout=%d stderr=%d time=%v memory=%v", got.Status, len(got.Stdout), len(got.Stderr), got.TimeMS, got.MemoryKB)
	}
	if !utf8.ValidString(got.CompileOutput) || len(got.CompileOutput) != 4095 || got.ErrorMessage == nil || !utf8.ValidString(*got.ErrorMessage) || len(*got.ErrorMessage) != 498 {
		t.Fatal("diagnostics should end on UTF-8 boundaries within the byte budget")
	}
	for verdict, status := range map[judge.Verdict]string{
		judge.VerdictAccepted: StatusAccepted, judge.VerdictCompileError: StatusCompileErr,
		judge.VerdictRuntimeError: StatusRuntimeErr, judge.VerdictTimeLimitExceeded: StatusTimeLimit,
		judge.VerdictMemoryLimitExceeded: StatusMemoryLimit, judge.VerdictOutputLimit: StatusOutputLimit,
		judge.VerdictSystemError: StatusSystemErr, "": StatusSystemErr,
	} {
		result := runWithResult(RunRecord{}, judge.Result{Verdict: verdict})
		if result.Status != status || result.FinishedAt == nil || !result.FinishedAt.Equal(result.UpdatedAt) {
			t.Errorf("verdict %q => %+v", verdict, result)
		}
	}
}

func TestRunInlineOutlivesRequestButDrainsOnShutdown(t *testing.T) {
	opts := runRedisOptions(t)
	opts.Wait = time.Minute
	entered := make(chan context.Context, 1)
	release := make(chan struct{})
	opts.Runner = runTestExecutor(func(ctx context.Context, request judge.RunRequest) (judge.Result, error) {
		if request.LanguageSlug != "cpp17" || request.Stdin != runTestInput().Stdin || string(request.Source) != string(runTestInput().Source) {
			t.Error("inline request did not match admitted input")
		}
		entered <- ctx
		select {
		case <-release:
			return judge.Result{Verdict: judge.VerdictAccepted, Stdout: "42\n"}, nil
		case <-ctx.Done():
			return judge.Result{}, ctx.Err()
		}
	})
	s := newTestRunService(t, opts)
	actor := auth.Actor{UserID: 5}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	response := make(chan error, 1)
	go func() {
		_, err := s.CreateRun(ctx, actor, runTestInput())
		response <- err
	}()
	var execCtx context.Context
	select {
	case execCtx = <-entered:
	case err := <-response:
		t.Fatalf("request ended before execution: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("inline executor never started")
	}
	cancel()
	select {
	case err := <-response:
		if !errors.Is(err, context.Canceled) || execCtx.Err() != nil {
			t.Fatalf("cancel: response=%v execution=%v", err, execCtx.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client waited for inline execution after cancellation")
	}
	ids, err := opts.Redis.ZRange(t.Context(), s.runs.slots(actor.UserID), 0, -1).Result()
	if err != nil || len(ids) != 1 {
		t.Fatalf("active inline runs = %v, %v", ids, err)
	}
	id, err := strconv.ParseInt(ids[0], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := opts.Redis.Exists(t.Context(), opts.Stream).Result(); err != nil || n != 0 {
		t.Fatal("inline run enqueued a message")
	}
	if current, err := s.GetRun(t.Context(), actor, id); err != nil || current.Status != StatusRunning {
		t.Fatalf("pending inline state = %+v, %v", current, err)
	}
	close(release)
	s.runWG.Wait()
	got, err := s.GetRun(t.Context(), actor, id)
	if err != nil || got.Status != StatusAccepted || got.Stdout != "42\n" {
		t.Fatalf("inline result = %+v, %v", got, err)
	}
	if next := createRedisRun(t, s, actor.UserID); next.Status != StatusAccepted {
		t.Fatalf("short wait did not return the completed run: %+v", next)
	}
}

func TestRunInlineCapacitySharedLimitAndClose(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	queued := newTestRunService(t, opts)
	createRedisRun(t, queued, 5)
	opts.Parallelism = 1
	started := make(chan struct{})
	opts.Runner = runTestExecutor(func(ctx context.Context, _ judge.RunRequest) (judge.Result, error) {
		close(started)
		<-ctx.Done()
		return judge.Result{}, ctx.Err()
	})
	inline := newTestRunService(t, opts)
	_, err := inline.CreateRun(ctx, auth.Actor{UserID: 5}, runTestInput())
	requireRunError(t, err, http.StatusTooManyRequests, "run.user_limit_exceeded")
	// Refusal by Redis must return the only local slot.
	run := createRedisRun(t, inline, 6)
	if run.Status != StatusRunning {
		t.Fatalf("inline status = %s", run.Status)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not start")
	}
	_, err = inline.CreateRun(ctx, auth.Actor{UserID: 7}, runTestInput())
	requireRunError(t, err, http.StatusServiceUnavailable, "service_unavailable")
	_, err = queued.CreateRun(ctx, auth.Actor{UserID: 6}, runTestInput())
	requireRunError(t, err, http.StatusTooManyRequests, "run.user_limit_exceeded")
	shutdown, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := inline.Close(shutdown); err != nil {
		t.Fatal(err)
	}
	got, err := queued.GetRun(ctx, auth.Actor{UserID: 6}, run.ID)
	if err != nil || got.Status != StatusSystemErr || got.ErrorMessage == nil || *got.ErrorMessage != context.Canceled.Error() {
		t.Fatalf("shutdown result = %+v, %v", got, err)
	}
	_, err = inline.CreateRun(ctx, auth.Actor{UserID: 7}, runTestInput())
	requireRunError(t, err, http.StatusServiceUnavailable, "service_unavailable")
	createRedisRun(t, queued, 6)
}

func TestRunInlineOwnsAdmissionSnapshot(t *testing.T) {
	opts := runRedisOptions(t)
	release := make(chan struct{})
	opts.Runner = runTestExecutor(func(ctx context.Context, request judge.RunRequest) (judge.Result, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return judge.Result{}, ctx.Err()
		}
		if string(request.Source) != string(runTestInput().Source) {
			t.Error("executor saw caller's mutation")
		}
		return judge.Result{Verdict: judge.VerdictAccepted}, nil
	})
	s := newTestRunService(t, opts)
	input := runTestInput()
	input.ProblemID = int64Ptr(42)
	actor := auth.Actor{UserID: 5}
	out, err := s.CreateRun(t.Context(), actor, input)
	if err != nil || out.Run.ProblemID == nil || out.Run.Status != StatusRunning {
		t.Fatalf("inline admission: %+v, %v", out, err)
	}
	input.Source[0] = '!'
	*input.ProblemID = 11
	*out.Run.ProblemID = 12
	close(release)
	s.runWG.Wait()
	got, err := s.GetRun(t.Context(), actor, out.Run.ID)
	if err != nil || got.Status != StatusAccepted || got.ProblemID == nil || *got.ProblemID != 42 {
		t.Fatalf("caller mutation changed persisted run: %+v, %v", got, err)
	}
}
