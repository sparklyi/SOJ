package app

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"SOJ/internal/config"
	"SOJ/internal/httpapi"
	"SOJ/internal/judge"
	judgeevents "SOJ/internal/judge/events"
	"SOJ/internal/judgecore"
	"SOJ/internal/judgecore/sandbox"
	"SOJ/internal/language"
	"SOJ/internal/observability"
	"SOJ/internal/queue"
	"SOJ/internal/storage"
	"SOJ/internal/submission"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func RunJudgeAgent(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("soj-judge-agent", flag.ContinueOnError)
	fs.SetOutput(stdout)
	configFlags := config.RegisterFlags(fs)
	healthAddr := fs.String("health-addr", "", "judge agent health HTTP listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if configFlags.Print {
		return config.Print(stdout, configFlags.File)
	}

	cfg, err := config.Load(config.Options{Role: config.RoleJudgeAgent, File: configFlags.File})
	if err != nil {
		return err
	}
	if *healthAddr != "" {
		cfg.Agent.HealthAddr = *healthAddr
	}
	sandboxBackend, err := sandbox.SelectBackend(cfg.Env, cfg.Judge.SandboxBackend, cfg.Judge.Endpoint)
	if err != nil {
		return err
	}
	catalog, err := loadLanguages(cfg)
	if err != nil {
		return err
	}
	logger := observability.NewLogger(cfg.Log.Level, stdout)
	tracing, err := setupProcessTracing(ctx, cfg, "soj-judge-agent")
	if err != nil {
		return err
	}
	defer shutdownProcessTracing(ctx, cfg.Worker.ShutdownTimeout, logger, tracing)
	metrics := observability.NewMetrics("soj-judge-agent")

	redisClient := redis.NewClient(&redis.Options{Addr: cfg.Redis.Addr})
	defer func() {
		_ = redisClient.Close()
	}()

	agentStreams, err := parseJudgeAgentStreams(cfg.Redis.AgentStreams)
	if err != nil {
		return err
	}
	requestQueues := judgeAgentRequestQueues(redisClient, cfg, agentStreams)
	if len(requestQueues) == 0 {
		return fmt.Errorf("redis.agent_streams=%q leaves the agent with no stream to consume", cfg.Redis.AgentStreams)
	}
	var resultQueue queue.TaskQueue
	var objectStore storage.ObjectStorage
	if agentStreams.submissions {
		objectStore, err = newJudgeAgentObjectStorage(cfg.Storage)
		if err != nil {
			return err
		}
		resultQueue = queue.NewRedisStreamQueue(redisClient, queue.RedisStreamConfig{
			Stream:     cfg.Redis.ResultStream,
			Group:      cfg.Redis.ResultGroup,
			Consumer:   judgeAgentConsumerName(),
			StartID:    "0",
			MaxLen:     cfg.Redis.StreamMaxLen,
			DeadMaxLen: cfg.Redis.DeadStreamMaxLen,
		})
		if err := resultQueue.Ensure(ctx); err != nil {
			return err
		}
	}
	for _, stream := range requestQueues {
		if err := stream.Queue.Ensure(ctx); err != nil {
			return err
		}
	}

	languageSlots, err := parseJudgeAgentLanguageSlots(cfg.Judge.LanguageSlots)
	if err != nil {
		return err
	}
	slotLimiter := newJudgeAgentSlotLimiter(cfg.Judge.Parallelism, languageSlots)

	agent, runner, sandboxReady, err := newJudgeAgentProcessor(ctx, sandboxBackend, cfg, catalog, objectStore, metrics, logger, queueResultPublisher{queue: resultQueue})
	if err != nil {
		return err
	}

	readiness := newJudgeAgentReadiness(requestQueues, resultQueue, objectStore, sandboxReady, metrics)
	router := httpapi.NewRouter(httpapi.RouterOptions{
		Metrics:        metrics,
		ReadyCheck:     readiness.Check,
		TracingEnabled: tracing.Enabled(),
		TracingService: tracing.ServiceName(),
	})
	server := &http.Server{
		Addr:         cfg.Agent.HealthAddr,
		Handler:      router,
		ReadTimeout:  cfg.HTTP.ReadTimeout,
		WriteTimeout: cfg.HTTP.WriteTimeout,
	}

	logger.InfoContext(ctx, "starting soj judge agent", "health_addr", cfg.Agent.HealthAddr, "request_streams", judgeRequestStreamNames(requestQueues), "result_stream", cfg.Redis.ResultStream, "sandbox_backend", sandboxBackend, "parallelism", cfg.Judge.Parallelism)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 1+len(requestQueues))
	go func() {
		errCh <- runHTTPServer(runCtx, server, cfg.Worker.ShutdownTimeout)
	}()
	for _, stream := range requestQueues {
		go func(stream judgeRequestStream) {
			processor := agent
			if stream.Name == "runs" {
				processor = submission.NewRunProcessor(redisClient, cfg.Redis.RunStream, runner)
			}
			errCh <- runJudgeAgentLoop(runCtx, processor, stream.Queue, cfg.Judge.MaxBatch, cfg.Redis.Block, slotLimiter, metrics)
		}(stream)
	}

	err = <-errCh
	cancel()
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	return err
}

