package submission

import (
	"context"
	"slices"
	"strings"

	"SOJ/internal/apperror"
	"SOJ/internal/authz"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
)

func (r *SQLRepository) CreateRejudgeBatchWithItems(ctx context.Context, input CreateRejudgeBatchRecordInput) (RejudgeBatchRecord, error) {
	if !validRejudgeTarget(input.ProblemID, input.ContestID) {
		return RejudgeBatchRecord{}, apperror.BadRequest("rejudge.target_invalid", "exactly one rejudge target is required")
	}
	input.Reason = strings.TrimSpace(input.Reason)
	if input.Reason == "" || !validText(input.Reason, 500) {
		return RejudgeBatchRecord{}, apperror.BadRequest("rejudge.reason_invalid", "invalid rejudge reason")
	}
	var batch RejudgeBatchRecord
	err := r.withTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := lockRejudgeTarget(ctx, q, input); err != nil {
			return err
		}
		params := db.CreateRejudgeBatchParams{
			ProblemID: int8Ptr(input.ProblemID), ContestID: int8Ptr(input.ContestID),
			RequestedByUserID: input.RequestedByUserID, RequestReason: input.Reason,
			RequestedAt: timestamptz(input.RequestedAt),
		}
		id, err := q.CreateRejudgeBatch(ctx, params)
		if err != nil {
			return err
		}
		count, err := q.CreateRejudgeAttempts(ctx, db.CreateRejudgeAttemptsParams{
			BatchID: id, ProblemID: params.ProblemID, ContestID: params.ContestID,
		})
		if err != nil {
			return err
		}
		if count == 0 {
			return ErrNoRejudgeSubmissions // rolls back the header too
		}
		if input.ContestID != nil {
			if err := q.ClearRejudgeStandingsFinalization(ctx, *input.ContestID); err != nil {
				return err
			}
		}
		batch, err = getRejudgeBatch(ctx, q, id)
		return err
	})
	if err != nil {
		return RejudgeBatchRecord{}, err
	}
	return batch, nil
}

// The HTTP policy can run before another transaction edits the target or its
// grants. Authorize against the locked target before adding any members.
func lockRejudgeTarget(ctx context.Context, q *db.Queries, input CreateRejudgeBatchRecordInput) error {
	if input.ProblemID != nil {
		if _, err := q.LockRejudgeProblem(ctx, *input.ProblemID); err != nil {
			return mapNotFound(err, "problem.not_ready", "problem is not published")
		}
		return authorizeRejudgeActor(ctx, q, input.RequestedByUserID, nil, 0)
	}
	contest, err := q.LockRejudgeContest(ctx, *input.ContestID)
	if err != nil {
		return mapNotFound(err, "contest.not_found", "contest not found")
	}
	if err := authorizeRejudgeActor(ctx, q, input.RequestedByUserID, input.ContestID, contest.OwnerUserID); err != nil {
		return err
	}
	now, err := q.SubmissionClock(ctx)
	if err != nil {
		return err
	}
	if contest.Status != publishedContest || now.Time.Before(contest.EndAt.Time) {
		return apperror.Conflict("rejudge.contest_not_ended", "contest must be ended before rejudge")
	}
	return q.LockContestRejudgeProblems(ctx, contest.ID)
}

func authorizeRejudgeActor(ctx context.Context, q *db.Queries, actorID int64, contestID *int64, ownerID int64) error {
	account, err := lockSubmissionAccount(ctx, q, actorID, contestID)
	if err != nil {
		return err
	}
	if contestID == nil {
		if !slices.Contains(account.Permissions, string(authz.PermissionSubmissionRejudge)) {
			return apperror.Forbidden("rejudge.not_allowed", "rejudge permission required")
		}
		return nil
	}
	if !managesSubmissionContest(account, ownerID) && !slices.Contains(account.Permissions, string(authz.PermissionContestJudge)) {
		return apperror.Forbidden("contest.not_allowed", "contest judge permission required")
	}
	return nil
}

func (r *SQLRepository) GetRejudgeTarget(ctx context.Context, id int64) (RejudgeBatchTarget, error) {
	row, err := r.q.GetRejudgeTarget(ctx, id)
	return RejudgeBatchTarget{ProblemID: int8Value(row.ProblemID), ContestID: int8Value(row.ContestID)},
		mapNotFound(err, "rejudge.not_found", "rejudge batch not found")
}

// The target was authorized outside the transaction. All mutable fields,
// including the aggregate progress and individual items, share a snapshot.
func (r *SQLRepository) GetRejudgeBatchDetail(ctx context.Context, id int64) (RejudgeBatchDetail, error) {
	var detail RejudgeBatchDetail
	err := r.withReadSnapshot(ctx, func(q *db.Queries) error {
		var err error
		detail.Batch, err = getRejudgeBatch(ctx, q, id)
		if err != nil {
			return err
		}
		detail.Items, err = listRejudgeBatchItems(ctx, q, id)
		return err
	})
	if err != nil {
		return RejudgeBatchDetail{}, err
	}
	return detail, nil
}

func (r *SQLRepository) GetRejudgeBatch(ctx context.Context, id int64) (RejudgeBatchRecord, error) {
	return getRejudgeBatch(ctx, r.q, id)
}

func getRejudgeBatch(ctx context.Context, q *db.Queries, id int64) (RejudgeBatchRecord, error) {
	rows, err := q.ListRejudgeBatches(ctx, db.ListRejudgeBatchesParams{BatchID: int8Ptr(&id), Limit: 1})
	if err != nil {
		return RejudgeBatchRecord{}, err
	}
	if len(rows) == 0 {
		return RejudgeBatchRecord{}, apperror.NotFound("rejudge.not_found", "rejudge batch not found")
	}
	return rejudgeBatchRecord(rows[0]), nil
}

