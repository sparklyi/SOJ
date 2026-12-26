package queue

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestRedisStreamDeliveryAndCleanup(t *testing.T) {
	addr := os.Getenv("SOJ_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("SOJ_TEST_REDIS_ADDR not set")
	}
	ctx := t.Context()
	client := redis.NewClient(&redis.Options{Addr: addr})
	stream := fmt.Sprintf("test:stream:%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_ = client.Del(context.WithoutCancel(ctx), stream, stream+":dead").Err()
		_ = client.Close()
	})
	q := NewRedisStreamQueue(client, RedisStreamConfig{Stream: stream, Group: "agent", StartID: "0"})
	id, err := q.Publish(ctx, 7, []byte("private source"))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	// No group had been created when the API published the first message.
	messages, err := q.Consume(ctx, 1, time.Second)
	if err != nil || len(messages) != 1 || messages[0].ID != id {
		t.Fatalf("missed early work: %d messages, %v", len(messages), err)
	}
	// Simulate a long judgment without sleeping. Refreshing a delivery
	// protects it from a stale scan while the agent is still executing.
	if err := client.Do(ctx, "XCLAIM", stream, "agent", q.cfg.Consumer, 0, id, "IDLE", 3600000, "JUSTID").Err(); err != nil {
		t.Fatal(err)
	}
	if ok, err := q.RefreshPending(ctx, id); err != nil || !ok {
		t.Fatalf("refresh owned entry: ok=%v err=%v", ok, err)
	}
	other := NewRedisStreamQueue(client, RedisStreamConfig{Stream: stream, Group: "agent", Consumer: "replacement"})
	if batch, err := other.ClaimStale(ctx, 30*time.Minute, 1); err != nil || len(batch) != 0 {
		t.Fatalf("long judgment was reclaimed: %d entries, %v", len(batch), err)
	}
	claimed, err := other.ClaimStale(ctx, 0, 1)
	if err != nil || len(claimed) != 1 || claimed[0].TaskID != 7 {
		t.Fatalf("claim: %d messages, %v", len(claimed), err)
	}
	if ok, err := q.RefreshPending(ctx, id); err != nil || ok {
		t.Fatalf("previous owner renewed the delivery: ok=%v err=%v", ok, err)
	}
	if err := other.DeadLetter(ctx, claimed[0], "invalid request"); err != nil {
		t.Fatal(err)
	}
	for _, consumer := range []*RedisStreamQueue{other, q} {
		if err := consumer.Ack(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := other.RefreshPending(ctx, id); err != nil || ok {
		t.Fatalf("acknowledged message renewed: ok=%v err=%v", ok, err)
	}
	stats, err := q.Stats(ctx)
	if err != nil || stats.Pending != 0 || stats.Depth != 0 {
		t.Fatalf("stats after ack: %+v, %v", stats, err)
	}
	dead, err := client.XRange(ctx, stream+":dead", "-", "+").Result()
	if err != nil || len(dead) != 1 || dead[0].Values["payload"] != nil || dead[0].Values["task_id"] != "7" {
		t.Errorf("dead-letter payload retained or identifier lost: %v", err)
	}
}
