package submission

import (
	"context"
	"errors"
	"strconv"
	"time"

	"SOJ/internal/judge"
	"SOJ/internal/queue"

	"github.com/redis/go-redis/v9"
)

// RunProcessor consumes the dedicated self-run stream without a database,
// object store or result publisher. The app owns the Redis client and group.
type RunProcessor struct {
	runs   runRedis
	runner runExecutor
}

func NewRunProcessor(client *redis.Client, stream string, runner runExecutor) *RunProcessor {
	return &RunProcessor{runs: runRedis{client: client, stream: stream}, runner: runner}
}

// LanguageSlug is a read-only lookup for agent slot selection. An empty slug
// needs no slot but still goes through ProcessRequestMessage for acknowledgement.
func (p *RunProcessor) LanguageSlug(ctx context.Context, id int64) (string, error) {
	if id <= 0 {
		return "", nil
	}
	if p.runs.client == nil || p.runs.stream == "" {
		return "", errRunUnavailable
	}
	slug, err := p.runs.client.HGet(ctx, p.runs.key(id), "slug").Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	if err != nil {
		return "", runStorageError(ctx, err)
	}
	if !catalogSlug.MatchString(slug) {
		return "", errRunUnavailable
	}
	return slug, nil
}

// ProcessRequestMessage retries only work that has not started. Once claimed,
// a run either gets a result from its first executor or expires. Redelivery
// cannot launch a second sandbox, even after a slow execution or a lost ACK.
func (p *RunProcessor) ProcessRequestMessage(ctx context.Context, message queue.Message, acker MessageAcker) error {
	if message.TaskID <= 0 || string(message.Payload) != strconv.FormatInt(message.TaskID, 10) {
		return acker.Ack(ctx, message.ID)
	}
	run, err := p.runs.get(ctx, message.TaskID)
	if err == nil && run.Status == StatusQueued {
		var result judge.Result
		result, err = executeRun(ctx, p.runs, run, p.runner)
		if err == nil {
			_, err = p.runs.finish(ctx, run, result)
		}
	}
	if err != nil && !errors.Is(err, errRunNotFound) {
		return err
	}
	return acker.Ack(ctx, message.ID)
}

func executeRun(ctx context.Context, runs runRedis, run RunRecord, runner runExecutor) (judge.Result, error) {
	if runner == nil {
		return judge.Result{}, errors.New("run executor is required")
	}
	request, deadline, err := runs.start(ctx, run)
	if err != nil {
		return judge.Result{}, err
	}
	if ctx.Err() != nil {
		return judge.Result{}, ctx.Err()
	}
	if !time.Now().Before(deadline) {
		return judge.Result{}, errRunNotFound
	}
	execCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	result, err := runner.Run(execCtx, request)
	if ctx.Err() != nil {
		return judge.Result{}, ctx.Err()
	}
	if err != nil {
		// Executor errors may contain host paths or command arguments.
		return judge.Result{Verdict: judge.VerdictSystemError, ErrorMessage: "run execution failed"}, nil
	}
	return result, nil
}
