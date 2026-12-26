package submission

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/judge"
	"SOJ/internal/queue"

	"github.com/redis/go-redis/v9"
)

// SOJ_TEST_REDIS_ADDR points only at the integration instance. Every test owns
// its stream, consumer group and key prefix, including cleanup after failures.
func runRedisOptions(t *testing.T) RunServiceOptions {
	t.Helper()
	addr := os.Getenv("SOJ_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set SOJ_TEST_REDIS_ADDR to run Redis integration tests")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true})
	stream := "soj:test:runs:" + rand.Text()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var keys []string
		it := client.Scan(ctx, 0, stream+"*", 100).Iterator()
		for key := range it.Vals(ctx) {
			keys = append(keys, key)
		}
		if err := it.Err(); err != nil {
			t.Errorf("scan run test keys: %v", err)
		}
		if len(keys) > 0 {
			if err := client.Del(ctx, keys...).Err(); err != nil {
				t.Errorf("remove run test keys: %v", err)
			}
		}
		if err := client.Close(); err != nil {
			t.Errorf("close Redis client: %v", err)
		}
	})
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatal("cannot reach configured test Redis")
	}
	return RunServiceOptions{
		Store: runTestLanguages{runTestLanguage()}, ProblemReader: &runTestProblems{},
		Redis: client, Stream: stream, Wait: time.Millisecond, Timeout: time.Minute,
		ResultTTL: 3 * time.Minute, MaxRunsPerUser: 1,
	}
}

func createRedisRun(t *testing.T, s *RunService, userID int64) RunRecord {
	t.Helper()
	out, err := s.CreateRun(t.Context(), auth.Actor{UserID: userID}, runTestInput())
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	return out.Run
}

func runQueueMessage(t *testing.T, opts RunServiceOptions) (*queue.RedisStreamQueue, queue.Message) {
	t.Helper()
	q := queue.NewRedisStreamQueue(opts.Redis, queue.RedisStreamConfig{
		Stream: opts.Stream, Group: "runs-test", Consumer: "agent", StartID: "0",
	})
	if err := q.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	messages, err := q.Consume(t.Context(), 1, time.Second)
	if err != nil || len(messages) != 1 {
		t.Fatalf("consume: %d messages, %v", len(messages), err)
	}
	return q, messages[0]
}

func runExpiry(t *testing.T, client *redis.Client, key string) time.Duration {
	t.Helper()
	expiry, err := client.PExpireTime(t.Context(), key).Result()
	if err != nil || expiry <= 0 {
		t.Fatalf("expected expiring key, got %v, %v", expiry, err)
	}
	return expiry
}

type runTestAck func(context.Context, string) error

func (f runTestAck) Ack(ctx context.Context, id string) error {
	return f(ctx, id)
}

