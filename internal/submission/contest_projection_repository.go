package submission

import (
	"context"
	"errors"

	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
)

// Lock before assigning the finish timestamp. The next statement sees all
// earlier results for this participant even when this lock had to wait.
func lockSubmissionScore(ctx context.Context, q *db.Queries, attempt db.LockJudgeAttemptForResultRow) (*db.RecomputeSubmissionScoreParams, error) {
	if !attempt.ContestID.Valid {
		return nil, nil
	}
	params := db.LockSubmissionParticipantParams{ContestID: attempt.ContestID.Int64, UserID: attempt.UserID}
	start, err := q.LockSubmissionParticipant(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		// Staff may submit without registering. Their results do not rank.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &db.RecomputeSubmissionScoreParams{ContestID: params.ContestID, UserID: params.UserID, StartAt: start}, nil
}
