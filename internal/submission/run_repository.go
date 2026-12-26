package submission

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/judge"

	"github.com/redis/go-redis/v9"
)

// RunRecord is the public, pollable part of a run. Polls never fetch the
// potentially large source and stdin, even while execution is pending.
type RunRecord struct {
	ID            int64      `json:"id"`
	UserID        int64      `json:"user_id"`
	ProblemID     *int64     `json:"problem_id"`
	LanguageID    int64      `json:"language_id"`
	Status        string     `json:"status"`
	Stdout        string     `json:"stdout,omitempty"`
	Stderr        string     `json:"stderr,omitempty"`
	CompileOutput string     `json:"compile_output,omitempty"`
	TimeMS        *int32     `json:"time_ms,omitempty"`
	MemoryKB      *int32     `json:"memory_kb,omitempty"`
	ErrorMessage  *string    `json:"error_message,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type runRedis struct {
	client *redis.Client
	stream string
}

var (
	errRunNotFound    = apperror.NotFound("run.not_found", "run not found")
	errRunUnavailable = apperror.ServiceUnavailable("run storage unavailable")
)

func (r runRedis) key(id int64) string {
	return r.stream + ":run:" + strconv.FormatInt(id, 10)
}

func (r runRedis) slots(userID int64) string {
	return r.stream + ":active:" + strconv.FormatInt(userID, 10)
}

// All API replicas use Redis time for both the run key and the user's slot.
// The longest outstanding deadline wins, even across a change of timeout.
// Redis scripts do not roll back writes on command errors, so explicitly undo
// admission if the stream cannot accept the message.
var admitRunScript = redis.NewScript(`
local key, slots, stream = KEYS[1], KEYS[2], KEYS[3]
local id, limit, ttl, result_ttl, maxlen = unpack(ARGV, 1, 5)
local clock = redis.call('TIME')
local now = clock[1] * 1000 + math.floor(clock[2] / 1000)
local deadline = now + tonumber(ttl)
if redis.call('EXISTS', key) ~= 0 then return -1 end
redis.call('ZREMRANGEBYSCORE', slots, '-inf', now)
if redis.call('ZCARD', slots) >= tonumber(limit) then return 0 end

redis.call('HSET', key, 'record', ARGV[6], 'slug', ARGV[7],
    'source', ARGV[8], 'stdin', ARGV[9], 'time_limit_ms', ARGV[10],
    'memory_kb', ARGV[11], 'result_ttl_ms', result_ttl)
redis.call('PEXPIREAT', key, deadline)
redis.call('ZADD', slots, deadline, id)
local latest = redis.call('ZRANGE', slots, -1, -1, 'WITHSCORES')
redis.call('PEXPIREAT', slots, latest[2])
if tonumber(maxlen) > 0 then
    local added = redis.pcall('XADD', stream, 'MAXLEN', '~', maxlen, '*', 'task_id', id, 'payload', id)
    if added.err then
        redis.call('DEL', key)
        redis.call('ZREM', slots, id)
        return added
    end
end
return 1
`)

func (s *RunService) admit(ctx context.Context, userID int64, input CreateRunInput, language LanguageRecord) (RunRecord, error) {
	if s.runs.client == nil || s.runs.stream == "" {
		return RunRecord{}, errRunUnavailable
	}
	// Keep numeric HTTP IDs exactly representable in JavaScript. No persistent
	// counter can reset on eviction and point old messages at a new sequence.
	n, err := rand.Int(rand.Reader, big.NewInt(1<<53-1))
	if err != nil {
		return RunRecord{}, errRunUnavailable
	}
	now := time.Now().UTC()
	run := RunRecord{
		ID:         n.Int64() + 1,
		UserID:     userID,
		ProblemID:  input.ProblemID,
		LanguageID: input.LanguageID,
		Status:     StatusQueued,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	maxLen := s.streamMaxLen
	if s.runner != nil {
		run.Status = StatusRunning
		maxLen = 0
	}
	record, err := json.Marshal(run)
	if err != nil {
		return RunRecord{}, err
	}
	keys := []string{s.runs.key(run.ID), s.runs.slots(userID), s.runs.stream}
	admitted, err := admitRunScript.Run(ctx, s.runs.client, keys,
		run.ID, s.maxPerUser, s.runTimeout.Milliseconds(), s.resultTTL.Milliseconds(),
		maxLen, record, language.Slug, input.Source, input.Stdin,
		language.TimeLimit.Milliseconds(), language.MemoryKB,
	).Int()
	if err != nil {
		return RunRecord{}, runStorageError(ctx, err)
	}
	switch admitted {
	case 1:
		return run, nil
	case 0:
		return RunRecord{}, apperror.TooManyRequests("run.user_limit_exceeded", "too many runs in flight for this user")
	default:
		return RunRecord{}, errRunUnavailable
	}
}

func (r runRedis) get(ctx context.Context, id int64) (RunRecord, error) {
	if r.client == nil || r.stream == "" {
		return RunRecord{}, errRunUnavailable
	}
	data, err := r.client.HGet(ctx, r.key(id), "record").Bytes()
	if errors.Is(err, redis.Nil) {
		return RunRecord{}, errRunNotFound
	}
	if err != nil {
		return RunRecord{}, runStorageError(ctx, err)
	}
	var run RunRecord
	if json.Unmarshal(data, &run) != nil || run.ID != id || run.UserID <= 0 {
		return RunRecord{}, errRunUnavailable
	}
	return run, nil
}

// Take the inputs exactly once, atomically with the queued -> running transition.
// A second agent can ACK a stale delivery while the first is still executing.
// If the first agent dies, the original TTL releases the slot and the job.
var startRunScript = redis.NewScript(`
local key = KEYS[1]
local ttl = redis.call('PTTL', key)
if ttl <= 0 or redis.call('HEXISTS', key, 'source') == 0 then return nil end
if ARGV[1] ~= '' then redis.call('HSET', key, 'record', ARGV[1]) end
local req = redis.call('HMGET', key, 'slug', 'source', 'stdin', 'time_limit_ms', 'memory_kb')
redis.call('HDEL', key, 'slug', 'source', 'stdin', 'time_limit_ms', 'memory_kb')
req[6] = tostring(ttl)
return req
`)

func (r runRedis) start(ctx context.Context, run RunRecord) (judge.RunRequest, time.Time, error) {
	var update []byte
	if run.Status == StatusQueued {
		run.Status = StatusRunning
		run.UpdatedAt = time.Now().UTC()
		var err error
		update, err = json.Marshal(run)
		if err != nil {
			return judge.RunRequest{}, time.Time{}, err
		}
	}
	// Use the local monotonic clock before the round trip. Queueing and network
	// time are part of the same budget as execution, with no host clock skew.
	start := time.Now()
	fields, err := startRunScript.Run(ctx, r.client, []string{r.key(run.ID)}, update).StringSlice()
	if errors.Is(err, redis.Nil) {
		return judge.RunRequest{}, time.Time{}, errRunNotFound
	}
	if err != nil {
		return judge.RunRequest{}, time.Time{}, runStorageError(ctx, err)
	}
	if len(fields) != 6 || !catalogSlug.MatchString(fields[0]) || fields[1] == "" {
		return judge.RunRequest{}, time.Time{}, errRunUnavailable
	}
	limit, errLimit := strconv.ParseInt(fields[3], 10, 32)
	memory, errMemory := strconv.ParseInt(fields[4], 10, 32)
	ttl, errTTL := strconv.ParseInt(fields[5], 10, 64)
	if errLimit != nil || errMemory != nil || errTTL != nil || limit <= 0 || memory <= 0 || ttl <= 0 {
		return judge.RunRequest{}, time.Time{}, errRunUnavailable
	}
	return judge.RunRequest{
		LanguageSlug: fields[0], Source: []byte(fields[1]), Stdin: fields[2],
		Timeout: time.Duration(limit) * time.Millisecond, MemoryKB: memory,
	}, start.Add(time.Duration(ttl) * time.Millisecond), nil
}

// Removing result_ttl_ms makes the first completion final. CompleteRun can
// also finish a queued job directly, so discard any unclaimed inputs here.
var finishRunScript = redis.NewScript(`
local key, slots = KEYS[1], KEYS[2]
if redis.call('PTTL', key) <= 0 then return -1 end
local ttl = redis.call('HGET', key, 'result_ttl_ms')
if not ttl then return 0 end
redis.call('ZREM', slots, ARGV[1])
redis.call('HSET', key, 'record', ARGV[2])
redis.call('HDEL', key, 'source', 'stdin', 'slug', 'time_limit_ms', 'memory_kb', 'result_ttl_ms')
redis.call('PEXPIRE', key, ttl)
return 1
`)

func (r runRedis) finish(ctx context.Context, run RunRecord, result judge.Result) (RunRecord, error) {
	finished := runWithResult(run, result)
	record, err := json.Marshal(finished)
	if err != nil {
		return RunRecord{}, err
	}
	keys := []string{r.key(run.ID), r.slots(run.UserID)}
	written, err := finishRunScript.Run(ctx, r.client, keys, run.ID, record).Int()
	if err != nil {
		return RunRecord{}, runStorageError(ctx, err)
	}
	switch written {
	case 1:
		return finished, nil
	case 0:
		return r.get(ctx, run.ID)
	default:
		return RunRecord{}, errRunNotFound
	}
}

func runStorageError(ctx context.Context, err error) error {
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return ctx.Err()
	}
	return errRunUnavailable
}