func TestRunRedisQueuedLifecycle(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	s := newTestRunService(t, opts)
	actor := auth.Actor{UserID: 88}
	input := runTestInput()
	input.ProblemID = int64Ptr(42)
	out, err := s.CreateRun(ctx, actor, input)
	if err != nil {
		t.Fatal(err)
	}
	run := out.Run
	if run.ID < 1 || run.ID >= 1<<53 || run.Status != StatusQueued || run.UserID != actor.UserID ||
		run.ProblemID == nil || *run.ProblemID != 42 || run.LanguageID != input.LanguageID || run.CreatedAt.IsZero() {
		t.Fatalf("admission = %+v", run)
	}
	if seen := opts.ProblemReader.(*runTestProblems).seen; len(seen) != 1 || seen[0] != 42 {
		t.Fatalf("checked problems = %v", seen)
	}
	events, err := opts.Redis.XRange(ctx, opts.Stream, "-", "+").Result()
	if err != nil || len(events) != 1 {
		t.Fatalf("XRange = %d messages, %v", len(events), err)
	}
	id := strconv.FormatInt(run.ID, 10)
	if fields := events[0].Values; len(fields) != 2 || fields["task_id"] != id || fields["payload"] != id {
		t.Fatal("stream must contain only the decimal run ID in task_id and payload")
	}
	q, msg := runQueueMessage(t, opts)
	key := s.runs.key(run.ID)
	deadline := runExpiry(t, opts.Redis, key)
	if deadline != runExpiry(t, opts.Redis, s.runs.slots(actor.UserID)) {
		t.Fatal("execution key and its slot must expire together")
	}
	_, err = s.GetRun(ctx, auth.Actor{UserID: 99, Roles: []auth.Role{"admin"}}, run.ID)
	requireRunError(t, err, http.StatusForbidden, "run.not_allowed")
	inspector := auth.Actor{UserID: 99, Permissions: []auth.Permission{authz.PermissionJudgeInspect}}
	if _, err := s.GetRun(ctx, inspector, run.ID); err != nil {
		t.Fatalf("inspect run: %v", err)
	}

	calls := 0
	processor := NewRunProcessor(opts.Redis, opts.Stream, runTestExecutor(func(execCtx context.Context, req judge.RunRequest) (judge.Result, error) {
		calls++
		lang := runTestLanguage()
		if req.LanguageSlug != lang.Slug || req.MemoryKB != lang.MemoryKB || req.Timeout != lang.TimeLimit || string(req.Source) != string(input.Source) || req.Stdin != input.Stdin {
			t.Error("executor did not receive the submitted input and language limits")
		}
		if d, ok := execCtx.Deadline(); !ok || time.Until(d) > opts.Timeout {
			t.Error("execution lacks the admission deadline")
		}
		current, err := s.GetRun(ctx, actor, run.ID)
		if err != nil || current.Status != StatusRunning || current.UpdatedAt.Before(run.CreatedAt) || runExpiry(t, opts.Redis, key) != deadline {
			t.Errorf("running state = %+v, %v", current, err)
		}
		return judge.Result{Verdict: judge.VerdictAccepted, Stdout: "42\n", Stderr: "note", CompileOutput: "warning", TimeMS: 5, MemoryKB: 512}, nil
	}))
	slug, err := processor.LanguageSlug(ctx, msg.TaskID)
	if err != nil || slug != "cpp17" || runExpiry(t, opts.Redis, key) != deadline {
		t.Fatalf("language lookup = %q, %v", slug, err)
	}
	if current, err := s.GetRun(ctx, actor, run.ID); err != nil || current.Status != StatusQueued {
		t.Fatalf("language lookup changed state: %+v, %v", current, err)
	}
	ackFailure := errors.New("ack unavailable")
	ack := runTestAck(func(_ context.Context, msgID string) error {
		if msgID != msg.ID {
			t.Errorf("acknowledged %q instead of %q", msgID, msg.ID)
		}
		return ackFailure
	})
	if err := processor.ProcessRequestMessage(ctx, msg, ack); !errors.Is(err, ackFailure) {
		t.Fatalf("first delivery: %v", err)
	}
	finished, err := s.GetRun(ctx, actor, run.ID)
	if err != nil || finished.Status != StatusAccepted || finished.Stdout != "42\n" || finished.Stderr != "note" || finished.CompileOutput != "warning" ||
		finished.TimeMS == nil || *finished.TimeMS != 5 || finished.MemoryKB == nil || *finished.MemoryKB != 512 ||
		finished.FinishedAt == nil || !finished.FinishedAt.Equal(finished.UpdatedAt) || !finished.CreatedAt.Equal(run.CreatedAt) {
		t.Fatalf("persisted result = %+v, %v", finished, err)
	}
	fields, err := opts.Redis.HKeys(ctx, key).Result()
	if err != nil || len(fields) != 1 || fields[0] != "record" {
		t.Fatalf("private fields remain: %v, %v", fields, err)
	}
	if slug, err := processor.LanguageSlug(ctx, run.ID); err != nil || slug != "" {
		t.Fatalf("completed slug = %q, %v", slug, err)
	}
	expiry := runExpiry(t, opts.Redis, key)
	if ttl, err := opts.Redis.PTTL(ctx, key).Result(); err != nil || ttl > opts.ResultTTL || ttl < opts.ResultTTL-5*time.Second {
		t.Fatalf("result TTL = %v, %v", ttl, err)
	}
	if err := processor.ProcessRequestMessage(ctx, msg, q); err != nil {
		t.Fatal(err)
	}
	stats, err := q.Stats(ctx)
	if err != nil || stats.Pending != 0 || calls != 1 {
		t.Fatalf("redelivery: pending=%d invocations=%d err=%v", stats.Pending, calls, err)
	}
	again, err := s.CompleteRun(ctx, run.ID, judge.Result{Verdict: judge.VerdictRuntimeError})
	if err != nil || again.Status != StatusAccepted || again.Stdout != finished.Stdout || runExpiry(t, opts.Redis, key) != expiry {
		t.Fatalf("duplicate result or poll changed stored state: %+v, %v", again, err)
	}
	createRedisRun(t, s, actor.UserID)
}

