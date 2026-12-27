package submission

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"testing"
	"time"

	"SOJ/internal/auth"
	judgeevents "SOJ/internal/judge/events"
	"SOJ/internal/judgecore"
	"SOJ/internal/queue"

	"github.com/redis/go-redis/v9"
)

type resultStream struct{ *queue.RedisStreamQueue }

func (s resultStream) PublishResult(ctx context.Context, event judgeevents.ResultEvent) (string, error) {
	if err := event.Validate(); err != nil {
		return "", err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return "", err
	}
	return s.Publish(ctx, 0, payload)
}

// Exercise the wire format on both sides of the worker. Only the object
// archive is local to the fixture. The agent compiles the actual stored Go
// source, and a duplicate result traverses the consumer a second time.
func TestFormalDispatchThroughRedisAndJudgeCore(t *testing.T) {
	addr := os.Getenv("SOJ_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("SOJ_TEST_REDIS_ADDR is not set")
	}
	f := newOutcomeFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true})
	prefix := "soj:test:formal:" + rand.Text()
	requestKey, resultKey := prefix+":request", prefix+":result"
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := client.Del(cleanupCtx, requestKey, resultKey).Err(); err != nil {
			t.Errorf("delete test streams: %v", err)
		}
		if err := client.Close(); err != nil {
			t.Errorf("close test redis: %v", err)
		}
	})
	requests := queue.NewRedisStreamQueue(client, queue.RedisStreamConfig{Stream: requestKey, Group: "agent", StartID: "0"})
	results := queue.NewRedisStreamQueue(client, queue.RedisStreamConfig{Stream: resultKey, Group: "worker", StartID: "0"})
	for _, q := range []*queue.RedisStreamQueue{requests, results} {
		if err := q.Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}

	archive := testcaseCacheArchive(t, map[string]string{"1.in": "20 22\n", "1.ans": "42\n"})
	objects := &testcaseCacheStorage{objects: map[string][]byte{"first.zip": archive}}
	f.exec(t, "UPDATE test_case_sets SET checksum_sha256=$1, size_bytes=$2, case_count=1 WHERE id=$3", testcaseCacheRef(archive, f.setID).ChecksumSHA256, len(archive), f.setID)
	f.exec(t, "UPDATE problems SET time_limit_ms=5000,memory_limit_kb=262144 WHERE id=$1", f.problemID)
	f.exec(t, "UPDATE languages SET time_limit_ms=5000,memory_limit_kb=262144 WHERE id=$1", f.languageID)
	in := f.input(nil)
	in.Source = []byte(`package main
import "fmt"
func main() { var a, b int; fmt.Scan(&a, &b); fmt.Println(a+b) } // private fixture
`)
	s, err := f.repo.CreateSubmissionWithAttempt(ctx, f.userID, in)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := NewTaskDispatcher(TaskDispatcherOptions{Store: f.repo, Queue: requests})
	if n, err := dispatcher.DispatchPending(ctx, 1); err != nil || n != 1 {
		t.Fatalf("dispatch=%d,err=%v", n, err)
	}
	request, err := requests.Consume(ctx, 1, time.Second)
	if err != nil || len(request) != 1 || request[0].TaskID != s.LatestAttemptID {
		t.Fatalf("requests=%d,err=%v", len(request), err)
	}
	agent := NewCoreAsyncAgent(CoreAsyncAgentOptions{
		Core: judgecore.New(judgecore.Options{}), Languages: testCatalog(t),
		TestcaseLoader: NewTestcaseCache(objects, TestcaseCacheOptions{}), ResultPublisher: resultStream{results},
	})
	if err := agent.ProcessRequestMessage(ctx, request[0], requests); err != nil {
		t.Fatal(err)
	}
	messages, err := results.Consume(ctx, 1, time.Second)
	if err != nil || len(messages) != 1 || bytes.Contains(messages[0].Payload, []byte("private fixture")) {
		t.Fatalf("invalid result stream, count=%d err=%v", len(messages), err)
	}
	consumer := NewResultConsumer(f.repo)
	for range 2 {
		if err := consumer.ProcessResultMessage(ctx, messages[0], results); err != nil {
			t.Fatal(err)
		}
	}
	view, err := NewSubmissionReader(f.repo, nil).GetSubmission(ctx, auth.Actor{UserID: f.userID}, s.ID)
	if err != nil || view.Result == nil || view.Result.AttemptID != s.LatestAttemptID || view.Result.Status != StatusAccepted ||
		len(view.Cases) != 1 || view.Cases[0].Status != StatusAccepted {
		t.Fatalf("result=%+v,err=%v", view.Result, err)
	}
	for _, q := range []*queue.RedisStreamQueue{requests, results} {
		stats, err := q.Stats(ctx)
		if err != nil || stats.Depth != 0 || stats.Pending != 0 {
			t.Fatalf("retained payload or unacknowledged work: %+v %v", stats, err)
		}
	}
}
