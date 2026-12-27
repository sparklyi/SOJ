package submission

import (
	"context"
	"time"

	"SOJ/internal/postgres/db"
)

const maxDispatchRetries = 5

func (r *SQLRepository) ClaimPendingJudgeAttempts(ctx context.Context, limit int32) ([]db.ClaimPendingJudgeAttemptsRow, error) {
	return r.q.ClaimPendingJudgeAttempts(ctx, limit)
}

// No rows affected means a result or a newer lease already won. The late
// acknowledgement must not change the attempt again.
func (r *SQLRepository) MarkJudgeAttemptDispatched(ctx context.Context, id int64, retryCount int16, traceID string) error {
	_, err := r.q.MarkJudgeAttemptDispatched(ctx, db.MarkJudgeAttemptDispatchedParams{
		ID: id, RetryCount: retryCount, TraceID: text(traceID),
	})
	return err
}

func (r *SQLRepository) RetryJudgeAttemptDispatch(ctx context.Context, id int64, retryCount int16, traceID string, retryAt time.Time, failure dispatchFailure) error {
	_, err := r.q.RetryJudgeAttemptDispatch(ctx, db.RetryJudgeAttemptDispatchParams{
		ID: id, RetryCount: retryCount, MaxRetries: maxDispatchRetries,
		TraceID: text(traceID), RetryAt: timestamptz(retryAt), ErrorMessage: text(failure.reason), Uncertain: failure.uncertain,
	})
	return err
}

func (r *SQLRepository) ResetStaleJudgeAttempts(ctx context.Context, before time.Time) (int64, error) {
	return r.q.ResetStaleJudgeAttempts(ctx, db.ResetStaleJudgeAttemptsParams{
		BeforeTime: timestamptz(before), MaxRetries: maxDispatchRetries,
	})
}
