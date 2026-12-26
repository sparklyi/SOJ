package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"SOJ/internal/config"
	"SOJ/internal/contest"
	"SOJ/internal/httpapi"
	"SOJ/internal/observability"
	"SOJ/internal/postgres"
	"SOJ/internal/postgres/db"
	"SOJ/internal/queue"
	"SOJ/internal/submission"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func RunWorker(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("soj-worker", flag.ContinueOnError)
	fs.SetOutput(stdout)
	configFlags := config.RegisterFlags(fs)
	healthAddr := fs.String("health-addr", "", "worker health HTTP listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unsupported worker command %q", fs.Arg(0))
	}
	if configFlags.Print {
		return config.Print(stdout, configFlags.File)
	}

	cfg, err := config.Load(config.Options{Role: config.RoleWorker, File: configFlags.File})
	if err != nil {
		return err
	}
	if *healthAddr != "" {
		cfg.Worker.HealthAddr = *healthAddr
	}

	logger := observability.NewLogger(cfg.Log.Level, stdout)
	tracing, err := setupProcessTracing(ctx, cfg, "soj-worker")
	if err != nil {
		return err
	}
	defer shutdownProcessTracing(ctx, cfg.Worker.ShutdownTimeout, logger, tracing)
	metrics := observability.NewMetrics("soj-worker")
	pool, err := postgres.OpenPool(ctx, postgres.PoolConfig{DSN: cfg.Database.DSN})
	if err != nil {
		return err
	}
	defer pool.Close()

	redisClient := redis.NewClient(&redis.Options{Addr: cfg.Redis.Addr})
	defer func() {
		_ = redisClient.Close()
	}()

	queries := db.New(pool)
	submissionRepo := submission.NewSQLRepositoryWithTxRunner(queries, pool)
	taskQueue := queue.NewRedisStreamQueue(redisClient, queue.RedisStreamConfig{
		Stream:     cfg.Redis.Stream,
		Group:      cfg.Redis.AgentGroup,
		StartID:    "0",
		Consumer:   workerConsumerName(),
		MaxLen:     cfg.Redis.StreamMaxLen,
		DeadMaxLen: cfg.Redis.DeadStreamMaxLen,
	})
	if err := taskQueue.Ensure(ctx); err != nil {
		return err
	}
	resultQueue := queue.NewRedisStreamQueue(redisClient, queue.RedisStreamConfig{
		Stream:     cfg.Redis.ResultStream,
		Group:      cfg.Redis.ResultGroup,
		Consumer:   workerConsumerName(),
		StartID:    "0",
		MaxLen:     cfg.Redis.StreamMaxLen,
		DeadMaxLen: cfg.Redis.DeadStreamMaxLen,
	})
	if err := resultQueue.Ensure(ctx); err != nil {
		return err
	}
	// Self-runs go directly from API to agent. Sample the queue for metrics only.
	runQueue := queue.NewRedisStreamQueue(redisClient, queue.RedisStreamConfig{
		Stream:     cfg.Redis.RunStream,
		Group:      cfg.Redis.RunGroup,
		Consumer:   workerConsumerName(),
		MaxLen:     cfg.Redis.StreamMaxLen,
		DeadMaxLen: cfg.Redis.DeadStreamMaxLen,
	})
	dispatcher := submission.NewTaskDispatcher(submission.TaskDispatcherOptions{
		Store:   submissionRepo,
		Queue:   taskQueue,
		Metrics: metrics,
	})
	resultConsumer := submission.NewResultConsumer(submissionRepo)
	reconciler := submission.NewReconciler(submissionRepo, nil, metrics)
	contestRepo := contest.NewPostgresRepository(pool)
	contestReader := contest.NewContestReader(contestRepo, time.Now)
	scoreboardService := contest.NewScoreboardService(contestReader, contestRepo)

	readiness := newWorkerReadiness(pool.Ping, taskQueue, resultQueue, metrics)
	router := httpapi.NewRouter(httpapi.RouterOptions{
		Metrics:        metrics,
		ReadyCheck:     readiness.Check,
		TracingEnabled: tracing.Enabled(),
		TracingService: tracing.ServiceName(),
	})
	logger.InfoContext(ctx, "starting soj worker", "health_addr", cfg.Worker.HealthAddr, "request_stream", cfg.Redis.Stream, "request_group", cfg.Redis.AgentGroup, "run_stream", cfg.Redis.RunStream, "result_stream", cfg.Redis.ResultStream, "result_group", cfg.Redis.ResultGroup, "reconcile_interval", cfg.Worker.ReconcileInterval)

	server := &http.Server{
		Addr:         cfg.Worker.HealthAddr,
		Handler:      router,
		ReadTimeout:  cfg.HTTP.ReadTimeout,
		WriteTimeout: cfg.HTTP.WriteTimeout,
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 2)
	go func() {
		errCh <- runHTTPServer(runCtx, server, cfg.Worker.ShutdownTimeout)
	}()
	go func() {
		errCh <- runWorkerLoops(runCtx, dispatcher, resultConsumer, taskQueue, runQueue, resultQueue, reconciler, scoreboardService, metrics, cfg.Redis.BatchSize, cfg.Redis.Block, cfg.Worker.ReconcileInterval)
	}()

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

type workerReconciler interface {
	ResetStaleTasks(context.Context, time.Duration) (int, error)
}

type dispatchWorker interface {
	DispatchPending(context.Context, int32) (int, error)
}

type scoreSnapshotGenerator interface {
	GenerateDueScoreSnapshots(context.Context, int32) (contest.ScoreSnapshotGenerationResult, error)
}

