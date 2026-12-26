package queue

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// DefaultStreamMaxLen bounds retained request and result stream history.
	DefaultStreamMaxLen int64 = 100_000
	// DefaultDeadStreamMaxLen bounds retained dead-letter stream history.
	DefaultDeadStreamMaxLen int64 = 10_000
)

type RedisStreamConfig struct {
	Stream     string
	Group      string
	Consumer   string
	StartID    string
	MaxLen     int64
	DeadMaxLen int64
}

type RedisStreamQueue struct {
	client redis.UniversalClient
	cfg    RedisStreamConfig

	// claimMu guards claimCursor, the XAUTOCLAIM scan position for this
	// queue instance. It is in-memory only and is not persisted.
	claimMu     sync.Mutex
	claimCursor string
}

func NewRedisStreamQueue(client redis.UniversalClient, cfg RedisStreamConfig) *RedisStreamQueue {
	if cfg.Stream == "" {
		cfg.Stream = "soj:judge:tasks"
	}
	if cfg.Group == "" {
		cfg.Group = "judge-workers"
	}
	if cfg.Consumer == "" {
		cfg.Consumer = "worker"
	}
	if cfg.StartID == "" {
		cfg.StartID = "$"
	}
	if cfg.MaxLen <= 0 {
		cfg.MaxLen = DefaultStreamMaxLen
	}
	if cfg.DeadMaxLen <= 0 {
		cfg.DeadMaxLen = DefaultDeadStreamMaxLen
	}
	return &RedisStreamQueue{client: client, cfg: cfg}
}

func (q *RedisStreamQueue) Ensure(ctx context.Context) error {
	err := q.client.XGroupCreateMkStream(ctx, q.cfg.Stream, q.cfg.Group, q.cfg.StartID).Err()
	if err == nil || strings.Contains(err.Error(), "BUSYGROUP") {
		return nil
	}
	return err
}

func (q *RedisStreamQueue) Ready(ctx context.Context) error {
	groups, err := q.client.XInfoGroups(ctx, q.cfg.Stream).Result()
	if err != nil {
		return err
	}
	if !redisStreamHasGroup(groups, q.cfg.Group) {
		return fmt.Errorf("redis stream %s missing consumer group %s", q.cfg.Stream, q.cfg.Group)
	}
	return nil
}

func (q *RedisStreamQueue) Stats(ctx context.Context) (QueueStats, error) {
	pipe := q.client.Pipeline()

	infoCmd := pipe.XInfoStream(ctx, q.cfg.Stream)
	pendingCmd := pipe.XPending(ctx, q.cfg.Stream, q.cfg.Group)

	_, execErr := pipe.Exec(ctx)

	info, infoErr := infoCmd.Result()
	pending, pendingErr := pendingCmd.Result()

	// Preserve pipeline-level errors that are not already represented
	// by either individual command error.
	if execErr != nil &&
		!errors.Is(infoErr, execErr) &&
		!errors.Is(execErr, infoErr) &&
		!errors.Is(pendingErr, execErr) &&
		!errors.Is(execErr, pendingErr) {
		return QueueStats{}, execErr
	}

	return redisQueueStatsFromRedis(
		info,
		infoErr,
		pending,
		pendingErr,
		time.Now(),
	)
}

func (q *RedisStreamQueue) Publish(ctx context.Context, taskID int64, payload []byte) (string, error) {
	id, err := q.client.XAdd(ctx, &redis.XAddArgs{
		Stream: q.cfg.Stream,
		MaxLen: q.cfg.MaxLen,
		Approx: true,
		Values: map[string]any{
			"task_id": strconv.FormatInt(taskID, 10),
			"payload": string(payload),
		},
	}).Result()
	if err != nil {
		return "", err
	}
	return id, nil
}

func (q *RedisStreamQueue) Consume(ctx context.Context, limit int, block time.Duration) ([]Message, error) {
	if limit <= 0 {
		limit = 1
	}
	streams, err := q.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    q.cfg.Group,
		Consumer: q.cfg.Consumer,
		Streams:  []string{q.cfg.Stream, ">"},
		Count:    int64(limit),
		Block:    block,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return redisMessages(streams), nil
}

func (q *RedisStreamQueue) ClaimStale(ctx context.Context, minIdle time.Duration, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 1
	}
	q.claimMu.Lock()
	defer q.claimMu.Unlock()
	start := q.claimCursor
	if start == "" {
		start = "0-0"
	}
	messages, next, err := q.client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream:   q.cfg.Stream,
		Group:    q.cfg.Group,
		Consumer: q.cfg.Consumer,
		MinIdle:  minIdle,
		Start:    start,
		Count:    int64(limit),
	}).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		// Keep the previous cursor so a failed scan retries the same range.
		return nil, err
	}
	// Advance past the entire page, even when it contains a bad entry.
	q.claimCursor = next
	return xMessages(messages), nil
}

// Reset idle time only if this consumer still owns the delivery. A delayed
// heartbeat must never steal a message from the replacement agent or revive
// an acknowledged message. JUSTID avoids re-reading source or incrementing
// the delivery count.
const refreshPending = `
local entries = redis.call("XPENDING", KEYS[1], ARGV[1], ARGV[3], ARGV[3], 1)
if #entries == 0 or entries[1][2] ~= ARGV[2] then return 0 end
return #redis.call("XCLAIM", KEYS[1], ARGV[1], ARGV[2], 0, ARGV[3], "JUSTID")`

