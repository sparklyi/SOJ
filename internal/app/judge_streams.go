package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"SOJ/internal/config"
	"SOJ/internal/queue"

	"github.com/redis/go-redis/v9"
)

// Formal requests carry the source and a pinned test case reference. Self-runs
// carry only an ID. Start new groups at 0 so work queued before agent startup
// is consumed as well.
//
// judgeAgentStreams selects which request streams an agent consumes.
type judgeAgentStreams struct {
	submissions bool
	runs        bool
}

// parseJudgeAgentStreams reads redis.agent_streams. "all" (the default) keeps
// one agent on both streams and sharing its sandbox slots; "runs" lets an
// operator dedicate a process to the playground so it cannot touch submission
// latency.
func parseJudgeAgentStreams(value string) (judgeAgentStreams, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", config.AgentStreamsAll:
		return judgeAgentStreams{submissions: true, runs: true}, nil
	case config.AgentStreamsSubmissions:
		return judgeAgentStreams{submissions: true}, nil
	case config.AgentStreamsRuns:
		return judgeAgentStreams{runs: true}, nil
	default:
		return judgeAgentStreams{}, fmt.Errorf("redis.agent_streams must be %q, %q or %q, got %q",
			config.AgentStreamsAll, config.AgentStreamsSubmissions, config.AgentStreamsRuns, value)
	}
}

// judgeRequestStream is one request stream an agent consumes, named so readiness
// can report which one is unreachable.
type judgeRequestStream struct {
	Name  string
	Queue queue.TaskQueue
}

// judgeAgentRequestQueues builds the streams this agent consumes, in a stable
// order so readiness keys do not move between restarts.
func judgeAgentRequestQueues(client *redis.Client, cfg config.Config, streams judgeAgentStreams) []judgeRequestStream {
	queues := make([]judgeRequestStream, 0, 2)
	if streams.submissions {
		queues = append(queues, judgeRequestStream{
			Name: "submissions",
			Queue: queue.NewRedisStreamQueue(client, queue.RedisStreamConfig{
				Stream:     cfg.Redis.Stream,
				Group:      cfg.Redis.AgentGroup,
				Consumer:   judgeAgentConsumerName(),
				StartID:    "0",
				MaxLen:     cfg.Redis.StreamMaxLen,
				DeadMaxLen: cfg.Redis.DeadStreamMaxLen,
			}),
		})
	}
	if streams.runs {
		queues = append(queues, judgeRequestStream{
			Name: "runs",
			Queue: queue.NewRedisStreamQueue(client, queue.RedisStreamConfig{
				Stream:     cfg.Redis.RunStream,
				Group:      cfg.Redis.RunGroup,
				Consumer:   judgeAgentConsumerName(),
				StartID:    "0",
				MaxLen:     cfg.Redis.StreamMaxLen,
				DeadMaxLen: cfg.Redis.DeadStreamMaxLen,
			}),
		})
	}
	return queues
}

// XREADGROUP with ">" returns only new entries. Periodically reclaim pending
// entries left by disconnected agents and workers before waiting for new ones.
// Each reader belongs to one consume loop.
type streamReader struct {
	queue     queue.TaskQueue
	idle      time.Duration
	nextClaim time.Time
}

func (r *streamReader) read(ctx context.Context, limit int, block time.Duration) ([]queue.Message, error) {
	if now := time.Now(); !now.Before(r.nextClaim) {
		messages, err := r.queue.ClaimStale(ctx, r.idle, limit)
		if len(messages) < limit {
			r.nextClaim = now.Add(min(r.idle, 5*time.Second))
		}
		if err != nil || len(messages) > 0 {
			return messages, err
		}
	}
	return r.queue.Consume(ctx, limit, block)
}

// Only the identifier and a fixed reason go to the dead-letter stream. If
// recording it fails, preserve the original delivery for a later retry.
func discardInvalidMessage(ctx context.Context, stream queue.TaskQueue, message queue.Message, reason string) error {
	if err := stream.DeadLetter(ctx, message, reason); err != nil {
		return err
	}
	return stream.Ack(ctx, message.ID)
}