func TestRunRedisAtomicAdmissionAcrossReplicas(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	opts.MaxRunsPerUser = 2
	// A playground request never calls a problem reader.
	opts.ProblemReader = nil
	replicas := []*RunService{newTestRunService(t, opts), newTestRunService(t, opts)}
	const requests = 16
	start := make(chan struct{})
	results := make(chan error, requests)
	for i := range requests {
		go func() {
			<-start
			_, err := replicas[i%2].CreateRun(ctx, auth.Actor{UserID: 5}, runTestInput())
			results <- err
		}()
	}
	close(start)
	var admitted int
	for range requests {
		if err := <-results; err != nil {
			requireRunError(t, err, http.StatusTooManyRequests, "run.user_limit_exceeded")
		} else {
			admitted++
		}
	}
	if admitted != opts.MaxRunsPerUser {
		t.Fatalf("admitted = %d", admitted)
	}
	if n, err := opts.Redis.XLen(ctx, opts.Stream).Result(); err != nil || n != 2 {
		t.Fatalf("queue length = %d, %v", n, err)
	}
	if n, err := opts.Redis.ZCard(ctx, replicas[0].runs.slots(5)).Result(); err != nil || n != 2 {
		t.Fatalf("slots occupied = %d, %v", n, err)
	}
	createRedisRun(t, replicas[1], 6)
}

func TestRunRedisFirstCompletionWins(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	s := newTestRunService(t, opts)
	run := createRedisRun(t, s, 8)
	var group sync.WaitGroup
	results := make(chan RunRecord, 8)
	for i := range cap(results) {
		group.Go(func() {
			got, err := s.runs.finish(ctx, run, judge.Result{Verdict: judge.VerdictAccepted, Stdout: fmt.Sprint(i)})
			if err != nil {
				t.Errorf("finish: %v", err)
			}
			results <- got
		})
	}
	group.Wait()
	close(results)
	stored, err := s.GetRun(ctx, auth.Actor{UserID: 8}, run.ID)
	if err != nil || stored.Status != StatusAccepted || stored.Stdout == "" {
		t.Fatalf("stored result = %+v, %v", stored, err)
	}
	for got := range results {
		if got.Stdout != stored.Stdout || !got.UpdatedAt.Equal(stored.UpdatedAt) {
			t.Fatal("more than one completion won")
		}
	}
	if _, _, err := s.runs.start(ctx, run); !errors.Is(err, errRunNotFound) {
		t.Fatalf("stale start after completion: %v", err)
	}
	if active, err := opts.Redis.Exists(ctx, s.runs.slots(8)).Result(); err != nil || active != 0 {
		t.Fatalf("slot retained: %d, %v", active, err)
	}
}

