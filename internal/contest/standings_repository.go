package contest

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"SOJ/internal/postgres"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
)

func (r *PostgresRepository) ReadScoreboard(ctx context.Context, fn func(scoreboardReader) error) error {
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	return pgx.BeginTxFunc(ctx, r.pool, opts, func(tx pgx.Tx) error {
		return fn(contestQueries{db.New(tx)})
	})
}

func (r *PostgresRepository) WriteStandings(ctx context.Context, fn func(standingsWriter) error) error {
	return postgres.WithPoolTx(ctx, r.pool, func(tx pgx.Tx) error {
		return fn(&txRepository{tx: tx, contestQueries: contestQueries{db.New(tx)}})
	})
}

func (r *PostgresRepository) ListContestsDueForStandings(ctx context.Context, now time.Time, limit int32) ([]int64, error) {
	return r.queries.ListContestsDueForStandings(ctx, db.ListContestsDueForStandingsParams{
		AsOf: timestamptz(now), Limit: limit,
	})
}

func (r *txRepository) ListContestParticipants(ctx context.Context, contestID int64) ([]ContestRegistration, error) {
	rows, err := r.queries.ListContestParticipants(ctx, contestID)
	if err != nil {
		return nil, err
	}
	return participantsFromDB(rows), nil
}

func (r contestQueries) ListScoreboardParticipants(ctx context.Context, contestID int64, cursor scoreboardCursor, limit int32) ([]ContestRegistration, error) {
	rows, err := r.queries.ListScoreboardParticipants(ctx, db.ListScoreboardParticipantsParams{
		ContestID: contestID, Limit: limit, HasCursor: cursor.ContestID != 0,
		ValidateAnchor: cursor.View == ScoreboardViewLive, RowsSeen: cursor.RowsSeen, LastRank: cursor.LastRank,
		AfterSolvedCount: cursor.AfterSolvedCount, AfterPenaltyMinutes: cursor.AfterPenalty,
		AfterDisplayName: cursor.AfterDisplayName, AfterUserID: cursor.AfterUserID,
	})
	if err != nil {
		return nil, err
	}
	// A cursor is issued only when at least one more participant was seen.
	// If the anchor moved or the suffix disappeared, restart the live view.
	if cursor.View == ScoreboardViewLive && len(rows) == 0 {
		return nil, invalidScoreboardCursor()
	}
	return participantsFromDB(rows), nil
}

func participantsFromDB(rows []db.ContestParticipant) []ContestRegistration {
	out := make([]ContestRegistration, len(rows))
	for i, row := range rows {
		out[i] = registrationFromDB(row)
	}
	return out
}

func (r contestQueries) ListEffectiveSubmissions(ctx context.Context, contestID int64, userIDs []int64, submittedBefore time.Time, cutoff *time.Time) ([]effectiveSubmission, error) {
	params := db.ListContestEffectiveSubmissionsParams{
		ContestID: contestID, UserIds: userIDs, SubmittedBefore: timestamptz(submittedBefore),
	}
	if cutoff != nil {
		params.AsOf = timestamptz(*cutoff)
	}
	rows, err := r.queries.ListContestEffectiveSubmissions(ctx, params)
	if err != nil {
		return nil, err
	}
	out := make([]effectiveSubmission, len(rows))
	for i, row := range rows {
		if !row.Verdict.Valid || row.Verdict.Int16 < 1 || row.Verdict.Int16 > 7 {
			return nil, fmt.Errorf("invalid verdict for submission %d", row.ID)
		}
		out[i] = effectiveSubmission{
			ID: row.ID, UserID: row.UserID, ProblemID: row.ProblemID,
			SubmittedAt: row.SubmittedAt.Time.UTC(), Accepted: row.Verdict.Int16 == 1,
		}
	}
	return out, nil
}

func (r contestQueries) ListFrozenStandings(ctx context.Context, contestID int64, after, limit int32) ([]ScoreboardRow, error) {
	rows, err := r.queries.ListFrozenStandings(ctx, db.ListFrozenStandingsParams{
		ContestID: contestID, DisplayOrder: after, Limit: limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]ScoreboardRow, len(rows))
	for i, row := range rows {
		out[i] = ScoreboardRow{
			UserID: row.UserID, DisplayName: row.DisplayName, Rank: row.Rank, displayOrder: row.DisplayOrder,
			SolvedCount: row.SolvedCount, PenaltyMinutes: row.PenaltyMinutes,
		}
		if err := json.Unmarshal(row.ProblemResults, &out[i].Cells); err != nil {
			return nil, fmt.Errorf("decode frozen standings for participant %d: %w", row.UserID, err)
		}
	}
	return out, nil
}

func (r contestQueries) ListHiddenAttempts(ctx context.Context, contestID int64, userIDs []int64, freezeAt time.Time) ([]hiddenAttempts, error) {
	rows, err := r.queries.CountHiddenContestSubmissions(ctx, db.CountHiddenContestSubmissionsParams{
		ContestID: contestID, UserIds: userIDs, FreezeAt: timestamptz(freezeAt),
	})
	if err != nil {
		return nil, err
	}
	out := make([]hiddenAttempts, len(rows))
	for i, row := range rows {
		out[i] = hiddenAttempts{UserID: row.UserID, ProblemID: row.ProblemID, Count: row.HiddenCount}
	}
	return out, nil
}

func (r *txRepository) PublishFrozenStandings(ctx context.Context, contestID int64, rows []ScoreboardRow) error {
	if len(rows) > 0 {
		columns := []string{"contest_id", "user_id", "rank", "display_order", "solved_count", "penalty_minutes", "problem_results"}
		_, err := r.tx.CopyFrom(ctx, pgx.Identifier{"contest_frozen_standings"}, columns,
			pgx.CopyFromSlice(len(rows), func(i int) ([]any, error) {
				row := rows[i]
				return []any{contestID, row.UserID, row.Rank, row.displayOrder, row.SolvedCount, row.PenaltyMinutes, row.Cells}, nil
			}))
		if err != nil {
			return err
		}
	}
	n, err := r.queries.MarkFrozenStandingsPublished(ctx, contestID)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("could not publish frozen standings for contest %d", contestID)
	}
	return nil
}

func (r *txRepository) FinalizeStandings(ctx context.Context, contestID int64) (bool, error) {
	n, err := r.queries.FinalizeContestStandings(ctx, contestID)
	return n == 1, err
}