func runWorkerLoops(ctx context.Context, worker dispatchWorker, resultConsumer *submission.ResultConsumer, requestQueue, runQueue, resultQueue queue.TaskQueue, reconciler workerReconciler, snapshots scoreSnapshotGenerator, metrics workerLoopMetrics, batchSize int, block time.Duration, reconcileEvery time.Duration) error {
	errCh := make(chan error, 3)
	go func() {
		errCh <- runDispatchLoop(ctx, worker, requestQueue, runQueue, batchSize, dispatchInterval(block), metrics)
	}()
	go func() {
		errCh <- runResultConsumerLoop(ctx, resultConsumer, resultQueue, batchSize, block, metrics)
	}()
	go func() {
		errCh <- runReconcilerLoop(ctx, reconciler, snapshots, reconcileEvery)
	}()
	err := <-errCh
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

type workerLoopMetrics interface {
	ObserveQueueStats(queueName string, depth, pending int64, oldestPendingAge time.Duration)
	RecordResultConsumerProcess(queueName, result string, duration time.Duration)
}

func runDispatchLoop(ctx context.Context, worker dispatchWorker, requestQueue, runQueue queue.TaskQueue, batchSize int, interval time.Duration, metrics workerLoopMetrics) error {
	if batchSize <= 0 {
		batchSize = 16
	}
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		recordQueueStats(ctx, metrics, "request", requestQueue)
		recordQueueStats(ctx, metrics, "run_request", runQueue)
		loopCtx, span := observability.Tracer("SOJ/internal/app").Start(ctx, "worker.dispatch", trace.WithAttributes(attribute.Int("soj.worker.batch_size", batchSize)))
		dispatched, err := worker.DispatchPending(loopCtx, int32(batchSize))
		span.SetAttributes(attribute.Int("soj.worker.dispatched", dispatched))
		if err != nil {
			span.SetStatus(codes.Error, "dispatch_error")
			span.End()
			return err
		}
		span.End()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func runResultConsumerLoop(ctx context.Context, consumer *submission.ResultConsumer, resultQueue queue.TaskQueue, batchSize int, block time.Duration, metrics workerLoopMetrics) error {
	if batchSize <= 0 {
		batchSize = 16
	}
	reader := streamReader{queue: resultQueue, idle: time.Minute}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		recordQueueStats(ctx, metrics, "result", resultQueue)
		consumeCtx, consumeSpan := observability.Tracer("SOJ/internal/app").Start(ctx, "worker.result.consume", trace.WithAttributes(attribute.Int("soj.worker.batch_size", batchSize)))
		messages, err := reader.read(consumeCtx, batchSize, block)
		consumeSpan.SetAttributes(attribute.Int("soj.worker.messages", len(messages)))
		if err != nil {
			consumeSpan.SetStatus(codes.Error, "consume_error")
			consumeSpan.End()
			return err
		}
		consumeSpan.End()
		for _, message := range messages {
			started := time.Now()
			messageCtx, span := observability.Tracer("SOJ/internal/app").Start(ctx, "worker.result.process")
			if err := consumer.ProcessResultMessage(messageCtx, message, resultQueue); err != nil {
				span.SetStatus(codes.Error, "process_error")
				span.End()
				recordResultConsumerProcess(metrics, "error", time.Since(started))
				if !errors.Is(err, submission.ErrInvalidJudgeResult) {
					return err
				}
				// Never trust a malformed result to settle an attempt. A valid
				// delivery or the normal reconciliation path can still do so.
				if err := discardInvalidMessage(messageCtx, resultQueue, message, "invalid judge result"); err != nil {
					return err
				}
				continue
			}
			span.End()
			recordResultConsumerProcess(metrics, "success", time.Since(started))
		}
	}
}

func recordQueueStats(ctx context.Context, metrics workerLoopMetrics, queueName string, taskQueue queue.TaskQueue) {
	if metrics == nil {
		return
	}
	statsProvider, ok := taskQueue.(queue.QueueStatsProvider)
	if !ok {
		return
	}
	stats, err := statsProvider.Stats(ctx)
	if err != nil {
		return
	}
	metrics.ObserveQueueStats(queueName, stats.Depth, stats.Pending, stats.OldestPendingAge)
}

func recordResultConsumerProcess(metrics workerLoopMetrics, result string, duration time.Duration) {
	if metrics == nil {
		return
	}
	metrics.RecordResultConsumerProcess("result", result, duration)
}

func dispatchInterval(block time.Duration) time.Duration {
	if block > 0 && block < time.Second {
		return block
	}
	return time.Second
}

// reconcileInterval returns the reconciler loop's tick interval. Zero or
// negative values fall back to the configuration default, so a loop that was
// wired without an interval still makes progress.
func reconcileInterval(interval time.Duration) time.Duration {
	if interval > 0 {
		return interval
	}
	return 30 * time.Second
}

func runReconcilerLoop(ctx context.Context, reconciler workerReconciler, snapshots scoreSnapshotGenerator, interval time.Duration) error {
	ticker := time.NewTicker(reconcileInterval(interval))
	defer ticker.Stop()
	for {
		loopCtx, span := observability.Tracer("SOJ/internal/app").Start(ctx, "worker.reconciler")
		if _, err := reconciler.ResetStaleTasks(loopCtx, 30*time.Minute); err != nil {
			span.SetStatus(codes.Error, "reset_stale_tasks_error")
			span.End()
			return err
		}
		if snapshots != nil {
			if _, err := snapshots.GenerateDueScoreSnapshots(loopCtx, 16); err != nil {
				span.SetStatus(codes.Error, "score_snapshot_error")
				span.End()
				return err
			}
		}
		span.End()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func workerConsumerName() string {
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		return hostname
	}
	return "worker"
}