func (q *RedisStreamQueue) RefreshPending(ctx context.Context, id string) (bool, error) {
	n, err := q.client.Eval(ctx, refreshPending, []string{q.cfg.Stream}, q.cfg.Group, q.cfg.Consumer, id).Int64()
	return n != 0, err
}

// Each stream has a single consumer group. Remove consumed payloads (including
// source code) at the same time as acknowledgement, even if the consumer exits
// immediately afterwards. A late duplicate ACK is a no-op.
const ackAndRemove = `
if redis.call("XACK", KEYS[1], ARGV[1], ARGV[2]) == 1 then
    return redis.call("XDEL", KEYS[1], ARGV[2])
end
return 0`

func (q *RedisStreamQueue) Ack(ctx context.Context, messageID string) error {
	return q.client.Eval(ctx, ackAndRemove, []string{q.cfg.Stream}, q.cfg.Group, messageID).Err()
}

// Keep identifiers for diagnosis without copying private request or result data.
func (q *RedisStreamQueue) DeadLetter(ctx context.Context, message Message, reason string) error {
	_, err := q.client.XAdd(ctx, &redis.XAddArgs{
		Stream: q.cfg.Stream + ":dead",
		MaxLen: q.cfg.DeadMaxLen,
		Approx: true,
		Values: map[string]any{
			"original_id": message.ID,
			"task_id":     strconv.FormatInt(message.TaskID, 10),
			"attempts":    strconv.Itoa(message.Attempts),
			"reason":      reason,
		},
	}).Result()
	return err
}

func (q *RedisStreamQueue) Close() error {
	return q.client.Close()
}

func redisMessages(streams []redis.XStream) []Message {
	if len(streams) == 1 {
		return xMessages(streams[0].Messages)
	}
	var messages []Message
	for _, stream := range streams {
		messages = append(messages, xMessages(stream.Messages)...)
	}
	return messages
}

func xMessages(items []redis.XMessage) []Message {
	if len(items) == 0 {
		return nil
	}
	messages := make([]Message, len(items))
	for i, item := range items {
		message, err := xMessage(item)
		if err != nil {
			// Preserve only the ID for rejection by the consumer. Do not
			// drop valid neighbors or replay the same broken page forever.
			message = Message{ID: item.ID}
		}
		messages[i] = message
	}
	return messages
}

func xMessage(item redis.XMessage) (Message, error) {
	taskID, err := strconv.ParseInt(fmt.Sprint(item.Values["task_id"]), 10, 64)
	if err != nil {
		return Message{}, fmt.Errorf("invalid task_id in stream message %s: %w", item.ID, err)
	}
	attempts := 0
	if value, ok := item.Values["attempts"]; ok {
		attempts, _ = strconv.Atoi(fmt.Sprint(value))
	}
	return Message{
		ID:       item.ID,
		TaskID:   taskID,
		Payload:  []byte(fmt.Sprint(item.Values["payload"])),
		Attempts: attempts,
	}, nil
}

func redisStreamHasGroup(groups []redis.XInfoGroup, name string) bool {
	for _, group := range groups {
		if group.Name == name {
			return true
		}
	}
	return false
}

func redisQueueStatsFromRedis(info *redis.XInfoStream, infoErr error, pending *redis.XPending, pendingErr error, now time.Time) (QueueStats, error) {
	var stats QueueStats
	if infoErr != nil && !redisQueueStatsMissing(infoErr) {
		return QueueStats{}, infoErr
	}
	if infoErr == nil && info != nil {
		stats.Depth = info.Length
	}
	if pendingErr != nil && !redisQueueStatsMissing(pendingErr) {
		return QueueStats{}, pendingErr
	}
	if pendingErr == nil && pending != nil {
		stats.Pending = pending.Count
		stats.OldestPendingAge = redisStreamIDAge(pending.Lower, now)
	}
	return stats, nil
}

func redisQueueStatsMissing(err error) bool {
	if errors.Is(err, redis.Nil) {
		return true
	}
	message := strings.ToUpper(err.Error())
	// XPENDING answers NOGROUP when the consumer group is gone. XINFO STREAM
	// answers "ERR no such key" when the stream itself was never created or has
	// been deleted; both mean the queue has no history to report yet. The key
	// check stays anchored to the start of a Redis reply so a wrapped error that
	// merely mentions a missing key is still returned to the caller.
	return strings.Contains(message, "NOGROUP") || strings.HasPrefix(message, "ERR NO SUCH KEY")
}

func redisStreamIDAge(id string, now time.Time) time.Duration {
	if id == "" {
		return 0
	}
	milliseconds, _, ok := strings.Cut(id, "-")
	if !ok {
		return 0
	}
	value, err := strconv.ParseInt(milliseconds, 10, 64)
	if err != nil {
		return 0
	}
	age := now.Sub(time.UnixMilli(value))
	if age < 0 {
		return 0
	}
	return age
}
