package submission

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"
	"unicode/utf8"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/judge"
	"SOJ/internal/queue"

	"github.com/redis/go-redis/v9"
)

const (
	defaultRunShortWait       = 3 * time.Second
	defaultRunTimeout         = 2 * time.Minute
	defaultRunResultTTL       = 10 * time.Minute
	defaultRunParallelism     = 1
	defaultRunPerUser         = 2
	defaultRunFinalizeTimeout = 5 * time.Second
	defaultRunStdinMaxBytes   = 64 << 10
	runAwaitPollInterval      = 25 * time.Millisecond
)

type runLanguageStore interface {
	GetLanguage(context.Context, int64) (LanguageRecord, error)
}

type runProblemReader interface {
	ValidateRunProblem(context.Context, auth.Actor, int64) error
}

// RunService admits both inline and queued runs to the same Redis namespace.
// Only admission needs the language catalog and optional problem lookup.
type RunService struct {
	store        runLanguageStore
	problems     runProblemReader
	runs         runRedis
	runner       runExecutor
	streamMaxLen int64
	runWait      time.Duration
	runTimeout   time.Duration
	resultTTL    time.Duration
	maxStdin     int
	maxPerUser   int

	// Inline jobs outlive the admitting HTTP request. Close cancels the service
	// context and drains the jobs before the app closes its Redis client.
	runCtx    context.Context
	runCancel context.CancelFunc
	runSlots  chan struct{}
	runMu     sync.Mutex
	runWG     sync.WaitGroup
	runClose  sync.Once
	runDone   chan struct{}
}

type RunServiceOptions struct {
	Store         runLanguageStore
	ProblemReader runProblemReader
	Redis         *redis.Client
	Stream        string
	StreamMaxLen  int64
	// A nil Runner queues the ID for a judge-agent. Only local mode runs code
	// in the API process.
	Runner         runExecutor
	Context        context.Context
	Parallelism    int
	MaxRunsPerUser int
	MaxStdinBytes  int
	Wait           time.Duration // short wait before returning a pending response
	Timeout        time.Duration // total queue and execution lifetime
	ResultTTL      time.Duration // starts at the first successful result write
}

func NewRunService(options RunServiceOptions) *RunService {
	if options.Wait <= 0 {
		options.Wait = defaultRunShortWait
	}
	if options.Timeout <= 0 {
		options.Timeout = defaultRunTimeout
	}
	if options.ResultTTL <= 0 {
		options.ResultTTL = defaultRunResultTTL
	}
	if options.Parallelism <= 0 {
		options.Parallelism = defaultRunParallelism
	}
	if options.MaxRunsPerUser <= 0 {
		options.MaxRunsPerUser = defaultRunPerUser
	}
	if options.MaxStdinBytes <= 0 {
		options.MaxStdinBytes = defaultRunStdinMaxBytes
	}
	if options.StreamMaxLen <= 0 {
		options.StreamMaxLen = queue.DefaultStreamMaxLen
	}
	if options.Context == nil {
		options.Context = context.Background()
	}
	runCtx, cancel := context.WithCancel(options.Context)
	return &RunService{
		store:        options.Store,
		problems:     options.ProblemReader,
		runs:         runRedis{client: options.Redis, stream: options.Stream},
		runner:       options.Runner,
		streamMaxLen: options.StreamMaxLen,
		runWait:      options.Wait,
		runTimeout:   max(options.Timeout, time.Millisecond),
		resultTTL:    max(options.ResultTTL, time.Millisecond),
		maxStdin:     options.MaxStdinBytes,
		maxPerUser:   options.MaxRunsPerUser,
		runCtx:       runCtx,
		runCancel:    cancel,
		runSlots:     make(chan struct{}, options.Parallelism),
		runDone:      make(chan struct{}),
	}
}