func (r *SQLRepository) ListRejudgeBatches(ctx context.Context, input ListRejudgeBatchesInput) ([]RejudgeBatchRecord, int64, error) {
	params := db.ListRejudgeBatchesParams{
		ViewerID:  input.viewerID,
		ProblemID: int8Ptr(input.ProblemID), ContestID: int8Ptr(input.ContestID),
		RequestedByUserID: int8Ptr(input.RequestedByUserID), Status: textPtr(input.Status),
		Offset: input.Offset, Limit: input.Limit,
	}
	var rows []db.ListRejudgeBatchesRow
	var total int64
	err := r.withReadSnapshot(ctx, func(q *db.Queries) error {
		var err error
		rows, err = q.ListRejudgeBatches(ctx, params)
		if err != nil {
			return err
		}
		// An out-of-range page has no row carrying the window count.
		countRows := rows
		if len(rows) == 0 && params.Offset > 0 {
			params.Offset, params.Limit = 0, 1
			countRows, err = q.ListRejudgeBatches(ctx, params)
			if err != nil {
				return err
			}
		}
		if len(countRows) > 0 {
			total = countRows[0].MatchingCount
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	out := make([]RejudgeBatchRecord, len(rows))
	for i, row := range rows {
		out[i] = rejudgeBatchRecord(row)
	}
	return out, total, nil
}

func rejudgeBatchRecord(row db.ListRejudgeBatchesRow) RejudgeBatchRecord {
	b := row.RejudgeBatch
	return RejudgeBatchRecord{
		ID: b.ID, ProblemID: int8Value(b.ProblemID), ContestID: int8Value(b.ContestID),
		RequestedByUserID: b.RequestedByUserID, RequestReason: b.RequestReason, RequestedAt: b.RequestedAt.Time,
		CanceledByUserID: int8Value(b.CanceledByUserID), CancelReason: textValue(b.CancelReason), CanceledAt: timeValue(b.CanceledAt),
		Status: row.BatchStatus, TotalCount: row.TotalCount, CompletedCount: row.CompletedCount,
		FailedCount: row.FailedCount, CanceledCount: row.CanceledCount, FinishedAt: timeValue(row.FinishedAt),
	}
}

func (r *SQLRepository) ListRejudgeBatchItems(ctx context.Context, batchID int64) ([]RejudgeBatchItemRecord, error) {
	return listRejudgeBatchItems(ctx, r.q, batchID)
}

func listRejudgeBatchItems(ctx context.Context, q *db.Queries, batchID int64) ([]RejudgeBatchItemRecord, error) {
	rows, err := q.ListRejudgeBatchItems(ctx, int8Ptr(&batchID))
	if err != nil {
		return nil, err
	}
	out := make([]RejudgeBatchItemRecord, len(rows))
	for i, row := range rows {
		out[i] = RejudgeBatchItemRecord{
			BatchID: batchID, AttemptID: row.ID, SubmissionID: row.SubmissionID, Status: rejudgeItemStatus(row.Status),
			CreatedAt: row.CreatedAt.Time, DispatchedAt: timeValue(row.DispatchedAt),
			FinishedAt: timeValue(row.FinishedAt), UpdatedAt: row.UpdatedAt.Time,
		}
	}
	return out, nil
}

func rejudgeItemStatus(status int16) string {
	switch status {
	case attemptQueued:
		return RejudgeItemStatusQueued
	case attemptDispatching, attemptDispatched:
		return RejudgeItemStatusRunning
	case attemptCompleted:
		return RejudgeItemStatusCompleted
	case attemptCanceled:
		return RejudgeItemStatusCanceled
	default:
		return RejudgeItemStatusFailed
	}
}

func (r *SQLRepository) CancelRejudgeBatch(ctx context.Context, id, actorID int64, reason string) (RejudgeBatchRecord, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || !validText(reason, 500) {
		return RejudgeBatchRecord{}, apperror.BadRequest("rejudge.reason_invalid", "invalid cancellation reason")
	}
	var batch RejudgeBatchRecord
	err := r.withTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		current, err := q.LockRejudgeBatch(ctx, id)
		if err != nil {
			return mapNotFound(err, "rejudge.not_found", "rejudge batch not found")
		}
		// No new attempts are created here. Lock only the batch, not the
		// contest: a late result may already hold a member lock while taking
		// a shared contest lock for scoring.
		var ownerID int64
		if current.ContestID.Valid {
			contest, err := q.GetContestForResultVisibility(ctx, current.ContestID.Int64)
			if err != nil {
				return mapNotFound(err, "contest.not_found", "contest not found")
			}
			ownerID = contest.OwnerUserID
		}
		if err := authorizeRejudgeActor(ctx, q, actorID, int8Value(current.ContestID), ownerID); err != nil {
			return err
		}
		if !current.CanceledAt.Valid {
			n, err := q.CancelRejudgeBatch(ctx, db.CancelRejudgeBatchParams{
				ID: id, CanceledByUserID: int8Ptr(&actorID), CancelReason: text(reason),
			})
			if err != nil {
				return err
			}
			if n == 0 {
				return apperror.Conflict("rejudge.not_cancelable", "rejudge batch has already finished")
			}
			if err := q.CancelPendingRejudgeAttempts(ctx, int8Ptr(&id)); err != nil {
				return err
			}
		}
		batch, err = getRejudgeBatch(ctx, q, id)
		return err
	})
	if err != nil {
		return RejudgeBatchRecord{}, err
	}
	return batch, nil
}