type judgeRequestProcessor interface {
	ProcessRequestMessage(ctx context.Context, message queue.Message, requestQueue submission.MessageAcker) error
}

type judgeAgentSlotMetrics interface {
	ObserveJudgeAgentSlots(scope, language string, used, capacity int)
}

func runJudgeAgentLoop(ctx context.Context, agent judgeRequestProcessor, requestQueue queue.TaskQueue, batchSize int, block time.Duration, slots *judgeAgentSlotLimiter, metrics judgeAgentSlotMetrics) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	errCh := make(chan error, 1)
	recordJudgeAgentSlotMetrics(metrics, slots)
	runs, isRun := agent.(*submission.RunProcessor)
	// An interrupted run can only be reclaimed while its temporary key lives.
	// Formal requests may execute many long cases, so allow a longer idle time.
	idle := 30 * time.Minute
	if isRun {
		idle = 5 * time.Second
	}
	reader := streamReader{queue: requestQueue, idle: idle}
	for {
		select {
		case err := <-errCh:
			return err
		default:
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		wakeups := slots.Wakeups()
		available := slots.Available()
		if available <= 0 {
			woke, err := waitForJudgeAgentSlot(ctx, errCh, wakeups)
			if err != nil {
				return err
			}
			if woke {
				continue
			}
		}
		limit := batchSize
		if limit <= 0 || limit > available {
			limit = available
		}
		consumeCtx, consumeSpan := observability.Tracer("SOJ/internal/app").Start(ctx, "judge_agent.request.consume", trace.WithAttributes(attribute.Int("soj.judge_agent.limit", limit)))
		messages, err := reader.read(consumeCtx, limit, block)
		consumeSpan.SetAttributes(attribute.Int("soj.judge_agent.messages", len(messages)))
		if err != nil {
			consumeSpan.SetStatus(codes.Error, "consume_error")
			consumeSpan.End()
			return err
		}
		consumeSpan.End()
		for _, message := range messages {
			var language string
			if isRun {
				language, err = runs.LanguageSlug(ctx, message.TaskID)
				if err != nil {
					return err
				}
			} else {
				language = judgeAgentMessageLanguageKey(message)
			}
			acquireCtx, acquireSpan := observability.Tracer("SOJ/internal/app").Start(ctx, "judge_agent.slot.acquire", trace.WithAttributes(attribute.String("soj.language", language)))
			release, err := slots.Acquire(acquireCtx, language)
			if err != nil {
				acquireSpan.SetStatus(codes.Error, "slot_acquire_error")
				acquireSpan.End()
				return err
			}
			acquireSpan.End()
			recordJudgeAgentSlotMetrics(metrics, slots)
			wg.Add(1)
			go func(message queue.Message) {
				defer wg.Done()
				defer func() {
					release()
					recordJudgeAgentSlotMetrics(metrics, slots)
				}()
				processCtx, span := observability.Tracer("SOJ/internal/app").Start(ctx, "judge_agent.request.process")
				if stream, ok := requestQueue.(*queue.RedisStreamQueue); ok && !isRun {
					refreshCtx, stop := context.WithCancel(processCtx)
					defer stop()
					go keepJudgeDelivery(refreshCtx, stream, message.ID, idle/3)
				}
				if err := agent.ProcessRequestMessage(processCtx, message, requestQueue); err != nil {
					span.SetStatus(codes.Error, "process_error")
					span.End()
					// A failed publish or acknowledgement is retryable. Leave
					// that delivery pending for the next consumer.
					if errors.Is(err, submission.ErrInvalidJudgeRequest) && ctx.Err() == nil {
						if err := discardInvalidMessage(ctx, requestQueue, message, "invalid judge request"); err != nil {
							sendJudgeAgentLoopError(errCh, err)
						}
					}
					return
				}
				span.End()
			}(message)
		}
	}
}

// Formal judging runs all cases in sequence. A healthy execution may last
// longer than the stale-claim interval. On a transient Redis error the next
// tick retries, while a dead process stops refreshing automatically.
func keepJudgeDelivery(ctx context.Context, stream *queue.RedisStreamQueue, id string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if owned, err := stream.RefreshPending(ctx, id); err == nil && !owned {
				return
			}
		}
	}
}

func recordJudgeAgentSlotMetrics(metrics judgeAgentSlotMetrics, slots *judgeAgentSlotLimiter) {
	if metrics == nil || slots == nil {
		return
	}

	slots.ForEachUsage(func(usage judgeAgentSlotUsage) {
		metrics.ObserveJudgeAgentSlots(
			usage.Scope,
			usage.Language,
			usage.Used,
			usage.Capacity,
		)
	})
}
func waitForJudgeAgentSlot(ctx context.Context, errCh <-chan error, wakeups <-chan struct{}) (bool, error) {
	select {
	case err := <-errCh:
		return false, err
	case <-ctx.Done():
		return false, ctx.Err()
	case <-wakeups:
		return true, nil
	}
}
func sendJudgeAgentLoopError(errCh chan<- error, err error) {
	select {
	case errCh <- err:
	default:
	}
}

