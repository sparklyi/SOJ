package submission

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"SOJ/internal/queue"
)

type retryWriteStoreRecorder struct {
	calls     *[]string
	retryAt   *[]time.Time
	retryErr  error
	queuedErr error
}

func (s *retryWriteStoreRecorder) RetryJudgeTask(
	_ context.Context,
	_ int64,
	nextAttemptAt time.Time,
	_ string,
) (JudgeTaskRecord, error) {
	*s.calls = append(*s.calls, "retry")
	if s.retryAt != nil {
		*s.retryAt = append(*s.retryAt, nextAttemptAt)
	}
	return JudgeTaskRecord{}, s.retryErr
}

func (s *retryWriteStoreRecorder) MarkSubmissionQueued(
	_ context.Context,
	_ int64,
) (SubmissionRecord, error) {
	*s.calls = append(*s.calls, "queued")
	return SubmissionRecord{}, s.queuedErr
}

func (s *retryWriteStoreRecorder) MarkJudgeTaskDead(
	_ context.Context,
	_ int64,
	_ string,
) (JudgeTaskRecord, error) {
	*s.calls = append(*s.calls, "dead")
	return JudgeTaskRecord{}, nil
}

type retryWriteQueueRecorder struct {
	calls *[]string
}

func (q *retryWriteQueueRecorder) Ack(
	_ context.Context,
	messageID string,
) error {
	*q.calls = append(*q.calls, "ack:"+messageID)
	return nil
}

func (q *retryWriteQueueRecorder) DeadLetter(
	_ context.Context,
	_ queue.Message,
	_ string,
) error {
	*q.calls = append(*q.calls, "dead-letter")
	return nil
}

func TestTaskFailureHandlerRetryWriteOrder(t *testing.T) {
	retryErr := errors.New("retry write failed")
	queuedErr := errors.New("submission status write failed")

	tests := []struct {
		name       string
		retryErr   error
		queuedErr  error
		wantResult string
		wantErr    error
		wantCalls  []string
	}{
		{
			name:       "successful retry",
			wantResult: "retry",
			wantCalls:  []string{"retry", "queued", "ack:1-0"},
		},
		{
			name:       "retry write failure",
			retryErr:   retryErr,
			wantResult: "error",
			wantErr:    retryErr,
			wantCalls:  []string{"retry"},
		},
		{
			name:       "submission status write failure",
			queuedErr:  queuedErr,
			wantResult: "error",
			wantErr:    queuedErr,
			wantCalls:  []string{"retry", "queued"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string

			store := &retryWriteStoreRecorder{
				calls:     &calls,
				retryErr:  tt.retryErr,
				queuedErr: tt.queuedErr,
			}

			taskQueue := &retryWriteQueueRecorder{
				calls: &calls,
			}

			handler := NewTaskFailureHandler(
				store, taskQueue, 3, nil, nil,
			)

			submissionID := int64(2)

			message := queue.Message{
				ID:     "1-0",
				TaskID: 1,
			}

			task := JudgeTaskRecord{
				ID:           1,
				SubmissionID: &submissionID,
				Attempts:     1,
			}

			result, err := handler.retryOrDead(
				t.Context(),
				message,
				task,
				errors.New("judge unavailable"),
			)

			if !errors.Is(err, tt.wantErr) {
				t.Errorf(
					"retryOrDead() error = %v, want %v",
					err, tt.wantErr,
				)
			}

			if result != tt.wantResult {
				t.Errorf(
					"retryOrDead() result = %q, want %q",
					result, tt.wantResult,
				)
			}

			if !slices.Equal(calls, tt.wantCalls) {
				t.Errorf(
					"call order = %v, want %v",
					calls, tt.wantCalls,
				)
			}
		})
	}
}

func TestTaskFailureHandlerDefaultRetrySchedule(t *testing.T) {
	fixed := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)

	tests := []struct {
		name       string
		attempts   int32
		wantResult string
		wantDelay  time.Duration
		wantCalls  []string
	}{
		{
			name:       "attempt 0",
			attempts:   0,
			wantResult: "retry",
			wantDelay:  5 * time.Second,
		},
		{
			name:       "attempt 1",
			attempts:   1,
			wantResult: "retry",
			wantDelay:  30 * time.Second,
		},
		{
			name:       "attempt 2",
			attempts:   2,
			wantResult: "retry",
			wantDelay:  2 * time.Minute,
		},
		{
			name:       "attempt 3",
			attempts:   3,
			wantResult: "retry",
			wantDelay:  10 * time.Minute,
		},
		{
			name:       "attempt 4",
			attempts:   4,
			wantResult: "retry",
			wantDelay:  30 * time.Minute,
		},
		{
			name:       "attempt 5 is terminal",
			attempts:   5,
			wantResult: "dead",
			wantCalls:  []string{"dead", "dead-letter", "ack:1-0"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			var retryAt []time.Time

			store := &retryWriteStoreRecorder{
				calls:   &calls,
				retryAt: &retryAt,
			}

			taskQueue := &retryWriteQueueRecorder{
				calls: &calls,
			}

			handler := NewTaskFailureHandler(
				store, taskQueue, 0, nil,
				func() time.Time { return fixed },
			)

			submissionID := int64(2)

			message := queue.Message{
				ID:     "1-0",
				TaskID: 1,
			}

			task := JudgeTaskRecord{
				ID:           1,
				SubmissionID: &submissionID,
				Attempts:     tt.attempts,
			}

			result, err := handler.retryOrDead(
				t.Context(),
				message,
				task,
				errors.New("judge unavailable"),
			)
			if err != nil {
				t.Fatalf("retryOrDead() error = %v", err)
			}

			if result != tt.wantResult {
				t.Errorf(
					"retryOrDead() result = %q, want %q",
					result, tt.wantResult,
				)
			}

			// Write order on the retry path is covered by
			// TestTaskFailureHandlerRetryWriteOrder.
			if tt.wantCalls != nil && !slices.Equal(calls, tt.wantCalls) {
				t.Errorf(
					"call order = %v, want %v",
					calls, tt.wantCalls,
				)
			}

			var wantRetryAt []time.Time
			if tt.wantResult == "retry" {
				wantRetryAt = []time.Time{fixed.Add(tt.wantDelay)}
			}

			if !slices.EqualFunc(
				retryAt, wantRetryAt, time.Time.Equal,
			) {
				t.Errorf(
					"retry timestamps = %v, want %v",
					retryAt, wantRetryAt,
				)
			}
		})
	}
}