func TestRunRedisFailedEnqueueRollsBackAdmission(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	s := newTestRunService(t, opts)
	if err := opts.Redis.Set(ctx, opts.Stream, "wrong type", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	_, err := s.CreateRun(ctx, auth.Actor{UserID: 8}, runTestInput())
	requireRunError(t, err, http.StatusServiceUnavailable, "service_unavailable")
	it := opts.Redis.Scan(ctx, 0, opts.Stream+":*", 100).Iterator()
	for range it.Vals(ctx) {
		t.Fatal("failed enqueue retained source or an admission slot")
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	if err := opts.Redis.Del(ctx, opts.Stream).Err(); err != nil {
		t.Fatal(err)
	}
	createRedisRun(t, s, 8)
}

func TestRunRedisExpiredExecutionAndResult(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	opts.Timeout = 80 * time.Millisecond
	opts.ResultTTL = 80 * time.Millisecond
	s := newTestRunService(t, opts)
	actor := auth.Actor{UserID: 5}
	run := createRedisRun(t, s, actor.UserID)
	q, msg := runQueueMessage(t, opts)
	waitForRunExpiry(t, opts.Redis, s.runs.key(run.ID))
	if _, err := s.GetRun(ctx, actor, run.ID); !errors.Is(err, errRunNotFound) {
		t.Fatalf("expired get: %v", err)
	}
	if _, err := s.runs.finish(ctx, run, judge.Result{Verdict: judge.VerdictAccepted}); !errors.Is(err, errRunNotFound) {
		t.Fatalf("late finish: %v", err)
	}
	p := NewRunProcessor(opts.Redis, opts.Stream, runTestExecutor(func(context.Context, judge.RunRequest) (judge.Result, error) {
		t.Error("expired job executed")
		return judge.Result{}, nil
	}))
	if slug, err := p.LanguageSlug(ctx, msg.TaskID); err != nil || slug != "" {
		t.Fatalf("expired lookup = %q, %v", slug, err)
	}
	if err := p.ProcessRequestMessage(ctx, msg, q); err != nil {
		t.Fatal(err)
	}
	if stats, err := q.Stats(ctx); err != nil || stats.Pending != 0 {
		t.Fatalf("expired delivery still pending: %+v, %v", stats, err)
	}
	opts.Timeout = time.Minute
	next := newTestRunService(t, opts)
	second := createRedisRun(t, next, actor.UserID)
	if _, err := s.CompleteRun(ctx, second.ID, judge.Result{Verdict: judge.VerdictAccepted}); err != nil {
		t.Fatal(err)
	}
	waitForRunExpiry(t, opts.Redis, s.runs.key(second.ID))
	_, err := s.GetRun(ctx, actor, second.ID)
	requireRunError(t, err, http.StatusNotFound, "run.not_found")
	if _, err := s.runs.finish(ctx, second, judge.Result{Verdict: judge.VerdictRuntimeError}); !errors.Is(err, errRunNotFound) {
		t.Fatalf("expired result resurrected: %v", err)
	}
	if n, err := opts.Redis.Exists(ctx, s.runs.key(run.ID), s.runs.key(second.ID), s.runs.slots(actor.UserID)).Result(); err != nil || n != 0 {
		t.Fatalf("expired keys still present = %d, %v", n, err)
	}
}

func waitForRunExpiry(t *testing.T, client *redis.Client, key string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		ttl, err := client.PTTL(ctx, key).Result()
		if err != nil || ttl == -1 {
			t.Fatalf("execution must expire, TTL = %v, %v", ttl, err)
		}
		if ttl == -2 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("run did not expire")
		case <-time.After(ttl + time.Millisecond):
		}
	}
}