func judgeAgentMessageLanguageKey(message queue.Message) string {
	var request struct {
		LanguageSlug string `json:"language_slug"`
	}
	if err := json.Unmarshal(message.Payload, &request); err != nil {
		return ""
	}
	return request.LanguageSlug
}

func newJudgeAgentProcessor(ctx context.Context, backend string, cfg config.Config, languages *language.Catalog, objectStore storage.ObjectStorage, metrics *observability.Metrics, logger *slog.Logger, publisher submission.ResultPublisher) (judgeRequestProcessor, judge.RunEngine, observability.CheckFunc, error) {
	if backend == sandbox.BackendFake {
		engine := fakeJudgeEngine(cfg.Judge.Endpoint)
		return submission.NewFakeAsyncAgent(submission.FakeAsyncAgentOptions{
			Judge:           engine,
			ResultPublisher: publisher,
		}), engine, nil, nil
	}
	runtimeSandbox, err := newJudgeAgentSandbox(backend, cfg.Agent.Runner, probeImage(languages), cfg.Judge.CleanupTimeout, metrics, logger)
	if err != nil {
		return nil, nil, nil, err
	}
	// A sandbox that runs containers pulls the language images first: a pull
	// inside a run would be killed by the run's own time limit, and the probe
	// below must not race one either.
	if preparer, ok := runtimeSandbox.(imagePreparer); ok {
		if err := preparer.PrepareImages(ctx, languageImages(languages)); err != nil {
			return nil, nil, nil, err
		}
	}
	capabilities, err := runtimeSandbox.Probe(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := sandbox.ValidateProductionCapabilities(cfg.Env, capabilities); err != nil {
		return nil, nil, nil, err
	}
	sandboxReady := func(ctx context.Context) error {
		capabilities, err := runtimeSandbox.Probe(ctx)
		if err != nil {
			return err
		}
		return sandbox.ValidateProductionCapabilities(cfg.Env, capabilities)
	}
	core := judgecore.New(judgecore.Options{Sandbox: runtimeSandbox, CleanupTimeout: cfg.Judge.CleanupTimeout})
	runs := localRunEngine{core: core, languages: languages}
	if objectStore == nil {
		return nil, runs, sandboxReady, nil
	}
	return submission.NewCoreAsyncAgent(submission.CoreAsyncAgentOptions{
		Core:            core,
		Languages:       languages,
		TestcaseLoader:  submission.NewTestcaseCache(objectStore, submission.TestcaseCacheOptions{Metrics: metrics}),
		ResultPublisher: publisher,
	}), runs, sandboxReady, nil
}

// imagePreparer is the optional capability of a sandbox that needs its runner
// images resident before it can start.
type imagePreparer interface {
	PrepareImages(ctx context.Context, images []string) error
}

func newJudgeAgentSandbox(backend string, runner config.RunnerConfig, probeImage string, cleanupTimeout time.Duration, observer sandbox.SandboxObserver, logger *slog.Logger) (sandbox.Sandbox, error) {
	switch backend {
	case sandbox.BackendProcess:
		return sandbox.NewProcessSandbox(), nil
	case sandbox.BackendDocker:
		return sandbox.NewDockerSandbox(sandbox.DockerSandboxOptions{
			ProbeImage:     probeImage,
			Runtime:        runner.Runtime,
			TempDir:        runner.Workdir,
			User:           runner.User,
			CleanupTimeout: cleanupTimeout,
			Observer:       observer,
			Logger:         logger,
		}), nil
	case sandbox.BackendIsolate:
		return nil, errIsolateSandboxUnavailable
	default:
		return nil, unsupportedSandboxBackendError(backend)
	}
}

// errIsolateSandboxUnavailable reports that the isolate backend was requested but
// is not compiled into this binary.
var errIsolateSandboxUnavailable = errors.New("isolate sandbox execution is not implemented in this build")

type unsupportedSandboxBackendError string

func (e unsupportedSandboxBackendError) Error() string {
	return "unsupported judge-agent sandbox backend " + string(e)
}

type queueResultPublisher struct {
	queue queue.TaskQueue
}

func (p queueResultPublisher) PublishResult(ctx context.Context, event judgeevents.ResultEvent) (string, error) {
	if err := event.Validate(); err != nil {
		return "", err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return "", err
	}
	return p.queue.Publish(ctx, 0, payload)
}

func newJudgeAgentObjectStorage(cfg config.StorageConfig) (storage.ObjectStorage, error) {
	return storage.NewS3Storage(storage.S3Options{
		Endpoint:        cfg.Endpoint,
		AccessKeyID:     cfg.AccessKey,
		SecretAccessKey: cfg.SecretKey,
		Bucket:          cfg.Bucket,
		Region:          cfg.Region,
		PathStyle:       cfg.UsePathStyle,
	})
}

func judgeAgentConsumerName() string {
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		return hostname
	}
	return "judge-agent"
}