func (s *RunService) CreateRun(ctx context.Context, actor auth.Actor, input CreateRunInput) (CreateRunOutput, error) {
	if !actor.Authenticated() {
		return CreateRunOutput{}, apperror.Unauthorized("auth_required", "authentication required")
	}
	if len(input.Source) == 0 {
		return CreateRunOutput{}, apperror.BadRequest("source_required", "source is required")
	}
	if len(input.Source) > maxSubmissionSourceBytes {
		return CreateRunOutput{}, apperror.Unprocessable("run.source_too_large", "source exceeds the maximum allowed size")
	}
	if !utf8.Valid(input.Source) || bytes.IndexByte(input.Source, 0) >= 0 {
		return CreateRunOutput{}, apperror.BadRequest("invalid_source", "source must be UTF-8 text without NUL")
	}
	if len(input.Stdin) > s.maxStdin {
		return CreateRunOutput{}, apperror.Unprocessable("run.stdin_too_large", "stdin exceeds the maximum allowed size")
	}
	if input.LanguageID <= 0 || (input.ProblemID != nil && *input.ProblemID <= 0) {
		return CreateRunOutput{}, apperror.BadRequest("invalid_request", "language and problem IDs must be positive")
	}
	if s.runCtx.Err() != nil {
		return CreateRunOutput{}, apperror.ServiceUnavailable("run execution is shutting down")
	}
	if s.store == nil || (input.ProblemID != nil && s.problems == nil) {
		return CreateRunOutput{}, apperror.ServiceUnavailable("run catalog unavailable")
	}
	if input.ProblemID != nil {
		if err := s.problems.ValidateRunProblem(ctx, actor, *input.ProblemID); err != nil {
			return CreateRunOutput{}, err
		}
	}
	language, err := s.store.GetLanguage(ctx, input.LanguageID)
	if err != nil {
		return CreateRunOutput{}, err
	}
	if err := requireLanguageEnabled(language); err != nil {
		return CreateRunOutput{}, err
	}
	if !catalogSlug.MatchString(language.Slug) || language.TimeLimit < time.Millisecond || language.TimeLimit.Milliseconds() > math.MaxInt32 ||
		language.MemoryKB <= 0 || language.MemoryKB > math.MaxInt32 {
		return CreateRunOutput{}, apperror.ServiceUnavailable("invalid run language configuration")
	}

	if s.runner != nil {
		if err := s.reserveExecution(); err != nil {
			return CreateRunOutput{}, err
		}
	}
	run, err := s.admit(ctx, actor.UserID, input, language)
	if err != nil {
		if s.runner != nil {
			s.releaseExecution()
		}
		return CreateRunOutput{}, err
	}
	if s.runner != nil {
		// The caller may reuse both the input and the pending response while
		// the background execution still owns its admission snapshot.
		execution := run
		if run.ProblemID != nil {
			execution.ProblemID = new(*run.ProblemID)
		}
		go s.completeRunAsync(execution)
	}
	return s.awaitRun(ctx, run)
}

func (s *RunService) GetRun(ctx context.Context, actor auth.Actor, id int64) (RunRecord, error) {
	if !actor.Authenticated() {
		return RunRecord{}, apperror.Unauthorized("auth_required", "authentication required")
	}
	record, err := s.runs.get(ctx, id)
	if err != nil {
		return RunRecord{}, err
	}
	if actor.UserID != record.UserID && !canInspectSubmissions(actor) {
		return RunRecord{}, apperror.Forbidden("run.not_allowed", "run access denied")
	}
	return record, nil
}

func (s *RunService) CompleteRun(ctx context.Context, runID int64, result judge.Result) (RunRecord, error) {
	current, err := s.runs.get(ctx, runID)
	if err != nil || terminalStatus(current.Status) {
		return current, err
	}
	return s.runs.finish(ctx, current, result)
}

// The wait budget includes Redis reads. End of the short wait returns the last
// known state; cancellation of the HTTP request always reaches the caller.
func (s *RunService) awaitRun(ctx context.Context, run RunRecord) (CreateRunOutput, error) {
	budget, cancel := context.WithTimeout(ctx, s.runWait)
	defer cancel()
	ticker := time.NewTicker(runAwaitPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-budget.Done():
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return CreateRunOutput{}, ctx.Err()
		}
		if budget.Err() != nil {
			return CreateRunOutput{Run: run}, nil
		}
		current, err := s.runs.get(budget, run.ID)
		if ctx.Err() != nil {
			return CreateRunOutput{}, ctx.Err()
		}
		if err != nil {
			if budget.Err() != nil && errors.Is(err, budget.Err()) {
				return CreateRunOutput{Run: run}, nil
			}
			return CreateRunOutput{}, err
		}
		if terminalStatus(current.Status) {
			return CreateRunOutput{Run: current}, nil
		}
		run = current
	}
}

func (s *RunService) completeRunAsync(run RunRecord) {
	defer s.releaseExecution()
	result, err := executeRun(s.runCtx, s.runs, run, s.runner)
	if err != nil && s.runCtx.Err() != nil && errors.Is(err, s.runCtx.Err()) {
		result = judge.Result{Verdict: judge.VerdictSystemError, ErrorMessage: s.runCtx.Err().Error()}
		err = nil
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), defaultRunFinalizeTimeout)
		defer cancel()
		_, err = s.runs.finish(ctx, run, result)
	}
	if err != nil && !errors.Is(err, errRunNotFound) {
		slog.Error("inline run storage failed", "run_id", run.ID)
	}
}

// Close prevents a new reservation from racing with Wait. Queued jobs are
// independent of the API lifecycle and need no draining.
func (s *RunService) Close(ctx context.Context) error {
	s.runClose.Do(func() {
		s.runMu.Lock()
		s.runCancel()
		s.runMu.Unlock()
		go func() {
			s.runWG.Wait()
			close(s.runDone)
		}()
	})
	select {
	case <-s.runDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *RunService) reserveExecution() error {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.runCtx.Err() != nil {
		return apperror.ServiceUnavailable("run execution is shutting down")
	}
	select {
	case s.runSlots <- struct{}{}:
		s.runWG.Add(1)
		return nil
	default:
		return apperror.ServiceUnavailable("run execution capacity exhausted")
	}
}

func (s *RunService) releaseExecution() {
	<-s.runSlots
	s.runWG.Done()
}