func TestRunRedisQueueTimeAndEvictionDuringExecution(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	s := newTestRunService(t, opts)
	run := createRedisRun(t, s, 5)
	q, msg := runQueueMessage(t, opts)
	key := s.runs.key(run.ID)
	// Simulate a message near the end of its queue lifetime.
	if err := opts.Redis.PExpire(ctx, key, 3*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	called := false
	p := NewRunProcessor(opts.Redis, opts.Stream, runTestExecutor(func(execCtx context.Context, _ judge.RunRequest) (judge.Result, error) {
		called = true
		deadline, ok := execCtx.Deadline()
		if !ok || time.Until(deadline) > 3*time.Second {
			t.Error("queueing reset the deadline")
		}
		if err := opts.Redis.Del(ctx, key).Err(); err != nil {
			t.Fatal(err)
		}
		return judge.Result{Verdict: judge.VerdictAccepted}, nil
	}))
	if err := p.ProcessRequestMessage(ctx, msg, q); err != nil || !called {
		t.Fatalf("late executor = %v, invoked = %t", err, called)
	}
	if stats, err := q.Stats(ctx); err != nil || stats.Pending != 0 {
		t.Fatalf("late delivery still pending: %+v, %v", stats, err)
	}
	_, err := s.GetRun(ctx, auth.Actor{UserID: 5}, run.ID)
	requireRunError(t, err, http.StatusNotFound, "run.not_found")
}

func TestRunRedisProcessorRejectsBadMessageAndRetriesStorageErrors(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	s := newTestRunService(t, opts)
	run := createRedisRun(t, s, 6)
	q, msg := runQueueMessage(t, opts)
	calls := 0
	runner := runTestExecutor(func(context.Context, judge.RunRequest) (judge.Result, error) {
		calls++
		return judge.Result{}, errors.New("executor internal details")
	})
	p := NewRunProcessor(opts.Redis, opts.Stream, runner)
	acks := 0
	ack := runTestAck(func(context.Context, string) error { acks++; return nil })
	for _, malformed := range []queue.Message{
		{ID: "invalid", TaskID: -1, Payload: []byte("-1")},
		{ID: "mismatch", TaskID: msg.TaskID, Payload: []byte("0")},
		{ID: "empty", TaskID: msg.TaskID},
	} {
		if err := p.ProcessRequestMessage(ctx, malformed, ack); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 0 || acks != 3 {
		t.Fatalf("malformed deliveries: calls=%d acks=%d", calls, acks)
	}
	// A closed client makes a real storage error without disrupting the shared server.
	unavailable := redis.NewClient(&redis.Options{Addr: opts.Redis.Options().Addr})
	if err := unavailable.Close(); err != nil {
		t.Fatal(err)
	}
	offline := NewRunProcessor(unavailable, opts.Stream, runner)
	if _, err := offline.LanguageSlug(ctx, msg.TaskID); !errors.Is(err, errRunUnavailable) {
		t.Fatalf("offline lookup = %v", err)
	}
	if err := offline.ProcessRequestMessage(ctx, msg, ack); !errors.Is(err, errRunUnavailable) || acks != 3 || calls != 0 {
		t.Fatalf("offline delivery: calls=%d acks=%d err=%v", calls, acks, err)
	}
	opts.Redis = unavailable
	down := newTestRunService(t, opts)
	_, err := down.CreateRun(ctx, auth.Actor{UserID: 5}, runTestInput())
	requireRunError(t, err, http.StatusServiceUnavailable, "service_unavailable")
	_, err = down.GetRun(ctx, auth.Actor{UserID: 6}, run.ID)
	requireRunError(t, err, http.StatusServiceUnavailable, "service_unavailable")

	// A failed result write leaves the message pending. Another consumer
	// acknowledges the running job without executing user code twice.
	slots := s.runs.slots(6)
	if err := s.runs.client.Set(ctx, slots, "wrong type", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if err := p.ProcessRequestMessage(ctx, msg, q); !errors.Is(err, errRunUnavailable) {
		t.Fatalf("finish failure = %v", err)
	}
	pending, err := s.GetRun(ctx, auth.Actor{UserID: 6}, run.ID)
	if err != nil || pending.Status != StatusRunning {
		t.Fatalf("failed write: %+v, %v", pending, err)
	}
	if err := s.runs.client.Del(ctx, slots).Err(); err != nil {
		t.Fatal(err)
	}
	claimed, err := q.ClaimStale(ctx, 0, 1)
	if err != nil || len(claimed) != 1 || claimed[0].ID != msg.ID {
		t.Fatalf("stale claim: %d messages, %v", len(claimed), err)
	}
	if err := p.ProcessRequestMessage(ctx, claimed[0], q); err != nil {
		t.Fatal(err)
	}
	result, err := s.GetRun(ctx, auth.Actor{UserID: 6}, run.ID)
	if err != nil || calls != 1 || result.Status != StatusRunning {
		t.Fatalf("reclaimed state = %+v, calls=%d, %v", result, calls, err)
	}
	if stats, err := q.Stats(ctx); err != nil || stats.Pending != 0 {
		t.Fatalf("reclaimed message still pending: %+v, %v", stats, err)
	}
}

// Make the delivery old enough for the real five-second stale-claim policy
// without sleeping for five seconds or changing Redis's server clock.
func reclaimRun(t *testing.T, opts RunServiceOptions, msg queue.Message) (*queue.RedisStreamQueue, queue.Message) {
	t.Helper()
	ctx := t.Context()
	if err := opts.Redis.Do(ctx, "XCLAIM", opts.Stream, "runs-test", "agent", 0, msg.ID, "IDLE", 6000, "JUSTID").Err(); err != nil {
		t.Fatal(err)
	}
	other := queue.NewRedisStreamQueue(opts.Redis, queue.RedisStreamConfig{
		Stream: opts.Stream, Group: "runs-test", Consumer: "second-agent",
	})
	claimed, err := other.ClaimStale(ctx, 5*time.Second, 1)
	if err != nil || len(claimed) != 1 || claimed[0].ID != msg.ID {
		t.Fatalf("stale claim: %d messages, %v", len(claimed), err)
	}
	return other, claimed[0]
}

func TestRunRedisReclaimDuringExecutionDoesNotStartSecondSandbox(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	s := newTestRunService(t, opts)
	run := createRedisRun(t, s, 5)
	first, msg := runQueueMessage(t, opts)
	deadline := runExpiry(t, opts.Redis, s.runs.key(run.ID))
	second := NewRunProcessor(opts.Redis, opts.Stream, runTestExecutor(func(context.Context, judge.RunRequest) (judge.Result, error) {
		t.Fatal("second agent executed an already running job")
		return judge.Result{}, nil
	}))
	calls := 0
	processor := NewRunProcessor(opts.Redis, opts.Stream, runTestExecutor(func(context.Context, judge.RunRequest) (judge.Result, error) {
		calls++
		// Both agents could have observed queued before the first script ran.
		// Even that stale snapshot must fail to take the same inputs twice.
		if _, _, err := s.runs.start(ctx, run); !errors.Is(err, errRunNotFound) {
			t.Fatalf("duplicate claim based on queued snapshot: %v", err)
		}
		other, claimed := reclaimRun(t, opts, msg)
		if slug, err := second.LanguageSlug(ctx, claimed.TaskID); err != nil || slug != "" {
			t.Fatalf("running job still requests a language slot: %q, %v", slug, err)
		}
		if err := second.ProcessRequestMessage(ctx, claimed, other); err != nil {
			t.Fatal(err)
		}
		if stats, err := other.Stats(ctx); err != nil || stats.Pending != 0 {
			t.Fatalf("second agent failed to ACK stale delivery: %+v, %v", stats, err)
		}
		if runExpiry(t, opts.Redis, s.runs.key(run.ID)) != deadline {
			t.Fatal("stale claim reset execution deadline")
		}
		_, err := s.CreateRun(ctx, auth.Actor{UserID: 5}, runTestInput())
		requireRunError(t, err, http.StatusTooManyRequests, "run.user_limit_exceeded")
		return judge.Result{Verdict: judge.VerdictAccepted, Stdout: "original"}, nil
	}))
	if err := processor.ProcessRequestMessage(ctx, msg, first); err != nil {
		t.Fatal(err)
	}
	current, err := s.GetRun(ctx, auth.Actor{UserID: 5}, run.ID)
	if err != nil || calls != 1 || current.Status != StatusAccepted || current.Stdout != "original" {
		t.Fatalf("first executor could not finish after stale ACK: %+v, %v", current, err)
	}
}

func TestRunRedisReclaimBeforeExecutionRecoversQueuedMessage(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	s := newTestRunService(t, opts)
	run := createRedisRun(t, s, 5)
	_, msg := runQueueMessage(t, opts)
	other, claimed := reclaimRun(t, opts, msg)
	p := NewRunProcessor(opts.Redis, opts.Stream, runTestExecutor(func(context.Context, judge.RunRequest) (judge.Result, error) {
		return judge.Result{}, errors.New("private executor details")
	}))
	if err := p.ProcessRequestMessage(ctx, claimed, other); err != nil {
		t.Fatal(err)
	}
	result, err := s.GetRun(ctx, auth.Actor{UserID: 5}, run.ID)
	if err != nil || result.Status != StatusSystemErr || result.ErrorMessage == nil || *result.ErrorMessage != "run execution failed" {
		t.Fatalf("recovered result = %+v, %v", result, err)
	}
}

func TestRunRedisInterruptedExecutionExpiresWithoutRetry(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	opts.Timeout = 300 * time.Millisecond
	s := newTestRunService(t, opts)
	run := createRedisRun(t, s, 5)
	q, msg := runQueueMessage(t, opts)
	agentCtx, stop := context.WithCancel(ctx)
	defer stop()
	calls := 0
	processor := NewRunProcessor(opts.Redis, opts.Stream, runTestExecutor(func(context.Context, judge.RunRequest) (judge.Result, error) {
		calls++
		stop()
		return judge.Result{}, context.Canceled
	}))
	if err := processor.ProcessRequestMessage(agentCtx, msg, q); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted agent: %v", err)
	}
	other, claimed := reclaimRun(t, opts, msg)
	if err := processor.ProcessRequestMessage(ctx, claimed, other); err != nil || calls != 1 {
		t.Fatalf("redelivery ran %d times, %v", calls, err)
	}
	waitForRunExpiry(t, opts.Redis, s.runs.key(run.ID))
	_, err := s.GetRun(ctx, auth.Actor{UserID: 5}, run.ID)
	requireRunError(t, err, http.StatusNotFound, "run.not_found")
	createRedisRun(t, s, 5)
}

func TestRunRedisMixedTimeoutsKeepEachSlotUntilItsOwnDeadline(t *testing.T) {
	ctx := t.Context()
	opts := runRedisOptions(t)
	opts.MaxRunsPerUser = 2
	s := newTestRunService(t, opts)
	first := createRedisRun(t, s, 5)
	longDeadline := runExpiry(t, opts.Redis, s.runs.key(first.ID))
	opts.Timeout = 90 * time.Millisecond
	short := newTestRunService(t, opts)
	second := createRedisRun(t, short, 5)
	if got := runExpiry(t, opts.Redis, s.runs.slots(5)); got != longDeadline {
		t.Fatalf("shorter admission changed the long deadline from %s to %s", longDeadline, got)
	}
	waitForRunExpiry(t, opts.Redis, s.runs.key(second.ID))
	createRedisRun(t, s, 5)
	_, err := s.CreateRun(ctx, auth.Actor{UserID: 5}, runTestInput())
	requireRunError(t, err, http.StatusTooManyRequests, "run.user_limit_exceeded")
	if stored, err := s.GetRun(ctx, auth.Actor{UserID: 5}, first.ID); err != nil || stored.Status != StatusQueued {
		t.Fatalf("longer admission was lost: %+v, %v", stored, err)
	}
}
